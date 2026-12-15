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

func TestSymlinkDotDotEscapeBlocked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	outside := t.TempDir()

	for _, d := range []string{
		filepath.Join(ws, ".harness", "private", "sub"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, "nested"),
		filepath.Join(ws, "okdir"),
		filepath.Join(ws, "okdir-rel"),
		filepath.Join(ws, "okdir-abs"),
		filepath.Join(ws, "realdir"),
		filepath.Join(outside, "extok"),
		filepath.Join(outside, "extok-rel"),
		filepath.Join(outside, "extsub"),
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

	// Symlinks pointing into .harness/private and .git (both existing and dangling targets).
	mustSymlink(filepath.Join(".harness", "private", "sub"), filepath.Join(ws, "priv-dir"))
	mustSymlink(filepath.Join(".harness", "private", "missing"), filepath.Join(ws, "priv-dangling-dir"))
	mustSymlink(filepath.Join(ws, ".harness", "private", "sub"), filepath.Join(ws, "abs-priv-dir"))
	mustSymlink(filepath.Join(".git", "hooks"), filepath.Join(ws, "git-dir"))
	mustSymlink(filepath.Join(".git", "missing"), filepath.Join(ws, "git-dangling-dir"))
	mustSymlink(filepath.Join(ws, ".git", "hooks"), filepath.Join(ws, "abs-git-dir"))

	rawJoin := func(parts ...string) string {
		return strings.Join(parts, string(filepath.Separator))
	}

	// Dangling symlinks whose targets use symdir/.. to escape into .harness/private or .git.
	// Lexical filepath.Join/filepath.Clean would collapse symdir/.. before resolving symdir.
	mustSymlink(rawJoin("priv-dir", "..", "okdir"), filepath.Join(ws, "dangling-priv-dotdot"))
	mustSymlink(rawJoin("priv-dangling-dir", "..", "okdir"), filepath.Join(ws, "dangling-priv-missing-dotdot"))
	mustSymlink(rawJoin(ws, "abs-priv-dir", "..", "okdir"), filepath.Join(ws, "abs-dangling-priv-dotdot"))
	mustSymlink(rawJoin("git-dir", "..", "okdir"), filepath.Join(ws, "dangling-git-dotdot"))
	mustSymlink(rawJoin("git-dangling-dir", "..", "okdir"), filepath.Join(ws, "dangling-git-missing-dotdot"))
	mustSymlink(rawJoin(ws, "abs-git-dir", "..", "okdir"), filepath.Join(ws, "abs-dangling-git-dotdot"))

	// Relative symlinks from nested directory using ../symdir/..
	mustSymlink(rawJoin("..", "priv-dir", "..", "secret"), filepath.Join(ws, "nested", "rel-priv-dotdot"))
	mustSymlink(rawJoin("..", "git-dir", "..", "newref"), filepath.Join(ws, "nested", "rel-git-dotdot"))

	// External dangling symlinks targeting workspace symdir/..
	mustSymlink(rawJoin(ws, "priv-dir", "..", "extsecret"), filepath.Join(outside, "ext-priv-dotdot"))
	mustSymlink(rawJoin(ws, "git-dir", "..", "extgit"), filepath.Join(outside, "ext-git-dotdot"))

	// Chained symlinks with .. across multiple hops.
	mustSymlink(rawJoin("chain-priv-mid", "..", "chained-secret"), filepath.Join(ws, "chain-priv-entry"))
	mustSymlink("priv-dir", filepath.Join(ws, "chain-priv-mid"))
	mustSymlink(rawJoin("chain-git-mid", "..", "chained-git"), filepath.Join(ws, "chain-git-entry"))
	mustSymlink("git-dir", filepath.Join(ws, "chain-git-mid"))

	// Nonexistent prefix climbed back out of into a symlinked directory.
	mustSymlink(rawJoin("nonexistent", "..", "priv-dir", "..", "back-secret"), filepath.Join(ws, "climb-priv"))

	// Symlink loops (direct, dangling, hidden behind .., and excessive chain).
	mustSymlink("loop-b", filepath.Join(ws, "loop-a"))
	mustSymlink("loop-a", filepath.Join(ws, "loop-b"))
	mustSymlink(rawJoin("dloop-b", "missing"), filepath.Join(ws, "dloop-a"))
	mustSymlink("dloop-a", filepath.Join(ws, "dloop-b"))
	mustSymlink(rawJoin("loop-a", "..", "okdir"), filepath.Join(ws, "loop-dotdot"))

	chainDir := filepath.Join(ws, "longchain")
	if err := os.MkdirAll(chainDir, 0o755); err != nil {
		t.Fatalf("mkdir longchain: %v", err)
	}
	const excessiveHops = 45
	for i := 0; i <= excessiveHops; i++ {
		next := fmt.Sprintf("hop-%d", i+1)
		if i == excessiveHops {
			next = "nonexistent-end"
		}
		mustSymlink(next, filepath.Join(chainDir, fmt.Sprintf("hop-%d", i)))
	}

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Errorf("close workflow manager: %v", err)
		}
	})

	blockedCases := []struct {
		name    string
		raw     string
		wantSub string
	}{
		// Dangling symlink targets containing symdir/.. into .harness/private
		{name: "dangling_priv_dotdot", raw: "dangling-priv-dotdot", wantSub: "private harness"},
		{name: "dangling_priv_missing_dotdot", raw: "dangling-priv-missing-dotdot", wantSub: "private harness"},
		{name: "abs_dangling_priv_dotdot", raw: "abs-dangling-priv-dotdot", wantSub: "private harness"},
		{name: "nested_rel_priv_dotdot", raw: filepath.Join("nested", "rel-priv-dotdot"), wantSub: "private harness"},
		{name: "ext_abs_priv_dotdot", raw: filepath.Join(outside, "ext-priv-dotdot"), wantSub: "private harness"},
		{name: "chained_priv_dotdot", raw: "chain-priv-entry", wantSub: "private harness"},
		{name: "climb_nonexistent_to_priv", raw: "climb-priv", wantSub: "private harness"},

		// Direct symdir/../okdir inputs (okdir exists as a real dir, so lexical Clean would allow it)
		{name: "direct_rel_priv_dotdot_okdir", raw: rawJoin("priv-dir", "..", "okdir"), wantSub: "private harness"},
		{name: "direct_abs_priv_dotdot_okdir", raw: rawJoin(ws, "priv-dir", "..", "okdir"), wantSub: "private harness"},
		{name: "direct_dangling_priv_dotdot_okdir", raw: rawJoin("priv-dangling-dir", "..", "okdir"), wantSub: "private harness"},

		// Dangling symlink targets containing symdir/.. into .git
		{name: "dangling_git_dotdot", raw: "dangling-git-dotdot", wantSub: "restricted"},
		{name: "dangling_git_missing_dotdot", raw: "dangling-git-missing-dotdot", wantSub: "restricted"},
		{name: "abs_dangling_git_dotdot", raw: "abs-dangling-git-dotdot", wantSub: "restricted"},
		{name: "nested_rel_git_dotdot", raw: filepath.Join("nested", "rel-git-dotdot"), wantSub: "restricted"},
		{name: "ext_abs_git_dotdot", raw: filepath.Join(outside, "ext-git-dotdot"), wantSub: "restricted"},
		{name: "chained_git_dotdot", raw: "chain-git-entry", wantSub: "restricted"},

		// Direct git-dir/../okdir inputs (okdir exists as a real dir)
		{name: "direct_rel_git_dotdot_okdir", raw: rawJoin("git-dir", "..", "okdir"), wantSub: "restricted"},
		{name: "direct_abs_git_dotdot_okdir", raw: rawJoin(ws, "git-dir", "..", "okdir"), wantSub: "restricted"},
		{name: "direct_dangling_git_dotdot_okdir", raw: rawJoin("git-dangling-dir", "..", "okdir"), wantSub: "restricted"},

		// Symlink loops and excessive hops (including hidden behind ..)
		{name: "direct_loop", raw: "loop-a", wantSub: "too many levels of symbolic links"},
		{name: "dangling_loop", raw: "dloop-a", wantSub: "too many levels of symbolic links"},
		{name: "loop_behind_dotdot_symlink", raw: "loop-dotdot", wantSub: "too many levels of symbolic links"},
		{name: "direct_loop_dotdot_okdir", raw: rawJoin("loop-a", "..", "okdir"), wantSub: "too many levels of symbolic links"},
		{name: "direct_abs_loop_dotdot_okdir", raw: rawJoin(ws, "loop-a", "..", "okdir"), wantSub: "too many levels of symbolic links"},
		{name: "excessive_hops", raw: filepath.Join("longchain", "hop-0"), wantSub: "too many levels of symbolic links"},
	}

	for _, tc := range blockedCases {
		t.Run("blocked/"+tc.name, func(t *testing.T) {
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

	validCases := []struct {
		name string
		raw  string
	}{
		{name: "workspace_okdir", raw: "okdir"},
		{name: "workspace_realdir_dotdot_okdir", raw: rawJoin("realdir", "..", "okdir-rel")},
		{name: "workspace_abs_realdir_dotdot_okdir", raw: rawJoin(ws, "realdir", "..", "okdir-abs")},
		{name: "external_okdir", raw: filepath.Join(outside, "extok")},
		{name: "external_realdir_dotdot_okdir", raw: rawJoin(outside, "extsub", "..", "extok-rel")},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			_, err := m.Call(context.Background(), "project_manage", map[string]any{
				"action":     "upsert",
				"project_id": "valid-" + tc.name,
				"name":       "Valid " + tc.name,
				"root_path":  tc.raw,
			})
			if err != nil {
				t.Fatalf("project_manage upsert(%q) unexpected error: %v", tc.raw, err)
			}
		})
	}
}
