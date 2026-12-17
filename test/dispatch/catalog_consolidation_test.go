package dispatch_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func toWireMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCatalogConsolidationTargetAndAliases(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	v2 := false
	cfg.EnableWorkflowV2 = &v2
	cfg.ToolMode = "compact"

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// 1. Compact gateway preserves 6 top-level tools.
	if got := app.Dispatch().PublishedCount(); got != 6 {
		t.Fatalf("expected 6 top-level compact tools, got %d", got)
	}

	// 2. Discoverable core operations == 30 under baseline sandbox configuration (standard profile hides adaptive_plan; fail-closed flags hide team_board, machine_route, browser_cdp; sandbox mode prunes pty_session).
	descVal, err := app.Dispatch().Call(context.Background(), "describe", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	descMap := toWireMap(t, descVal)
	opsAny := descMap["operations"].([]any)
	if len(opsAny) != 30 {
		t.Fatalf("expected 30 discoverable core operations under baseline sandbox standard profile, got %d", len(opsAny))
	}

	// 3. Default describe() is concise (omits full arguments map).
	discoveredSet := map[string]bool{}
	for _, rawOp := range opsAny {
		op := rawOp.(map[string]any)
		discoveredSet[op["name"].(string)] = true
		if _, hasArgs := op["arguments"]; hasArgs {
			t.Fatalf("default describe() should omit full arguments map for %v", op["name"])
		}
	}

	// 4. All 6 deprecated aliases are hidden from discovery yet callable in catalog.
	deprecated := []string{"job_stop", "job_progress", "multi_edit", "symbol_search", "pi_compat", "skill_list"}
	for _, alias := range deprecated {
		if discoveredSet[alias] {
			t.Errorf("deprecated alias %q must be hidden from default describe()", alias)
		}
		if _, ok := app.Dispatch().CatalogOperation(alias); !ok {
			t.Errorf("deprecated alias %q must remain callable in catalog", alias)
		}
	}

	// 5. Ranked intent search & action-specific schema.
	qVal, err := app.Dispatch().Call(context.Background(), "describe", map[string]any{"query": "find symbol in go code"})
	if err != nil {
		t.Fatal(err)
	}
	qOps := toWireMap(t, qVal)["operations"].([]any)
	if len(qOps) == 0 {
		t.Fatalf("expected ranked intent results for symbol search query")
	}

	actSchema, err := app.Dispatch().Call(context.Background(), "describe", map[string]any{"name": "job_control", "action": "stop"})
	if err != nil {
		t.Fatal(err)
	}
	actWire := toWireMap(t, actSchema)
	actionsMap, _ := actWire["actions_read_only"].(map[string]any)
	if len(actionsMap) != 1 || actionsMap["stop"] != false {
		t.Fatalf("expected action-scoped schema for job_control(stop), got %+v", actWire)
	}
}

func TestPiCompatAvailableWhenPiExtensionsDisabled(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// Canonical pi_extensions(action="compat") must succeed via inspect even when disabled.
	res, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
		"name": "pi_extensions",
		"args": map[string]any{"action": "compat", "path": "."},
	})
	if err != nil {
		t.Fatalf("pi_extensions(compat) failed when disabled: %v", err)
	}
	if res == nil {
		t.Fatalf("expected non-nil compat report")
	}

	// Legacy alias pi_compat must also remain callable.
	if _, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
		"name": "pi_compat",
		"args": map[string]any{"path": "."},
	}); err != nil {
		t.Fatalf("deprecated pi_compat alias failed when disabled: %v", err)
	}
}

func TestConsolidatedFileEditSearchAndSkillList(t *testing.T) {
	root := t.TempDir()
	goFile := filepath.Join(root, "sample.go")
	src := "package sample\n\nfunc HelloWorld() string {\n\treturn \"alpha\"\n}\n\nfunc GoodbyeWorld() string {\n\treturn \"beta\"\n}\n"
	if err := os.WriteFile(goFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(src))
	origHash := hex.EncodeToString(sum[:])

	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	ctx := context.Background()

	// 1. file_edit multi-edit with expected_sha256 + dry_run.
	dryRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"dry_run": true,
			"edits": []any{
				map[string]any{"path": "sample.go", "old_text": "\"alpha\"", "new_text": "\"ALPHA\"", "expected_sha256": origHash},
				map[string]any{"path": "sample.go", "old_text": "\"beta\"", "new_text": "\"BETA\""},
			},
		},
	})
	if err != nil {
		t.Fatalf("file_edit multi-edit dry_run failed: %v", err)
	}
	if dryRes.(map[string]any)["dry_run"] != true {
		t.Fatalf("expected dry_run=true, got %+v", dryRes)
	}
	// Disk unchanged after dry_run.
	diskAfterDry, _ := os.ReadFile(goFile)
	if string(diskAfterDry) != src {
		t.Fatalf("dry_run modified disk file")
	}

	// 2. Apply real multi-edit.
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"edits": []any{
				map[string]any{"path": "sample.go", "old_text": "\"alpha\"", "new_text": "\"ALPHA\"", "expected_sha256": origHash},
				map[string]any{"path": "sample.go", "old_text": "\"beta\"", "new_text": "\"BETA\""},
			},
		},
	}); err != nil {
		t.Fatalf("file_edit multi-edit apply failed: %v", err)
	}
	diskAfterApply, _ := os.ReadFile(goFile)
	if string(diskAfterApply) == src {
		t.Fatalf("multi-edit did not update file")
	}

	// 3. file_search Go symbol mode.
	symRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{
			"mode":  "go",
			"query": "HelloWorld",
			"kinds": []any{"func"},
			"glob":  "*.go",
		},
	})
	if err != nil {
		t.Fatalf("file_search(mode=go) failed: %v", err)
	}
	symWire := toWireMap(t, symRes)
	if anyMatches, ok := symWire["matches"].([]any); !ok || len(anyMatches) == 0 {
		t.Fatalf("expected HelloWorld symbol match, got %+v", symWire)
	}

	// 4. skill_manage(action="list") is read-only (allowed via inspect).
	if _, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "skill_manage",
		"args": map[string]any{"action": "list"},
	}); err != nil {
		t.Fatalf("skill_manage(action=list) via inspect failed: %v", err)
	}
}
