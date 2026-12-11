package hostpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveBlocksWorkspaceWTInHostMode(t *testing.T) {
	parent := t.TempDir()
	t.Setenv("HOME", parent)

	root := filepath.Join(parent, "ws")
	wtDir := filepath.Join(root, ".wt", "stream-1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtFile := filepath.Join(wtDir, "secret.txt")
	if err := os.WriteFile(wtFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(outside, ".wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "ok.txt")
	if err := os.WriteFile(outsideFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtLink := filepath.Join(outside, "wt-link")
	if err := os.Symlink(wtDir, wtLink); err != nil {
		t.Fatal(err)
	}

	blocked := []string{
		filepath.Join("..", "ws", ".wt", "stream-1", "secret.txt"),
		filepath.Join(root, ".wt", "stream-1", "secret.txt"),
		"~/ws/.wt/stream-1/secret.txt",
		filepath.Join(wtLink, "secret.txt"),
		filepath.Join(wtLink, "new.txt"),
		filepath.Join("..", "ws", ".harness", "state.json"),
		"~/ws/.harness/state.json",
		filepath.Join("..", "ws", ".git", "config"),
	}
	for _, raw := range blocked {
		if got, err := Resolve(root, raw, true); err == nil {
			t.Errorf("Resolve(%q, allowHost=true) = %q, want error", raw, got)
		}
	}

	wantOutside, err := filepath.EvalSymlinks(outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		outsideFile,
		"~/outside/ok.txt",
		filepath.Join("..", "outside", "ok.txt"),
	}
	for _, raw := range allowed {
		got, err := Resolve(root, raw, true)
		if err != nil {
			t.Errorf("Resolve(%q, allowHost=true) unexpected error: %v", raw, err)
			continue
		}
		if got != wantOutside {
			t.Errorf("Resolve(%q, allowHost=true) = %q, want %q", raw, got, wantOutside)
		}
	}

	// Non-workspace .wt outside root remains accessible in host mode.
	if got, err := Resolve(root, filepath.Join("..", "outside", ".wt", "external.txt"), true); err != nil || got == "" {
		t.Errorf("Resolve outside .wt failed: got=%q err=%v", got, err)
	}

	// A scoped workspace rooted inside .wt still resolves its own files.
	for _, allowHost := range []bool{false, true} {
		if got, err := Resolve(wtDir, "secret.txt", allowHost); err != nil || got == "" {
			t.Errorf("Resolve(wtDir, secret.txt, allowHost=%v) failed: got=%q err=%v", allowHost, got, err)
		}
	}
}
