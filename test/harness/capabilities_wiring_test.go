package harness_test

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestDeterministicOutputMiddlewareMaskingAndIndexing(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	// 1. ANSI escape codes and consecutive duplicate lines are masked deterministically.
	noisy := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": `printf '\033[31mERROR\033[0m line\nrepeat\nrepeat\nrepeat\nrepeat\n'`,
	})
	stdout, _ := noisy["stdout"].(string)
	if strings.Contains(stdout, "\x1b[") {
		t.Fatalf("expected ANSI escape codes to be stripped, got %q", stdout)
	}
	if !strings.Contains(stdout, "ERROR line") {
		t.Fatalf("expected meaningful output preserved, got %q", stdout)
	}

	// 2. Oversized command output is indexed locally in contextmode and returns a bounded excerpt + context_id.
	large := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": `i=1; while [ "$i" -le 180 ]; do echo "build-log-line-$i payload-alpha-beta-gamma-needle-$i"; i=$((i+1)); done`,
	})
	ctxID, _ := large["context_id"].(string)
	if ctxID == "" || large["context_indexed"] != true {
		t.Fatalf("expected oversized output to be indexed with context_id, got %+v", large)
	}
	excerpt, _ := large["stdout"].(string)
	if len(excerpt) > cfg.MaxOutputChars {
		t.Fatalf("expected bounded excerpt <= %d bytes, got %d", cfg.MaxOutputChars, len(excerpt))
	}

	// 3. Query and read_range retrieve the full indexed output locally.
	qRes := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":    "query",
		"query":     "needle-175",
		"entry_ids": []any{ctxID},
	})
	if qRes["ok"] != true {
		t.Fatalf("context_mode query failed: %+v", qRes)
	}
	rRes := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":     "read_range",
		"entry_id":   ctxID,
		"start_line": 170,
		"end_line":   180,
	})
	rangeContent, _ := rRes["content"].(string)
	if !strings.Contains(rangeContent, "needle-175") {
		t.Fatalf("expected line range to contain needle-175, got %q", rangeContent)
	}
}

func TestContextModeAndArtifactsDispatch(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	// Context mode full lifecycle: index -> get -> list -> query -> read_range -> delete.
	idxRes := v020Call(t, app, "act", "context_mode", map[string]any{
		"action":   "index",
		"source":   "unit:logs",
		"content":  "line1 alpha\nline2 beta unique_token_xyz\nline3 gamma\n",
		"metadata": map[string]any{"env": "test"},
	})
	entry, _ := idxRes["entry"].(map[string]any)
	entryID, _ := entry["id"].(string)
	if entryID == "" {
		t.Fatalf("context_mode index missing entry.id: %+v", idxRes)
	}
	if got := v020Call(t, app, "inspect", "context_mode", map[string]any{"action": "get", "entry_id": entryID}); got["ok"] != true {
		t.Fatalf("context_mode get failed: %+v", got)
	}
	if list := v020Call(t, app, "inspect", "context_mode", map[string]any{"action": "list"}); list["ok"] != true {
		t.Fatalf("context_mode list failed: %+v", list)
	}
	if del := v020Call(t, app, "act", "context_mode", map[string]any{"action": "delete", "entry_id": entryID}); del["ok"] != true {
		t.Fatalf("context_mode delete failed: %+v", del)
	}

	// Artifact manage full lifecycle: put -> get -> read -> list -> delete.
	putRes := v020Call(t, app, "act", "artifact_manage", map[string]any{
		"action":     "put",
		"name":       "summary.md",
		"kind":       "report",
		"content":    "# Verification Report\nAll checks passed.\n",
		"labels":     map[string]any{"suite": "wiring"},
		"session_id": "sess-1",
	})
	art, _ := putRes["artifact"].(map[string]any)
	artID, _ := art["id"].(string)
	if artID == "" {
		t.Fatalf("artifact_manage put missing artifact.id: %+v", putRes)
	}
	if got := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "get", "artifact_id": artID}); got["ok"] != true {
		t.Fatalf("artifact_manage get failed: %+v", got)
	}
	readRes := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "read", "artifact_id": artID})
	if !strings.Contains(readRes["content"].(string), "All checks passed") {
		t.Fatalf("artifact_manage read unexpected content: %+v", readRes)
	}
	listRes := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "list", "kind": "report"})
	if listRes["ok"] != true {
		t.Fatalf("artifact_manage list failed: %+v", listRes)
	}
	// Binary artifact round-trip via content_base64.
	binPut := v020Call(t, app, "act", "artifact_manage", map[string]any{
		"action":         "put",
		"name":           "blob.bin",
		"kind":           "binary",
		"content_base64": base64.StdEncoding.EncodeToString([]byte{0xff, 0x00, 0xfe, 0x01}),
	})
	binID := binPut["artifact"].(map[string]any)["id"].(string)
	binRead := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "read", "artifact_id": binID})
	if binRead["encoding"] != "base64" || binRead["content_base64"] == "" {
		t.Fatalf("expected base64 encoding for binary artifact, got %+v", binRead)
	}
	if del := v020Call(t, app, "act", "artifact_manage", map[string]any{"action": "delete", "artifact_id": artID}); del["ok"] != true {
		t.Fatalf("artifact_manage delete failed: %+v", del)
	}
}

