//go:build linux

package compute_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func TestApplyPatchMultiFileAndGuards(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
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

func TestApplyPatchHeaderPrefixModeAndSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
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

	// 3. Native mode blocks symlink escapes in apply_patch.
	sbRoot := t.TempDir()
	outsideDir := t.TempDir()
	writeFixture(t, filepath.Join(outsideDir, "secret.txt"), "outside\n")
	if err := os.Symlink(outsideDir, filepath.Join(sbRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	sb, err := compute.New(compute.Config{Root: sbRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	escapeDiff := "--- a/escape/secret.txt\n+++ b/escape/secret.txt\n@@ -1 +1 @@\n-outside\n+pwned\n"
	if _, err := sb.Call(context.Background(), "apply_patch", map[string]any{"patch": escapeDiff}); err == nil {
		t.Fatal("expected apply_patch symlink escape to fail")
	}
}

func TestApplyPatchFuzzyContextShiftAndWhitespace(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	var src strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&src, "filler %d\n", i)
	}
	src.WriteString("func value() int {\n    return 1\n}\n")
	writeFixture(t, filepath.Join(root, "a.go"), src.String())

	// The hunk header claims line 1 while the real context starts at line 11.
	// The removed line also differs only by whitespace, exercising both the
	// bounded offset search and whitespace-normalized fallback.
	diff := `--- a/a.go
+++ b/a.go
@@ -1,3 +1,3 @@
 func value() int {
-return 1
+    return 2
 }
`
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": diff}); err != nil {
		t.Fatalf("fuzzy patch failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "    return 2\n") || strings.Contains(string(got), "return 1") {
		t.Fatalf("unexpected fuzzy result: %q", string(got))
	}
	if !strings.Contains(string(got), "filler 10\n") {
		t.Fatalf("fuzzy patch lost leading context: %q", string(got))
	}
}

func TestApplyPatchAmbiguousContextRejected(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	var src strings.Builder
	src.WriteString("other\n")
	for i := 0; i < 10; i++ {
		src.WriteString("target\n")
	}
	original := src.String()
	writeFixture(t, filepath.Join(root, "a.txt"), original)

	diff := `--- a/a.txt
+++ b/a.txt
@@ -1 +1 @@
-target
+changed
`
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": diff}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous context error, got %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("ambiguous patch modified file: %q", string(got))
	}
}

func TestApplyPatchHintDisambiguatesDuplicateContext(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	writeFixture(t, filepath.Join(root, "a.txt"), "target\nmiddle\ntarget\n")
	diff := `--- a/a.txt
+++ b/a.txt
@@ -1 +1 @@
-target
+changed
`
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": diff}); err != nil {
		t.Fatalf("hinted duplicate patch failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "changed\nmiddle\ntarget\n" {
		t.Fatalf("expected hinted occurrence to change, got %q", string(got))
	}
}

func TestApplyPatchRejectsContextOutsideFuzzWindow(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	var src strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&src, "filler %d\n", i)
	}
	src.WriteString("unique context\n")
	writeFixture(t, filepath.Join(root, "a.txt"), src.String())

	diff := `--- a/a.txt
+++ b/a.txt
@@ -1 +1 @@
-unique context
+changed
`
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": diff}); err == nil {
		t.Fatal("expected context outside fuzz window to fail")
	}
}

