package workflow_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestStoreProtectedChecksBlockDanglingSymlinks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	outside := t.TempDir()

	for _, d := range []string{
		filepath.Join(ws, ".harness", "private", "sub"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, "sub"),
		filepath.Join(ws, "nested"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	mustSymlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}

	// Relative dangling symlinks inside workspace.
	mustSymlink(filepath.Join(".harness", "private", "new"), filepath.Join(ws, "rel-priv"))
	mustSymlink(filepath.Join("..", ".harness", "private", "new"), filepath.Join(ws, "sub", "rel-priv"))
	mustSymlink(filepath.Join(".git", "new"), filepath.Join(ws, "rel-git"))
	mustSymlink(filepath.Join("..", ".git", "new"), filepath.Join(ws, "sub", "rel-git"))

	// Absolute dangling symlinks both inside workspace and outside workspace.
	mustSymlink(filepath.Join(ws, ".harness", "private", "new"), filepath.Join(ws, "abs-priv"))
	mustSymlink(filepath.Join(ws, ".git", "new"), filepath.Join(ws, "abs-git"))
	mustSymlink(filepath.Join(ws, ".harness", "private", "new"), filepath.Join(outside, "ext-priv"))
	mustSymlink(filepath.Join(ws, ".git", "new"), filepath.Join(outside, "ext-git"))

	// Symlinked parent directory + relative ".." dangling symlink landing in .harness/private.
	mustSymlink(filepath.Join(ws, ".harness", "private", "sub"), filepath.Join(ws, "dir-alias"))
	mustSymlink(filepath.Join("..", "escaped-new"), filepath.Join(ws, ".harness", "private", "sub", "up-dangling"))

	// Chained, looping, and deep symlink chains.
	mustSymlink("chain-priv-2", filepath.Join(ws, "chain-priv-1"))
	mustSymlink(filepath.Join(".harness", "private", "new"), filepath.Join(ws, "chain-priv-2"))
	mustSymlink("chain-git-2", filepath.Join(ws, "chain-git-1"))
	mustSymlink(filepath.Join(".git", "new"), filepath.Join(ws, "chain-git-2"))
	mustSymlink("loop-b", filepath.Join(ws, "loop-a"))
	mustSymlink("loop-a", filepath.Join(ws, "loop-b"))
	mustSymlink(filepath.Join("dloop-b", "missing"), filepath.Join(ws, "dloop-a"))
	mustSymlink("dloop-a", filepath.Join(ws, "dloop-b"))

	chainDir := filepath.Join(ws, "longchain")
	if err := os.MkdirAll(chainDir, 0o755); err != nil {
		t.Fatalf("mkdir longchain: %v", err)
	}
	for i := 0; i <= 42; i++ {
		next := fmt.Sprintf("hop-%d", i+1)
		if i == 42 {
			next = "nonexistent-end"
		}
		mustSymlink(next, filepath.Join(chainDir, fmt.Sprintf("hop-%d", i)))
	}

	// Verify project_manage upsert blocks all dangling symlinks into .harness/private/<new>,
	// .git/<new>, chained symlinks, symlink loops, and excessive hop chains.
	cases := []struct {
		name    string
		raw     string
		wantSub string
	}{
		{name: "rel_priv", raw: "rel-priv", wantSub: "private harness"},
		{name: "rel_priv_nested_child", raw: filepath.Join("rel-priv", "child"), wantSub: "private harness"},
		{name: "sub_rel_priv", raw: filepath.Join("sub", "rel-priv"), wantSub: "private harness"},
		{name: "abs_priv_in_ws", raw: filepath.Join(ws, "abs-priv"), wantSub: "private harness"},
		{name: "ext_abs_priv", raw: filepath.Join(outside, "ext-priv"), wantSub: "private harness"},
		{name: "ext_abs_priv_child", raw: filepath.Join(outside, "ext-priv", "child"), wantSub: "private harness"},
		{name: "chained_priv", raw: "chain-priv-1", wantSub: "private harness"},
		{name: "symlinked_parent_dotdot_private", raw: filepath.Join("dir-alias", "up-dangling"), wantSub: "private harness"},
		{name: "rel_git", raw: "rel-git", wantSub: "restricted"},
		{name: "sub_rel_git", raw: filepath.Join("sub", "rel-git"), wantSub: "restricted"},
		{name: "abs_git_in_ws", raw: filepath.Join(ws, "abs-git"), wantSub: "restricted"},
		{name: "ext_abs_git", raw: filepath.Join(outside, "ext-git"), wantSub: "restricted"},
		{name: "ext_abs_git_child", raw: filepath.Join(outside, "ext-git", "sub"), wantSub: "restricted"},
		{name: "chained_git", raw: "chain-git-1", wantSub: "restricted"},
		{name: "direct_loop_rel", raw: "loop-a", wantSub: "resolve workspace path"},
		{name: "dangling_loop_rel", raw: "dloop-a", wantSub: "resolve workspace path"},
		{name: "dangling_loop_abs", raw: filepath.Join(ws, "dloop-a"), wantSub: "resolve workspace path"},
		{name: "exceeds_hop_bound", raw: filepath.Join("longchain", "hop-0"), wantSub: "resolve workspace path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.Call(context.Background(), "project_manage", map[string]any{
				"action":     "upsert",
				"project_id": "proj-" + tc.name,
				"name":       "Proj " + tc.name,
				"root_path":  tc.raw,
			})
			if err == nil {
				t.Fatalf("project_manage upsert(%q) succeeded, want error containing %q", tc.raw, tc.wantSub)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
				t.Fatalf("project_manage upsert(%q) error = %v, want substring %q", tc.raw, err, tc.wantSub)
			}
		})
	}
}
