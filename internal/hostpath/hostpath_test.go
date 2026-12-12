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

func TestResolveBlocksDanglingSymlinks(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{
		root,
		filepath.Join(root, ".harness", "private"),
		filepath.Join(root, ".git", "hooks"),
		filepath.Join(root, ".wt", "stream-1"),
		outside,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Dangling symlinks pointing to non-existent targets in forbidden/outside locations.
	mustSymlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}

	mustSymlink(filepath.Join(outside, "missing.png"), filepath.Join(root, "escape-leaf.png"))
	mustSymlink(filepath.Join(outside, "missingdir"), filepath.Join(root, "escape-dir"))
	mustSymlink(filepath.Join(root, ".harness", "private", "pwn.png"), filepath.Join(root, "harness-link.png"))
	mustSymlink(filepath.Join(root, ".git", "hooks", "pwn.png"), filepath.Join(root, "git-link.png"))
	mustSymlink(filepath.Join(root, ".wt", "stream-1", "pwn.png"), filepath.Join(root, "wt-link.png"))
	mustSymlink("chain-b.png", filepath.Join(root, "chain-a.png"))
	mustSymlink(filepath.Join("..", "outside", "chain-missing.png"), filepath.Join(root, "chain-b.png"))
	mustSymlink("loop-b", filepath.Join(root, "loop-a"))
	mustSymlink("loop-a", filepath.Join(root, "loop-b"))
	mustSymlink(filepath.Join("shots", "ok.png"), filepath.Join(root, "in-ws-link.png"))

	workspaceBlocked := []string{
		"escape-leaf.png",
		filepath.Join("escape-dir", "sub", "file.png"),
		"harness-link.png",
		"git-link.png",
		"wt-link.png",
		"chain-a.png",
		"loop-a",
	}
	for _, raw := range workspaceBlocked {
		if got, err := Resolve(root, raw, false); err == nil {
			t.Errorf("Resolve(%q, allowHost=false) = %q, want error", raw, got)
		}
	}

	// Protected workspace directories remain blocked even in host mode.
	hostBlocked := []string{
		"harness-link.png",
		"git-link.png",
		"wt-link.png",
		"loop-a",
	}
	for _, raw := range hostBlocked {
		if got, err := Resolve(root, raw, true); err == nil {
			t.Errorf("Resolve(%q, allowHost=true) = %q, want error", raw, got)
		}
	}

	// Dangling symlink staying inside workspace resolves cleanly.
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(root, "in-ws-link.png", false)
	if err != nil {
		t.Fatalf("Resolve(in-ws-link.png, allowHost=false) unexpected error: %v", err)
	}
	want := filepath.Join(canonicalRoot, "shots", "ok.png")
	if got != want {
		t.Errorf("Resolve(in-ws-link.png) = %q, want %q", got, want)
	}
}
