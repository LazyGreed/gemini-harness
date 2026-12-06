//go:build linux

package compute

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyPatchMultiFileAndGuards(t *testing.T) {
	root := t.TempDir()
	e, err := New(Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	writeFixture(t, filepath.Join(root, "a.txt"), "line1\nline2\nline3\nline4\n")
	writeFixture(t, filepath.Join(root, "b.txt"), "alpha\nbeta\n")

	diff := `--- a/a.txt
+++ b/a.txt
@@ -1,4 +1,4 @@
 line1
-line2
+LINE_TWO
 line3
 line4
--- a/b.txt
+++ b/b.txt
@@ -1,2 +1,3 @@
 alpha
 beta
+gamma
`
	// Dry run leaves files untouched.
	dry, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": diff, "dry_run": true})
	if err != nil || dry.(map[string]any)["count"] != 2 {
		t.Fatalf("unexpected dry_run result: %v %v", dry, err)
	}
	rawA, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	if string(rawA) != "line1\nline2\nline3\nline4\n" {
		t.Fatalf("dry_run modified a.txt: %q", string(rawA))
	}

	// Real apply updates both files cleanly.
	res, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": diff})
	if err != nil || res.(map[string]any)["count"] != 2 {
		t.Fatalf("apply_patch failed: %v %v", res, err)
	}
	rawA, _ = os.ReadFile(filepath.Join(root, "a.txt"))
	rawB, _ := os.ReadFile(filepath.Join(root, "b.txt"))
	if string(rawA) != "line1\nLINE_TWO\nline3\nline4\n" || string(rawB) != "alpha\nbeta\ngamma\n" {
		t.Fatalf("unexpected patched contents: a=%q b=%q", string(rawA), string(rawB))
	}

	// Reject protected paths and traversal.
	badDiff := "--- a/.harness/config.toml\n+++ b/.harness/config.toml\n@@ -1 +1 @@\n-a\n+b\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": badDiff}); err == nil {
		t.Fatal("expected .harness patch to fail")
	}
}
