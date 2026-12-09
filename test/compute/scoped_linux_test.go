package compute_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestScopedCheckout(t *testing.T) {
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, workspace, "init", "-q")
	writeFixture(t, filepath.Join(workspace, "tracked"), "tracked content\n")
	git(t, workspace, "add", "tracked")
	git(t, workspace, "-c", "user.name=Compute Test", "-c", "user.email=compute@example.invalid", "commit", "-qm", "fixture")
	root := filepath.Join(workspace, ".wt", "task", "stream")
	git(t, workspace, "worktree", "add", "--detach", "-q", root)
	writeFixture(t, filepath.Join(workspace, ".harness/private/scoped_env.json"), `{"workspace":{"TOKEN":"parent secret"}}`)
	writeFixture(t, filepath.Join(workspace, ".wt/task/sibling/marker"), "sibling")

	if _, err := compute.New(compute.Config{Root: root}); err == nil {
		t.Fatal("ordinary constructor accepted a nested checkout")
	}
	e, err := compute.NewScoped(compute.Config{Root: root, AllowGPU: true, AllowNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if got := git(t, root, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Fatalf("scoped construction dirtied the linked checkout: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(root, ".harness")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a local control-plane directory was created: %v", err)
	}
	status := call(t, e, "shell_exec", map[string]any{"command": `
set -eu
[ "$(cat tracked)" = "tracked content" ]
printf verified
`})
	if status["stdout"] != "verified" || status["exit_code"] != 0 {
		t.Fatal(status)
	}
	if got := git(t, root, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Fatalf("read-only command dirtied the linked checkout: %q", got)
	}
	status = call(t, e, "shell_exec", map[string]any{"command": `printf changed > local-result`})
	if status["exit_code"] != 0 {
		t.Fatal(status)
	}
	if data, err := os.ReadFile(filepath.Join(root, "local-result")); err != nil || string(data) != "changed" {
		t.Fatalf("writable scoped checkout result: %q, %v", data, err)
	}
	if err := e.SetPolicy("host", true, true, true); err == nil {
		t.Fatal("scoped engine accepted live policy change")
	}
	failCall(t, e, "file_read", map[string]any{"path": "tracked"})
	failCall(t, e, "apply_patch", map[string]any{"patch": "--- a/tracked\n+++ b/tracked\n@@ -1 +1 @@\n-tracked content\n+x\n"})
	for _, args := range []map[string]any{
		{"command": ":", "env_profile": "local"},
		{"command": ":", "credential_profile": "workspace"},
		{"command": ":", "cwd": ".."},
		{"command": ":", "cwd": workspace},
	} {
		failCall(t, e, "shell_exec", args)
	}
	alias := filepath.Join(workspace, ".wt", "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{workspace, alias} {
		if other, err := compute.NewScoped(compute.Config{Root: invalid}); err == nil {
			other.Close()
			t.Fatalf("invalid scoped root accepted: %s", invalid)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return testutil.Git(t, dir, append([]string{"-c", "init.templateDir=", "-c", "core.hooksPath=/dev/null"}, args...)...)
}
