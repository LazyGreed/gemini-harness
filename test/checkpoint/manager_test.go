package checkpoint_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestCheckpointCreateRestoreDelete(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "app.txt")
	testutil.WriteFile(t, f, "original-v1\n")

	m, err := checkpoint.New(root)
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
	cp := res.(map[string]any)["checkpoint"].(checkpoint.Manifest)
	if cp.ID == "" || len(cp.Files) != 1 {
		t.Fatalf("unexpected checkpoint: %+v", cp)
	}

	// Mutate file, then restore.
	testutil.WriteFile(t, f, "broken-v2\n")
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "restore", "checkpoint_id": cp.ID}); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ReadFile(t, f); got != "original-v1\n" {
		t.Fatalf("expected restored original content, got %q", got)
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

func TestCheckpointBlocksSymlinkEscapesAndProtectedTargets(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	testutil.WriteFile(t, outsideFile, "outside-secret\n")
	testutil.WriteFileMode(t, filepath.Join(root, ".git", "config"), []byte("git-orig\n"), 0o600)

	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".git"), filepath.Join(root, "git-alias")); err != nil {
		t.Fatal(err)
	}

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	// Create must reject direct symlink escaping workspace and symlink into .git.
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "create", "paths": []any{"escape.txt"}}); err == nil {
		t.Fatal("expected create on symlink to fail")
	}
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "create", "paths": []any{"git-alias/config"}}); err == nil {
		t.Fatal("expected create through .git symlink to fail")
	}

	// Create a valid checkpoint, then replace the target file with a symlink before restore.
	normal := filepath.Join(root, "safe.txt")
	testutil.WriteFile(t, normal, "v1\n")
	res, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "create", "paths": []any{"safe.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	cp := res.(map[string]any)["checkpoint"].(checkpoint.Manifest)

	if err := os.Remove(normal); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, normal); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{"action": "restore", "checkpoint_id": cp.ID}); err == nil {
		t.Fatal("expected restore over symlink to fail")
	}
	if gotOutside := testutil.ReadFile(t, outsideFile); gotOutside != "outside-secret\n" {
		t.Fatalf("outside file was modified via symlink restore: %q", gotOutside)
	}
}

func TestCheckpointListSurfacesCorruptManifestAndRestoreRollsBack(t *testing.T) {
	root := t.TempDir()
	fileA := filepath.Join(root, "a.txt")
	fileB := filepath.Join(root, "b.txt")
	testutil.WriteFile(t, fileA, "cp-a\n")
	testutil.WriteFile(t, fileB, "cp-b\n")

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	res, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{
		"action": "create",
		"paths":  []string{"a.txt", "b.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cp := res.(map[string]any)["checkpoint"].(checkpoint.Manifest)

	// Mutate both files, then delete b.txt's blob so restore fails mid-way after restoring a.txt.
	testutil.WriteFile(t, fileA, "current-a\n")
	testutil.WriteFile(t, fileB, "current-b\n")
	blobB := filepath.Join(root, ".harness", "private", "checkpoints", cp.ID, cp.Files[1].Blob)
	if err := os.Remove(blobB); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{
		"action":        "restore",
		"checkpoint_id": cp.ID,
	}); err == nil {
		t.Fatal("expected restore to fail when second blob is missing")
	}
	if gotA := testutil.ReadFile(t, fileA); gotA != "current-a\n" {
		t.Fatalf("expected partial restore rollback on a.txt, got %q", gotA)
	}
	if gotB := testutil.ReadFile(t, fileB); gotB != "current-b\n" {
		t.Fatalf("expected b.txt unchanged, got %q", gotB)
	}

	// Corrupt manifest.json and verify List() surfaces the parse error.
	manifestPath := filepath.Join(root, ".harness", "private", "checkpoints", cp.ID, "manifest.json")
	testutil.WriteFile(t, manifestPath, "{not-valid-json")
	if _, err := m.List(); err == nil || !strings.Contains(err.Error(), "corrupt checkpoint") {
		t.Fatalf("expected List() to surface corrupt manifest error, got %v", err)
	}
}

func TestCheckpointNewFileTrackingAndRestoreRemovesCreatedFile(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "existing.txt")
	newFile := filepath.Join(root, "sub", "created.txt")
	testutil.WriteFile(t, existing, "before\n")

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	cp, err := m.Create("with-new-file", []string{"existing.txt", "sub/created.txt"})
	if err != nil {
		t.Fatalf("Create with non-existent path failed: %v", err)
	}
	if len(cp.Files) != 2 || !cp.Files[0].Existed || cp.Files[1].Existed {
		t.Fatalf("expected Files[0].Existed=true and Files[1].Existed=false, got %+v", cp.Files)
	}

	// Mutate existing file and create the previously non-existent file.
	testutil.WriteFile(t, existing, "after\n")
	testutil.WriteFile(t, newFile, "brand-new\n")

	restored, err := m.Restore(cp.ID)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(restored) != 2 {
		t.Fatalf("expected 2 restored paths, got %v", restored)
	}
	if got := testutil.ReadFile(t, existing); got != "before\n" {
		t.Fatalf("expected existing.txt reverted to before, got %q", got)
	}
	if _, err := os.Stat(newFile); !os.IsNotExist(err) {
		t.Fatalf("expected newly created file %q to be removed on restore, stat err=%v", newFile, err)
	}

	// Idempotent restore when new file is already absent.
	if _, err := m.Restore(cp.ID); err != nil {
		t.Fatalf("second Restore when file already absent failed: %v", err)
	}
}

func TestAutoCheckpointRingBufferPreservesManualCheckpoints(t *testing.T) {
	root := t.TempDir()
	testutil.WriteFile(t, filepath.Join(root, "app.txt"), "v0\n")

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	man1, err := m.Create("manual-one", []string{"app.txt"})
	if err != nil {
		t.Fatal(err)
	}
	man2, err := m.Create("manual-two", []string{"app.txt"})
	if err != nil {
		t.Fatal(err)
	}

	var autoIDs []string
	for _, label := range []string{"auto-a", "auto-b", "auto-c", "auto-d", "auto-e"} {
		cp, err := m.AutoCheckpoint(label, []string{"app.txt"}, 3)
		if err != nil {
			t.Fatalf("AutoCheckpoint %s: %v", label, err)
		}
		if !cp.Auto {
			t.Fatalf("expected Auto=true on %+v", cp)
		}
		autoIDs = append(autoIDs, cp.ID)
	}

	list, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 5 {
		t.Fatalf("expected 2 manual + 3 auto checkpoints = 5, got %d: %+v", len(list), list)
	}
	present := make(map[string]bool, len(list))
	for _, cp := range list {
		present[cp.ID] = true
	}
	for _, mustKeep := range []string{man1.ID, man2.ID, autoIDs[2], autoIDs[3], autoIDs[4]} {
		if !present[mustKeep] {
			t.Fatalf("expected checkpoint %s to be preserved, present=%v", mustKeep, present)
		}
	}
	for _, mustPrune := range []string{autoIDs[0], autoIDs[1]} {
		if present[mustPrune] {
			t.Fatalf("expected oldest auto-checkpoint %s to be pruned", mustPrune)
		}
	}
}
