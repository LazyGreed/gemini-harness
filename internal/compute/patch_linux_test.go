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

func TestApplyPatchHeaderPrefixModeAndSandboxSymlink(t *testing.T) {
	root := t.TempDir()
	e, err := New(Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// 1. Patch headers for a/b/foo.go and b/foo.go must not double-strip prefixes.
	writeFixture(t, filepath.Join(root, "a/b/foo.go"), "package b\n\nconst v = 1\n")
	writeFixture(t, filepath.Join(root, "b/bar.go"), "package b\n\nconst w = 1\n")

	abDiff := `--- a/a/b/foo.go
+++ b/a/b/foo.go
@@ -1,3 +1,3 @@
 package b
 
-const v = 1
+const v = 2
--- a/b/bar.go
+++ b/b/bar.go
@@ -1,3 +1,3 @@
 package b
 
-const w = 1
+const w = 2
`
	res, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": abDiff})
	if err != nil || res.(map[string]any)["count"] != 2 {
		t.Fatalf("apply_patch for a/b/foo.go failed: %v %v", res, err)
	}
	gotAB, err := os.ReadFile(filepath.Join(root, "a/b/foo.go"))
	if err != nil || string(gotAB) != "package b\n\nconst v = 2\n" {
		t.Fatalf("unexpected a/b/foo.go content: %q %v", string(gotAB), err)
	}
	gotB, err := os.ReadFile(filepath.Join(root, "b/bar.go"))
	if err != nil || string(gotB) != "package b\n\nconst w = 2\n" {
		t.Fatalf("unexpected b/bar.go content: %q %v", string(gotB), err)
	}

	// 2. Preserve +x executable bit on patched files.
	scriptPath := filepath.Join(root, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	scriptDiff := "--- a/run.sh\n+++ b/run.sh\n@@ -1,2 +1,2 @@\n #!/bin/sh\n-echo old\n+echo new\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": scriptDiff}); err != nil {
		t.Fatalf("apply_patch on executable failed: %v", err)
	}
	info, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 || info.Mode().Perm() != 0o755 {
		t.Fatalf("expected executable mode 0755 to be preserved, got %#o", info.Mode().Perm())
	}

	// 3. Sandbox mode blocks symlink escapes in apply_patch.
	sbRoot := t.TempDir()
	outsideDir := t.TempDir()
	writeFixture(t, filepath.Join(outsideDir, "secret.txt"), "outside\n")
	if err := os.Symlink(outsideDir, filepath.Join(sbRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	sb, err := New(Config{Root: sbRoot, ExecutionMode: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	escapeDiff := "--- a/escape/secret.txt\n+++ b/escape/secret.txt\n@@ -1 +1 @@\n-outside\n+pwned\n"
	if _, err := sb.Call(context.Background(), "apply_patch", map[string]any{"patch": escapeDiff}); err == nil {
		t.Fatal("expected sandbox apply_patch symlink escape to fail")
	}
}
