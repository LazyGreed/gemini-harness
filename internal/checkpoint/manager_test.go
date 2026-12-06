package checkpoint

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckpointCreateRestoreDelete(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "app.txt")
	if err := os.WriteFile(f, []byte("original-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}

	// Reject protected paths and traversal.
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "create", "paths": []any{"../escape.txt"}}); err == nil {
		t.Fatal("expected traversal to fail")
	}

	// Create checkpoint.
	res, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{
		"action": "create",
		"label":  "before-refactor",
		"paths":  []any{"app.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cp := res.(map[string]any)["checkpoint"].(Manifest)
	if cp.ID == "" || len(cp.Files) != 1 {
		t.Fatalf("unexpected checkpoint: %+v", cp)
	}

	// Mutate file, then restore.
	if err := os.WriteFile(f, []byte("broken-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "restore", "checkpoint_id": cp.ID}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f)
	if string(got) != "original-v1\n" {
		t.Fatalf("expected restored original content, got %q", string(got))
	}

	// Delete checkpoint.
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "delete", "checkpoint_id": cp.ID}); err != nil {
		t.Fatal(err)
	}
	list, err := m.List()
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty list after delete, got %v %v", list, err)
	}
}
