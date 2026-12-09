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
