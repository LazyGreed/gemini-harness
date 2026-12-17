package checkpoint_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
)

func TestCheckpointRejectsProtectedWT(t *testing.T) {
	root := t.TempDir()
	wtFile := filepath.Join(root, ".wt", "stream-1", "target.txt")
	if err := os.MkdirAll(filepath.Dir(wtFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wtFile, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Create("wt-test", []string{".wt/stream-1/target.txt"}); err == nil {
		t.Fatalf("expected checkpoint Create to reject .wt path, but succeeded")
	}
	if _, err := mgr.Call(context.Background(), "checkpoint_manage", map[string]any{
		"action": "create",
		"label":  "wt-call-test",
		"paths":  []string{".wt/stream-1/target.txt"},
	}); err == nil {
		t.Fatalf("expected checkpoint_manage create to reject .wt path, but succeeded")
	}
}