func TestSemanticNavAndBrowserCDPCatalog(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	root := app.Config().WorkspaceRoot

	// Seed a tiny Go module so semantic_nav can index symbols, references, dependencies, and affected files.
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/sample\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg", "mathutil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "mathutil", "add.go"), []byte("package mathutil\n\nfunc AddNumbers(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nimport \"example.com/sample/pkg/mathutil\"\n\nfunc RunCalc() int { return mathutil.AddNumbers(2, 3) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if res := v020Call(t, app, "act", "semantic_nav", map[string]any{"action": "refresh"}); res["ok"] != true {
		t.Fatalf("semantic_nav refresh failed: %+v", res)
	}
	syms := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "symbols", "query": "AddNumbers"})
	if syms["ok"] != true || syms["count"].(float64) < 1 {
		t.Fatalf("semantic_nav symbols expected match, got %+v", syms)
	}
	refs := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "references", "symbol": "AddNumbers"})
	if refs["ok"] != true || refs["count"].(float64) < 1 {
		t.Fatalf("semantic_nav references expected match, got %+v", refs)
	}
	deps := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "dependencies", "path": "main.go"})
	if deps["ok"] != true {
		t.Fatalf("semantic_nav dependencies failed: %+v", deps)
	}
	affected := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "affected_files", "changed_paths": []any{"pkg/mathutil/add.go"}})
	if affected["ok"] != true {
		t.Fatalf("semantic_nav affected_files failed: %+v", affected)
	}

	// Verify browser_cdp exposes all v0.3.0 intelligence actions.
	op, ok := app.Dispatch().CatalogOperation("browser_cdp")
	if !ok {
		t.Fatal("browser_cdp missing from catalog")
	}
	for _, action := range []string{"accessibility_snapshot", "capture_dom_snapshot", "dom_diff", "console_errors", "responsive_verify"} {
		if _, exists := op.Actions[action]; !exists {
			t.Fatalf("browser_cdp missing action %q", action)
		}
	}
}

