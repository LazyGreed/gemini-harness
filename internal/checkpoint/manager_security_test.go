package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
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

	mgr, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Create("wt-test", []string{".wt/stream-1/target.txt"}); err == nil {
		t.Fatalf("expected checkpoint Create to reject .wt path, but succeeded")
	}
	if _, _, err := mgr.resolveFile(".wt/stream-1/target.txt"); err == nil {
		t.Fatalf("expected resolveFile to reject .wt path, but succeeded")
	}
}
