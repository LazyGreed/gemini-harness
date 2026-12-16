package compute

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func setupComputeWTBypassTest(t *testing.T) (*Engine, string, string) {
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

	eng, err := New(Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	wtDir := filepath.Join(eng.cfg.Root, ".wt", "stream-1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "secret.txt"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(eng.cfg.Root, "normal.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "ok.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return eng, eng.cfg.Root, outsideFile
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

func TestResolvePatchTargetBlocksWorkspaceWTBypass(t *testing.T) {
	eng, root, outsideFile := setupComputeWTBypassTest(t)

	blocked := []string{
		filepath.Join("..", "ws", ".wt", "stream-1", "secret.txt"),
		filepath.Join(root, ".wt", "stream-1", "secret.txt"),
		"~/ws/.wt/stream-1/secret.txt",
		filepath.Join("..", "ws", ".harness", "state.json"),
		filepath.Join("..", "ws", ".git", "config"),
	}
	for _, target := range blocked {
		if rel, abs, err := eng.resolvePatchTarget(target); err == nil {
			t.Errorf("resolvePatchTarget(%q) = (%q, %q), want error", target, rel, abs)
		}
	}

	if _, abs, err := eng.resolvePatchTarget(outsideFile); err != nil || abs == "" {
		t.Errorf("resolvePatchTarget(outsideFile) failed: abs=%q err=%v", abs, err)
	}

	rel, abs, err := eng.resolvePatchTarget(filepath.Join("..", "ws", "normal.txt"))
	if err != nil {
		t.Fatalf("resolvePatchTarget(../ws/normal.txt) unexpected error: %v", err)
	}
	wantAbs := filepath.Join(root, "normal.txt")
	if rel != "normal.txt" || abs != wantAbs {
		t.Errorf("resolvePatchTarget(../ws/normal.txt) = (%q, %q), want (%q, %q)", rel, abs, "normal.txt", wantAbs)
	}
}
