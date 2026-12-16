//go:build linux

package compute_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
)

func TestFileEditFailureDiagnosticsAndMultiEditDiff(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	content := strings.Join([]string{
		"package main",
		"",
		"func computeScore(alpha int, beta int) int {",
		"\treturn alpha + beta",
		"}",
		"",
		"var dup = 1",
		"var dup = 1",
		"var dup = 1",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. file_edit old_text not found includes nearest match snippet with 1-based line numbers.
	_, err = e.Call(context.Background(), "file_edit", map[string]any{
		"path":     "main.go",
		"old_text": "func computeScore(alpha int, gamma int) int {\n\treturn alpha + gamma\n}",
		"new_text": "func computeScore() int { return 0 }",
	})
	if err == nil {
		t.Fatal("expected file_edit not-found error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "nearest match") || !strings.Contains(msg, "3: func computeScore(alpha int, beta int) int {") {
		t.Fatalf("expected nearest match snippet with 1-based line number, got: %s", msg)
	}

	// 2. file_edit multiple matches includes exact 1-based line numbers.
	_, err = e.Call(context.Background(), "file_edit", map[string]any{
		"path":     "main.go",
		"old_text": "var dup = 1",
		"new_text": "var dup = 2",
	})
	if err == nil {
		t.Fatal("expected file_edit multi-match error")
	}
	msg = err.Error()
	if !strings.Contains(msg, "3 occurrences") || !strings.Contains(msg, "7, 8, 9") {
		t.Fatalf("expected 1-based line numbers 7, 8, 9 in error, got: %s", msg)
	}

	// 3. multi_edit not found includes nearest match snippet with 1-based line numbers.
	_, err = devtools.ApplyMultiEdit(root, []devtools.EditSpec{{
		Path:    "main.go",
		OldText: "func computeScore(alpha int, gamma int) int {",
		NewText: "func computeScore() int {",
	}}, false, false)
	if err == nil || !strings.Contains(err.Error(), "3: func computeScore(alpha int, beta int) int {") {
		t.Fatalf("expected multi_edit nearest match snippet, got: %v", err)
	}

	// 4. multi_edit multiple matches includes exact 1-based line numbers.
	_, err = devtools.ApplyMultiEdit(root, []devtools.EditSpec{{
		Path:    "main.go",
		OldText: "var dup = 1",
		NewText: "var dup = 2",
	}}, false, false)
	if err == nil || !strings.Contains(err.Error(), "7, 8, 9") {
		t.Fatalf("expected multi_edit match line numbers 7, 8, 9, got: %v", err)
	}

	// 5. multi_edit success populates unified Diff on MultiEditFileResult.
	res, err := devtools.ApplyMultiEdit(root, []devtools.EditSpec{{
		Path:    "main.go",
		OldText: "return alpha + beta",
		NewText: "return alpha * beta",
	}}, false, false)
	if err != nil {
		t.Fatalf("ApplyMultiEdit failed: %v", err)
	}
	if len(res.Files) != 1 || !strings.Contains(res.Files[0].Diff, "-	return alpha + beta") || !strings.Contains(res.Files[0].Diff, "+	return alpha * beta") {
		t.Fatalf("expected unified diff on MultiEditFileResult, got: %+v", res.Files)
	}
}

func TestPatchFailureIncludesNumberedContextLines(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	orig := strings.Join([]string{
		"line one",
		"line two",
		"line three",
		"line four",
		"line five",
		"line six",
		"line seven",
		"line eight",
		"line nine",
		"line ten",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	badDiff := "--- a/notes.txt\n+++ b/notes.txt\n@@ -5,3 +5,3 @@\n line five\n-nonexistent line\n+replacement\n line seven\n"
	_, err = e.Call(context.Background(), "apply_patch", map[string]any{"patch": badDiff})
	if err == nil {
		t.Fatal("expected apply_patch mismatch error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "2: line two") || !strings.Contains(msg, "5: line five") || !strings.Contains(msg, "10: line ten") {
		t.Fatalf("expected numbered lines around M (M-3..M+5) in error, got:\n%s", msg)
	}
}

func TestDefaultIgnoredDirMatchesDotVenvPrefix(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	if err := os.MkdirAll(filepath.Join(root, ".venv-lamq", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".venv-lamq", "lib", "hidden.py"), []byte("NEEDLE_TOKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "visible.py"), []byte("NEEDLE_TOKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	treeRes := call(t, e, "file_tree", map[string]any{"path": ".", "max_depth": 3})
	if strings.Contains(treeRes["tree"].(string), ".venv-lamq") {
		t.Fatalf("expected .venv-lamq to be ignored in file_tree by default, got:\n%s", treeRes["tree"])
	}

	searchRes := call(t, e, "file_search", map[string]any{"path": ".", "pattern": "NEEDLE_TOKEN"})
	if searchRes["count"].(int) != 1 {
		t.Fatalf("expected 1 search match (excluding .venv-lamq), got: %+v", searchRes)
	}
}

func TestShellExecBashDefaultGracefulTimeoutAndMergeStderr(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// 1. Default shell is /bin/bash when present.
	if _, err := os.Stat("/bin/bash"); err == nil {
		res := call(t, e, "shell_exec", map[string]any{
			"command": `[[ "bash" == "bash" ]] && printf "%s" "${BASH_VERSION:-}"`,
		})
		if res["ok"] != true || strings.TrimSpace(res["stdout"].(string)) == "" {
			t.Fatalf("expected /bin/bash default execution with BASH_VERSION, got: %+v", res)
		}
	}

	// 2. Command with TimeoutSec uses timeout --kill-after=2s --signal=TERM without --foreground
	// so process-group children are also terminated on timeout.
	cmd, err := e.Command(context.Background(), compute.Request{
		Command:    "echo hi",
		TimeoutSec: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cmd.Args, "--kill-after=2s") || !slices.Contains(cmd.Args, "--signal=TERM") || slices.Contains(cmd.Args, "--foreground") {
		t.Fatalf("expected --kill-after=2s and --signal=TERM without --foreground in timeout args, got: %v", cmd.Args)
	}

	// 3. merge_stderr interleaves stdout and stderr into stdout with empty stderr.
	res := call(t, e, "shell_exec", map[string]any{
		"command":      "echo OUT_FIRST; echo ERR_SECOND >&2; echo OUT_THIRD",
		"merge_stderr": true,
	})
	stdout := res["stdout"].(string)
	stderr := res["stderr"].(string)
	if stderr != "" {
		t.Fatalf("expected empty stderr when merge_stderr=true, got %q", stderr)
	}
	i1 := strings.Index(stdout, "OUT_FIRST")
	i2 := strings.Index(stdout, "ERR_SECOND")
	i3 := strings.Index(stdout, "OUT_THIRD")
	if i1 < 0 || i2 < 0 || i3 < 0 || !(i1 < i2 && i2 < i3) {
		t.Fatalf("expected chronologically interleaved output, got %q", stdout)
	}
}
