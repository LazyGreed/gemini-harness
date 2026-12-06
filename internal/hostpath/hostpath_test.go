package hostpath

import (
	"os"
	"path/filepath"
	"testing"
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
	if _, err := Resolve(root, link, true); err == nil {
		t.Fatal("expected symlink to .harness to be blocked")
	}
	// Non-existent new file through symlink to .harness must ALSO be blocked in host mode.
	if _, err := Resolve(root, filepath.Join(link, "new-secret.txt"), true); err == nil {
		t.Fatal("expected new file under symlink to .harness to be blocked")
	}

	// Legitimate outside path allowed in host mode, blocked in sandbox mode.
	okFile := filepath.Join(outside, "ok.txt")
	if got, err := Resolve(root, okFile, true); err != nil || got == "" {
		t.Fatalf("expected outside host path allowed, got %q %v", got, err)
	}
	if _, err := Resolve(root, okFile, false); err == nil {
		t.Fatal("expected outside path blocked in sandbox mode")
	}
}
