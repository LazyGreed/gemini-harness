package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvalDeepestAncestorDanglingSymlinks(t *testing.T) {
	ws := t.TempDir()
	canonWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("eval workspace root: %v", err)
	}

	for _, d := range []string{
		filepath.Join(ws, ".harness", "private", "sub"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, "nested"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	mustSymlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}

	// Relative and absolute dangling symlinks into protected dirs.
	mustSymlink(filepath.Join(".harness", "private", "newfile"), filepath.Join(ws, "rel-priv"))
	mustSymlink(filepath.Join(ws, ".harness", "private", "newdir"), filepath.Join(ws, "abs-priv"))
	mustSymlink(filepath.Join("..", ".git", "newref"), filepath.Join(ws, "nested", "rel-git"))
	mustSymlink(filepath.Join(ws, ".git", "newdir"), filepath.Join(ws, "abs-git"))

	// Chained dangling symlinks.
	mustSymlink("priv-hop2", filepath.Join(ws, "priv-hop1"))
	mustSymlink(filepath.Join(".harness", "private", "chained-new"), filepath.Join(ws, "priv-hop2"))

	// Symlinked parent directory + relative ".." dangling symlink landing in .harness/private.
	mustSymlink(filepath.Join(ws, ".harness", "private", "sub"), filepath.Join(ws, "dir-alias"))
	mustSymlink(filepath.Join("..", "escaped-new"), filepath.Join(ws, ".harness", "private", "sub", "up-dangling"))

	// Benign dangling symlink inside workspace.
	mustSymlink(filepath.Join("okdir", "future.txt"), filepath.Join(ws, "benign-dangling"))

	resolveCases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "relative_private_leaf",
			in:   filepath.Join(ws, "rel-priv"),
			want: filepath.Join(canonWS, ".harness", "private", "newfile"),
		},
		{
			name: "absolute_private_dir_with_child",
			in:   filepath.Join(ws, "abs-priv", "child"),
			want: filepath.Join(canonWS, ".harness", "private", "newdir", "child"),
		},
		{
			name: "relative_git_leaf",
			in:   filepath.Join(ws, "nested", "rel-git"),
			want: filepath.Join(canonWS, ".git", "newref"),
		},
		{
			name: "absolute_git_dir_with_child",
			in:   filepath.Join(ws, "abs-git", "sub"),
			want: filepath.Join(canonWS, ".git", "newdir", "sub"),
		},
		{
			name: "chained_private",
			in:   filepath.Join(ws, "priv-hop1"),
			want: filepath.Join(canonWS, ".harness", "private", "chained-new"),
		},
		{
			name: "symlinked_parent_dotdot_private",
			in:   filepath.Join(ws, "dir-alias", "up-dangling"),
			want: filepath.Join(canonWS, ".harness", "private", "escaped-new"),
		},
		{
			name: "benign_dangling",
			in:   filepath.Join(ws, "benign-dangling"),
			want: filepath.Join(canonWS, "okdir", "future.txt"),
		},
	}

	for _, tc := range resolveCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evalDeepestAncestor(tc.in)
			if err != nil {
				t.Fatalf("evalDeepestAncestor(%q) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("evalDeepestAncestor(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Direct loop, dangling loop, and chain exceeding maxSymlinkHops must all error.
	mustSymlink("loop-b", filepath.Join(ws, "loop-a"))
	mustSymlink("loop-a", filepath.Join(ws, "loop-b"))

	mustSymlink(filepath.Join("dloop-b", "missing"), filepath.Join(ws, "dloop-a"))
	mustSymlink("dloop-a", filepath.Join(ws, "dloop-b"))

	chainDir := filepath.Join(ws, "longchain")
	if err := os.MkdirAll(chainDir, 0o755); err != nil {
		t.Fatalf("mkdir longchain: %v", err)
	}
	for i := 0; i <= maxSymlinkHops+1; i++ {
		next := fmt.Sprintf("hop-%d", i+1)
		if i == maxSymlinkHops+1 {
			next = "nonexistent-end"
		}
		mustSymlink(next, filepath.Join(chainDir, fmt.Sprintf("hop-%d", i)))
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "direct_loop", in: filepath.Join(ws, "loop-a")},
		{name: "dangling_loop", in: filepath.Join(ws, "dloop-a")},
		{name: "exceeds_hop_bound", in: filepath.Join(chainDir, "hop-0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := evalDeepestAncestor(tc.in); err == nil {
				t.Fatalf("evalDeepestAncestor(%q) = %q, want error", tc.in, got)
			}
		})
	}
}

