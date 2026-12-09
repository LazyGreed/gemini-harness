package hostpath_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

func TestResolveBlocksHarnessSymlinkForNewFiles(t *testing.T) {
	root := t.TempDir()
	harness := filepath.Join(root, ".harness", "private")
	if err := os.MkdirAll(harness, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(outside, "sneaky")
	if err := os.Symlink(harness, link); err != nil {
		t.Fatal(err)
	}

	// Existing target via symlink must be blocked in host mode.
	if _, err := hostpath.Resolve(root, link, true); err == nil {
		t.Fatal("expected symlink to .harness to be blocked")
	}
	// Non-existent new file through symlink to .harness must ALSO be blocked in host mode.
	if _, err := hostpath.Resolve(root, filepath.Join(link, "new-secret.txt"), true); err == nil {
		t.Fatal("expected new file under symlink to .harness to be blocked")
	}

	// Legitimate outside path allowed in host mode, blocked in sandbox mode.
	okFile := filepath.Join(outside, "ok.txt")
	if got, err := hostpath.Resolve(root, okFile, true); err != nil || got == "" {
		t.Fatalf("expected outside host path allowed, got %q %v", got, err)
	}
	if _, err := hostpath.Resolve(root, okFile, false); err == nil {
		t.Fatal("expected outside path blocked in sandbox mode")
	}
}

func TestResolveBlocksGitAndSandboxWTSymlinks(t *testing.T) {
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	wtDir := filepath.Join(root, ".wt", "stream-one")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gitDir, filepath.Join(root, "git-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wtDir, filepath.Join(root, "wt-alias")); err != nil {
		t.Fatal(err)
	}

	// .git symlink must be blocked in both sandbox and host modes.
	if _, err := hostpath.Resolve(root, "git-alias/config", false); err == nil {
		t.Fatal("expected sandbox symlink into .git to be blocked")
	}
	if _, err := hostpath.Resolve(root, "git-alias/config", true); err == nil {
		t.Fatal("expected host symlink into .git to be blocked")
	}
	// .wt symlink must be blocked in sandbox mode.
	if _, err := hostpath.Resolve(root, "wt-alias/file.txt", false); err == nil {
		t.Fatal("expected sandbox symlink into .wt to be blocked")
	}
}
