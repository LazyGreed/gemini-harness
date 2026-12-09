package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestMonitorKindChoicesIncludesHTTP(t *testing.T) {
	var monitorOp dispatch.Operation
	found := false
	for _, op := range dispatch.HarnessCatalog(60) {
		if op.Name == "monitor" {
			monitorOp = op
			found = true
			break
		}
	}
	if !found {
		t.Fatal("monitor operation not found in catalog")
	}
	kindArg := monitorOp.Arguments["kind"]
	if kindArg.EnumAction() != "" {
		t.Fatalf("monitor.kind enumAction = %q, want empty", kindArg.EnumAction())
	}
	want := []string{"http", "tcp", "file", "log", "pid"}
	if !slices.Equal(kindArg.Enum, want) {
		t.Fatalf("monitor.kind enum = %v, want %v", kindArg.Enum, want)
	}
	schema := decodeTestSchema(t, monitorOp.Schema())
	props := schema["properties"].(map[string]any)
	kindField := props["kind"].(map[string]any)
	rawEnum, ok := kindField["enum"].([]any)
	if !ok || len(rawEnum) != len(want) {
		t.Fatalf("monitor.kind schema enum = %v, want %v", kindField["enum"], want)
	}
	if rawEnum[0] != "http" {
		t.Fatalf("monitor.kind schema first enum = %v, want http", rawEnum[0])
	}
}

func TestApplyPatchEditedPathsUncappedForHooks(t *testing.T) {
	files := make([]any, 0, 7)
	for i := 1; i <= 7; i++ {
		files = append(files, map[string]any{
			"path":    filepath.Join("pkg", "f"+string(rune('0'+i))+".go"),
			"deleted": false,
		})
	}
	res := map[string]any{"files": files}

	allPaths := harness.EditedPaths("apply_patch", nil, res, 0)
	if len(allPaths) != 7 {
		t.Fatalf("EditedPaths(limit=0) returned %d paths, want 7: %v", len(allPaths), allPaths)
	}
	diagPaths := harness.EditedPathsForDiagnostics("apply_patch", nil, res)
	if len(diagPaths) != 5 {
		t.Fatalf("EditedPathsForDiagnostics returned %d paths, want 5: %v", len(diagPaths), diagPaths)
	}
}

func TestUpdatePolicyValidatesCDPURLBeforeMutatingCompute(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeSandbox
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := app.UpdatePolicy("host", true, true, true, "http://example.com:9222", false)
	if err == nil {
		t.Fatal("expected non-loopback cdpURL to fail UpdatePolicy")
	}
	if got := app.Config().ExecutionMode; got != config.ModeSandbox {
		t.Fatalf("config ExecutionMode mutated to %q after failed UpdatePolicy", got)
	}
	if _, err := app.Compute().Call(context.Background(), "file_read", map[string]any{"path": outsideFile}); err == nil {
		t.Fatal("compute policy was mutated to host mode despite invalid cdpURL")
	}
}

func TestDescribeCompactAndCodeRunOutputSchema(t *testing.T) {
	cfg := config.Default()
	cfg.StructuredOutput = true
	app := runtimeFixture(t, cfg)
	var listing struct {
		Tools []struct {
			Name         string
			OutputSchema json.RawMessage
		}
	}
	appRPC(t, app, "tools/list", map[string]any{}, &listing)

	var describeOut, codeRunOut map[string]any
	for _, tool := range listing.Tools {
		switch tool.Name {
		case "describe":
			describeOut = decodeTestSchema(t, tool.OutputSchema)
		case "code_run":
			codeRunOut = decodeTestSchema(t, tool.OutputSchema)
		}
	}
	if describeOut == nil || codeRunOut == nil {
		t.Fatal("missing describe or code_run in tools/list")
	}

	anyOf := describeOut["anyOf"].([]any)
	foundCompact := false
	for _, raw := range anyOf {
		variant, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		props, _ := variant["properties"].(map[string]any)
		ops, _ := props["operations"].(map[string]any)
		if ops == nil {
			continue
		}
		item, _ := ops["items"].(map[string]any)
		req, _ := item["required"].([]any)
		if len(req) == 3 && slices.Contains(req, "name") && slices.Contains(req, "description") && slices.Contains(req, "read_only") {
			foundCompact = true
			break
		}
	}
	if !foundCompact {
		t.Fatalf("describe outputSchema missing compact variant: %v", describeOut)
	}

	crVariant := codeRunOut["anyOf"].([]any)[0].(map[string]any)
	crReq := crVariant["required"].([]any)
	for _, optionalKey := range []string{"canceled", "timed_out", "truncated", "used_systemd_scope", "read_only", "spill_path", "stderr"} {
		if slices.Contains(crReq, any(optionalKey)) {
			t.Fatalf("code_run outputSchema must not require compacted key %q (required=%v)", optionalKey, crReq)
		}
	}
	for _, alwaysKey := range []string{"ok", "exit_code", "duration_sec", "cwd", "stdout", "allow_network", "allow_gpu"} {
		if !slices.Contains(crReq, any(alwaysKey)) {
			t.Fatalf("code_run outputSchema missing required key %q (required=%v)", alwaysKey, crReq)
		}
	}
}

func TestResolveProjectRootLongPathNotTruncated(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	seg := strings.Repeat("deepsegment", 3)
	longRel := filepath.Join(seg, seg, seg, seg, seg, "proj")
	if len(longRel) <= 160 {
		t.Fatalf("test path too short: %d", len(longRel))
	}
	absDir := filepath.Join(app.Config().WorkspaceRoot, longRel)
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Workflow().Call(ctx, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "long-proj",
		"name":       "Long Project",
		"root_path":  longRel,
	}); err != nil {
		t.Fatalf("project_manage upsert: %v", err)
	}
	got, err := app.ResolveProjectRoot(ctx, "long-proj")
	if err != nil {
		t.Fatalf("ResolveProjectRoot: %v", err)
	}
	if got != longRel {
		t.Fatalf("ResolveProjectRoot truncated path: got %q (len %d), want %q (len %d)", got, len(got), longRel, len(longRel))
	}
}