func TestApplyPatchRejectsSymlinksHardlinksProtectedAndOversized(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// 1. Direct symlink inside workspace must be rejected.
	realFile := filepath.Join(root, "real.txt")
	writeFixture(t, realFile, "hello\n")
	if err := os.Symlink(realFile, filepath.Join(root, "sym.txt")); err != nil {
		t.Fatal(err)
	}
	symDiff := "--- a/sym.txt\n+++ b/sym.txt\n@@ -1 +1 @@\n-hello\n+pwned\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": symDiff}); err == nil {
		t.Fatal("expected symlink patch target to fail")
	}

	// 2. Hardlinked file (Nlink > 1) must be rejected.
	hardOrig := filepath.Join(root, "hard-orig.txt")
	hardLink := filepath.Join(root, "hard-link.txt")
	writeFixture(t, hardOrig, "hello\n")
	if err := os.Link(hardOrig, hardLink); err != nil {
		t.Fatal(err)
	}
	hardDiff := "--- a/hard-link.txt\n+++ b/hard-link.txt\n@@ -1 +1 @@\n-hello\n+changed\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": hardDiff}); err == nil {
		t.Fatal("expected hardlinked patch target to fail")
	}
	hardDel := "--- a/hard-link.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-hello\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": hardDel}); err == nil {
		t.Fatal("expected hardlinked delete target to fail")
	}

	// 3. Symlink into .git or .wt must be rejected canonically.
	writeFixture(t, filepath.Join(root, ".git", "config"), "orig\n")
	if err := os.Symlink(filepath.Join(root, ".git"), filepath.Join(root, "git-link")); err != nil {
		t.Fatal(err)
	}
	gitDiff := "--- a/git-link/config\n+++ b/git-link/config\n@@ -1 +1 @@\n-orig\n+hacked\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": gitDiff}); err == nil {
		t.Fatal("expected symlink into .git to fail")
	}

	// 4. Oversized file (> maxFileSize) must be rejected.
	bigPath := filepath.Join(root, "big.txt")
	if err := os.WriteFile(bigPath, make([]byte, compute.MaxFileSize+1), 0o644); err != nil {
		t.Fatal(err)
	}
	bigDiff := "--- a/big.txt\n+++ b/big.txt\n@@ -1 +1 @@\n-a\n+b\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": bigDiff}); err == nil {
		t.Fatal("expected oversized patch target to fail")
	}
}

func TestApplyPatchCRLFPreservedAndEOFNewlineMarkers(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// 1. CRLF file patched with LF unified diff preserves CRLF.
	crlfPath := filepath.Join(root, "win.txt")
	writeFixture(t, crlfPath, "alpha\r\nbeta\r\ngamma\r\n")
	crlfDiff := "--- a/win.txt\n+++ b/win.txt\n@@ -1,3 +1,3 @@\n alpha\n-beta\n+BETA\n gamma\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": crlfDiff}); err != nil {
		t.Fatalf("CRLF patch failed: %v", err)
	}
	got, err := os.ReadFile(crlfPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "alpha\r\nBETA\r\ngamma\r\n" {
		t.Fatalf("expected CRLF preserved, got %q", string(got))
	}

	// 2. Remove trailing newline via "\ No newline at end of file" after '+'.
	stripPath := filepath.Join(root, "strip.txt")
	writeFixture(t, stripPath, "first\nsecond\n")
	stripDiff := "--- a/strip.txt\n+++ b/strip.txt\n@@ -1,2 +1,2 @@\n first\n-second\n+second\n\\ No newline at end of file\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": stripDiff}); err != nil {
		t.Fatalf("strip trailing newline patch failed: %v", err)
	}
	got, _ = os.ReadFile(stripPath)
	if string(got) != "first\nsecond" {
		t.Fatalf("expected trailing newline removed, got %q", string(got))
	}

	// 3. Add trailing newline via "\ No newline at end of file" after '-' only.
	addNLPath := filepath.Join(root, "addnl.txt")
	writeFixture(t, addNLPath, "first\nsecond")
	addNLDiff := "--- a/addnl.txt\n+++ b/addnl.txt\n@@ -1,2 +1,2 @@\n first\n-second\n\\ No newline at end of file\n+second\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": addNLDiff}); err != nil {
		t.Fatalf("add trailing newline patch failed: %v", err)
	}
	got, _ = os.ReadFile(addNLPath)
	if string(got) != "first\nsecond\n" {
		t.Fatalf("expected trailing newline added, got %q", string(got))
	}

	// 4. Create new file without trailing newline when "\ No newline at end of file" follows '+'.
	newNoNLPath := filepath.Join(root, "new_nonl.txt")
	newNoNLDiff := "--- /dev/null\n+++ b/new_nonl.txt\n@@ -0,0 +1,2 @@\n+one\n+two\n\\ No newline at end of file\n"
	if _, err := e.Call(context.Background(), "apply_patch", map[string]any{"patch": newNoNLDiff}); err != nil {
		t.Fatalf("new file without trailing newline patch failed: %v", err)
	}
	got, _ = os.ReadFile(newNoNLPath)
	if string(got) != "one\ntwo" {
		t.Fatalf("expected new file without trailing newline, got %q", string(got))
	}
}