func TestMachineRouteContinuationAdaptivePiCompatAndReceipts(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	root := app.Config().WorkspaceRoot

	// 1. machine_route: register local -> list -> exec -> unregister.
	reg := v020Call(t, app, "act", "machine_route", map[string]any{
		"action":         "register",
		"machine_id":     "local-dev",
		"label":          "Local Workstation",
		"transport":      "local",
		"workspace_root": root,
		"tags":           []any{"linux", "dev"},
		"enabled":        true,
	})
	if reg["ok"] != true {
		t.Fatalf("machine_route register failed: %+v", reg)
	}
	mlist := v020Call(t, app, "inspect", "machine_route", map[string]any{"action": "list", "tag": "linux"})
	if mlist["ok"] != true || mlist["count"].(float64) != 1 {
		t.Fatalf("machine_route list failed: %+v", mlist)
	}
	mexec := v020Call(t, app, "act", "machine_route", map[string]any{
		"action":     "exec",
		"machine_id": "local-dev",
		"command":    "echo",
		"args":       []any{"routed-ok"},
	})
	if mexec["ok"] != true || !strings.Contains(mexec["stdout"].(string), "routed-ok") {
		t.Fatalf("machine_route exec failed: %+v", mexec)
	}
	if unreg := v020Call(t, app, "act", "machine_route", map[string]any{"action": "unregister", "machine_id": "local-dev"}); unreg["ok"] != true {
		t.Fatalf("machine_route unregister failed: %+v", unreg)
	}

	// 2. account_continuation: create -> get -> list -> consume -> create+revoke.
	created := v020Call(t, app, "act", "account_continuation", map[string]any{
		"action":         "create",
		"source_account": "acct-a",
		"target_account": "acct-b",
		"project_id":     "proj-demo",
		"summary":        "Handing off verified feature branch",
		"open_tasks":     []any{"task-1"},
		"next_actions":   []any{"run release"},
	})
	bundleID := created["bundle"].(map[string]any)["id"].(string)
	if got := v020Call(t, app, "inspect", "account_continuation", map[string]any{"action": "get", "continuation_id": bundleID}); got["ok"] != true {
		t.Fatalf("account_continuation get failed: %+v", got)
	}
	if list := v020Call(t, app, "inspect", "account_continuation", map[string]any{"action": "list", "project_id": "proj-demo"}); list["ok"] != true || list["count"].(float64) != 1 {
		t.Fatalf("account_continuation list failed: %+v", list)
	}
	consumed := v020Call(t, app, "act", "account_continuation", map[string]any{
		"action":          "consume",
		"continuation_id": bundleID,
		"actor_account":   "acct-b",
	})
	if consumed["ok"] != true || consumed["bundle"].(map[string]any)["status"] != "consumed" {
		t.Fatalf("account_continuation consume failed: %+v", consumed)
	}
	created2 := v020Call(t, app, "act", "account_continuation", map[string]any{
		"action":         "create",
		"source_account": "acct-a",
		"target_account": "acct-b",
		"project_id":     "proj-demo",
		"summary":        "Second bundle to revoke",
	})
	bundleID2 := created2["bundle"].(map[string]any)["id"].(string)
	revoked := v020Call(t, app, "act", "account_continuation", map[string]any{
		"action":          "revoke",
		"continuation_id": bundleID2,
		"actor_account":   "acct-a",
	})
	if revoked["ok"] != true || revoked["bundle"].(map[string]any)["status"] != "revoked" {
		t.Fatalf("account_continuation revoke failed: %+v", revoked)
	}

	// 3. adaptive_plan: deterministic strategy selection.
	planRes := v020Call(t, app, "inspect", "adaptive_plan", map[string]any{
		"tool_name":          "shell_exec",
		"command":            "go test ./...",
		"estimated_ms":       45000,
		"background_allowed": true,
	})
	if planRes["ok"] != true {
		t.Fatalf("adaptive_plan failed: %+v", planRes)
	}
	dec := planRes["decision"].(map[string]any)
	if dec["strategy"] != "background" {
		t.Fatalf("expected background strategy for long command, got %+v", dec)
	}

	// 4. pi_compat: verify a local Pi package directory.
	pkgDir := filepath.Join(root, "sample-pi-pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"sample-pi-pkg","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	compatRes := v020Call(t, app, "inspect", "pi_compat", map[string]any{"path": "sample-pi-pkg"})
	if compatRes["ok"] != true {
		t.Fatalf("pi_compat failed: %+v", compatRes)
	}

	// 5. Execution receipts on file_write, file_edit, and shell_exec.
	writeRes := v020Call(t, app, "act", "file_write", map[string]any{
		"path":    "receipt_demo.txt",
		"content": "hello world\n",
	})
	if _, hasReceipt := writeRes["receipt"].(map[string]any); !hasReceipt {
		t.Fatalf("expected execution receipt on file_write, got %+v", writeRes)
	}
	editRes := v020Call(t, app, "act", "file_edit", map[string]any{
		"path":     "receipt_demo.txt",
		"old_text": "hello",
		"new_text": "native",
	})
	if _, hasReceipt := editRes["receipt"].(map[string]any); !hasReceipt {
		t.Fatalf("expected execution receipt on file_edit, got %+v", editRes)
	}
	shellRes := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": "echo receipt-ok",
	})
	if _, hasReceipt := shellRes["receipt"].(map[string]any); !hasReceipt {
		t.Fatalf("expected execution receipt on shell_exec, got %+v", shellRes)
	}

	// 6. Advanced Code Mode declarative plan + vars + select.
	cmRes, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "codemode",
		"args": map[string]any{
			"vars": map[string]any{"target_file": "receipt_demo.txt"},
			"plan": map[string]any{
				"steps": []any{
					map[string]any{
						"id":   "read",
						"tool": "file_read",
						"args": map[string]any{"path": "${vars.target_file}"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("codemode plan dispatch failed: %v", err)
	}
	if cmRes == nil {
		t.Fatal("expected non-nil codemode plan result")
	}
}