func TestStoreProtectedChecksBlockDanglingSymlinks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	outside := t.TempDir()

	for _, d := range []string{
		filepath.Join(ws, ".harness", "private"),
		filepath.Join(ws, ".git"),
		filepath.Join(ws, "sub"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	m, err := New(ws, nil)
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

	// Chained and looping symlinks.
	mustSymlink("chain-priv-2", filepath.Join(ws, "chain-priv-1"))
	mustSymlink(filepath.Join(".harness", "private", "new"), filepath.Join(ws, "chain-priv-2"))
	mustSymlink("chain-git-2", filepath.Join(ws, "chain-git-1"))
	mustSymlink(filepath.Join(".git", "new"), filepath.Join(ws, "chain-git-2"))
	mustSymlink("loop-b", filepath.Join(ws, "loop-a"))
	mustSymlink("loop-a", filepath.Join(ws, "loop-b"))
	mustSymlink(filepath.Join("dloop-b", "missing"), filepath.Join(ws, "dloop-a"))
	mustSymlink("dloop-a", filepath.Join(ws, "dloop-b"))

	// 1. relative() must block all dangling symlinks targeting .harness/private/<new> and loops.
	relPrivateCases := []struct {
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
		{name: "direct_loop_rel", raw: "loop-a", wantSub: "resolve workspace path"},
		{name: "dangling_loop_rel", raw: "dloop-a", wantSub: "resolve workspace path"},
		{name: "dangling_loop_abs", raw: filepath.Join(ws, "dloop-a"), wantSub: "resolve workspace path"},
	}
	for _, tc := range relPrivateCases {
		t.Run("relative/"+tc.name, func(t *testing.T) {
			got, err := m.store.relative(tc.raw)
			if err == nil {
				t.Fatalf("relative(%q) = %q, want error containing %q", tc.raw, got, tc.wantSub)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
				t.Fatalf("relative(%q) error = %v, want substring %q", tc.raw, err, tc.wantSub)
			}
		})
	}

	// 2. userDir() and project_manage must block dangling symlinks into .harness/private/<new>
	//    and .git/<new> at the protected-segment check (both relative and absolute, plus chains/loops).
	userDirCases := []struct {
		name    string
		raw     string
		wantSub string
	}{
		{name: "rel_priv", raw: "rel-priv", wantSub: "private harness"},
		{name: "abs_priv", raw: filepath.Join(outside, "ext-priv"), wantSub: "private harness"},
		{name: "chained_priv", raw: "chain-priv-1", wantSub: "private harness"},
		{name: "rel_git", raw: "rel-git", wantSub: "restricted"},
		{name: "sub_rel_git", raw: filepath.Join("sub", "rel-git"), wantSub: "restricted"},
		{name: "abs_git_in_ws", raw: filepath.Join(ws, "abs-git"), wantSub: "restricted"},
		{name: "ext_abs_git", raw: filepath.Join(outside, "ext-git"), wantSub: "restricted"},
		{name: "ext_abs_git_child", raw: filepath.Join(outside, "ext-git", "sub"), wantSub: "restricted"},
		{name: "chained_git", raw: "chain-git-1", wantSub: "restricted"},
		{name: "dangling_loop", raw: "dloop-a", wantSub: "resolve workspace path"},
	}
	for _, tc := range userDirCases {
		t.Run("userDir/"+tc.name, func(t *testing.T) {
			got, err := m.store.userDir(tc.raw, false)
			if err == nil {
				t.Fatalf("userDir(%q) = %q, want error containing %q", tc.raw, got, tc.wantSub)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
				t.Fatalf("userDir(%q) error = %v, want substring %q", tc.raw, err, tc.wantSub)
			}

			// Verify end-to-end project_manage upsert also rejects with the same protected reason.
			_, err = m.Call(context.Background(), "project_manage", map[string]any{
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
