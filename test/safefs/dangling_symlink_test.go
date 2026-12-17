package safefs_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

func TestResolveConfinedRejectsDanglingSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	danglingTarget := filepath.Join(outside, "does-not-exist", "pwn.txt")
	linkPath := filepath.Join(root, "escape-link")
	if err := os.Symlink(danglingTarget, linkPath); err != nil {
		t.Fatal(err)
	}

	if _, err := safefs.ResolveConfined(root, "escape-link"); !errors.Is(err, safefs.ErrPathEscape) {
		t.Fatalf("ResolveConfined(dangling escape) = %v, want ErrPathEscape", err)
	}
	if _, err := safefs.ResolveRelative(root, "escape-link"); !errors.Is(err, safefs.ErrPathEscape) {
		t.Fatalf("ResolveRelative(dangling escape) = %v, want ErrPathEscape", err)
	}
	if _, err := safefs.ResolveConfined(root, "escape-link/nested/file.txt"); !errors.Is(err, safefs.ErrPathEscape) {
		t.Fatalf("ResolveConfined(dangling escape nested) = %v, want ErrPathEscape", err)
	}
}

func TestResolveConfinedRejectsDanglingSymlinkToProtected(t *testing.T) {
	root := t.TempDir()
	harnessLink := filepath.Join(root, "to-harness")
	if err := os.Symlink(filepath.Join(root, ".harness", "private", "new-secret.json"), harnessLink); err != nil {
		t.Fatal(err)
	}
	if _, err := safefs.ResolveConfined(root, "to-harness"); !errors.Is(err, safefs.ErrProtectedPath) {
		t.Fatalf("ResolveConfined(dangling .harness) = %v, want ErrProtectedPath", err)
	}

	gitLink := filepath.Join(root, "to-git")
	if err := os.Symlink(filepath.Join(root, ".git", "hooks", "pre-commit"), gitLink); err != nil {
		t.Fatal(err)
	}
	if _, err := safefs.ResolveRelative(root, "to-git"); !errors.Is(err, safefs.ErrProtectedPath) {
		t.Fatalf("ResolveRelative(dangling .git) = %v, want ErrProtectedPath", err)
	}
}

func TestResolveConfinedRejectsSymlinkLoop(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	if _, err := safefs.ResolveConfined(root, "a"); err == nil {
		t.Fatal("expected symlink loop to return an error")
	}
}
