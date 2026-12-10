package routing_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func TestApplyProjectRoutingAndReceiptCompaction(t *testing.T) {
	ctx := context.Background()
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}

	routed, err := routing.ApplyProjectRouting(ctx, "file_write", map[string]any{
		"project_id": "alpha",
		"path":       "sub/file.go",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasPID := routed["project_id"]; hasPID {
		t.Fatalf("expected project_id stripped after routing: %v", routed)
	}
	if routed["path"] != filepath.Join("projects", "alpha", "sub", "file.go") {
		t.Fatalf("unexpected routed path: %v", routed["path"])
	}

	patchOut, err := routing.ApplyProjectRouting(ctx, "apply_patch", map[string]any{
		"project_id": "alpha",
		"patch":      "--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patchOut["patch"].(string), "+++ b/projects/alpha/main.go") {
		t.Fatalf("unexpected prefixed patch: %v", patchOut["patch"])
	}

	compacted := routing.CompactToolReceipt("shell_exec", map[string]any{
		"ok":         true,
		"timed_out":  false,
		"spill_path": nil,
		"stderr":     "",
		"stdout":     "hi\n",
	}).(map[string]any)
	for _, removed := range []string{"timed_out", "spill_path", "stderr"} {
		if _, ok := compacted[removed]; ok {
			t.Fatalf("expected %q removed from compacted receipt: %v", removed, compacted)
		}
	}
}

func TestProjectRoutingMultiFileEditsSemanticNavAndCodemode(t *testing.T) {
	ctx := context.Background()
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}

	// 1. file_edit with edits[] must rewrite each edit.path under project root.
	editOut, err := routing.ApplyProjectRouting(ctx, "file_edit", map[string]any{
		"project_id": "alpha",
		"edits": []any{
			map[string]any{"path": "a.go", "old_text": "x", "new_text": "y"},
			map[string]any{"path": "pkg/b.go", "old_text": "1", "new_text": "2"},
		},
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	edits, ok := editOut["edits"].([]any)
	if !ok || len(edits) != 2 {
		t.Fatalf("expected 2 routed edits, got %#v", editOut["edits"])
	}
	if edits[0].(map[string]any)["path"] != filepath.Join("projects", "alpha", "a.go") {
		t.Fatalf("unexpected edits[0].path: %v", edits[0].(map[string]any)["path"])
	}
	if edits[1].(map[string]any)["path"] != filepath.Join("projects", "alpha", "pkg", "b.go") {
		t.Fatalf("unexpected edits[1].path: %v", edits[1].(map[string]any)["path"])
	}

	// 2. semantic_nav must route path (defaulting to project root when omitted).
	semOut, err := routing.ApplyProjectRouting(ctx, "semantic_nav", map[string]any{
		"project_id": "alpha",
		"action":     "symbols",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if semOut["path"] != filepath.Join("projects", "alpha") {
		t.Fatalf("expected semantic_nav path routed to project root, got %v", semOut["path"])
	}

	// 3. codemode must preserve project_id for native propagation.
	cmOut, err := routing.ApplyProjectRouting(ctx, "codemode", map[string]any{
		"project_id": "alpha",
		"code":       "return 1",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if cmOut["project_id"] != "alpha" {
		t.Fatalf("expected codemode to retain project_id=alpha, got %#v", cmOut)
	}
}
