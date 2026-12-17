//go:build linux

package compute_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func setupComputeWTBypassTest(t *testing.T) (*compute.Engine, string, string) {
	t.Helper()
	parent := t.TempDir()
	t.Setenv("HOME", parent)

	root := filepath.Join(parent, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	eng, err := compute.New(compute.Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	wtDir := filepath.Join(canonicalRoot, ".wt", "stream-1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "secret.txt"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonicalRoot, "normal.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "ok.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return eng, canonicalRoot, outsideFile
}

func TestFileCallBlocksWorkspaceWTBypass(t *testing.T) {
	eng, root, outsideFile := setupComputeWTBypassTest(t)
	ctx := context.Background()

	blocked := []string{
		filepath.Join("..", "ws", ".wt", "stream-1", "secret.txt"),
		filepath.Join(root, ".wt", "stream-1", "secret.txt"),
		"~/ws/.wt/stream-1/secret.txt",
		filepath.Join("..", "ws", ".harness", "state.json"),
		filepath.Join("..", "ws", ".git", "config"),
	}
	for _, p := range blocked {
		if _, err := eng.Call(ctx, "file_read", map[string]any{"path": p}); err == nil {
			t.Errorf("file_read(%q) succeeded, want error", p)
		}
		if _, err := eng.Call(ctx, "file_write", map[string]any{"path": p, "content": "pwn\n"}); err == nil {
			t.Errorf("file_write(%q) succeeded, want error", p)
		}
	}

	if _, err := eng.Call(ctx, "file_read", map[string]any{"path": outsideFile}); err != nil {
		t.Errorf("file_read(outsideFile) unexpected error: %v", err)
	}
	if _, err := eng.Call(ctx, "file_read", map[string]any{"path": filepath.Join("..", "ws", "normal.txt")}); err != nil {
		t.Errorf("file_read(../ws/normal.txt) unexpected error: %v", err)
	}
}

func makeSingleLinePatch(target, oldLine, newLine string) string {
	return fmt.Sprintf("--- a/%s\n+++ b/%s\n@@ -1,1 +1,1 @@\n-%s\n+%s\n", target, target, oldLine, newLine)
}

func TestApplyPatchBlocksWorkspaceWTBypass(t *testing.T) {
	eng, root, outsideFile := setupComputeWTBypassTest(t)
	ctx := context.Background()

	blocked := []string{
		filepath.Join("..", "ws", ".wt", "stream-1", "secret.txt"),
		filepath.Join(root, ".wt", "stream-1", "secret.txt"),
		"~/ws/.wt/stream-1/secret.txt",
		filepath.Join("..", "ws", ".harness", "state.json"),
		filepath.Join("..", "ws", ".git", "config"),
	}
	for _, target := range blocked {
		patch := makeSingleLinePatch(target, "secret", "pwn")
		if _, err := eng.Call(ctx, "apply_patch", map[string]any{"patch": patch, "dry_run": true}); err == nil {
			t.Errorf("apply_patch(%q) succeeded, want error", target)
		}
	}

	outsidePatch := makeSingleLinePatch(outsideFile, "outside", "outside-updated")
	if _, err := eng.Call(ctx, "apply_patch", map[string]any{"patch": outsidePatch, "dry_run": true}); err != nil {
		t.Errorf("apply_patch(outsideFile) failed: %v", err)
	}

	normalTarget := filepath.Join("..", "ws", "normal.txt")
	normalPatch := makeSingleLinePatch(normalTarget, "hello", "world")
	res, err := eng.Call(ctx, "apply_patch", map[string]any{"patch": normalPatch, "dry_run": true})
	if err != nil {
		t.Fatalf("apply_patch(../ws/normal.txt) unexpected error: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res)
	}
	files, _ := m["files"].([]map[string]any)
	if len(files) != 1 || files[0]["path"] != "normal.txt" {
		t.Fatalf("unexpected apply_patch files result: %#v", files)
	}
}
