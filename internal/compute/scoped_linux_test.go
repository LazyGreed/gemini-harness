package compute

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

	if _, err := New(Config{Root: root}); err == nil {
		t.Fatal("ordinary constructor accepted a nested checkout")
	}
	e, err := NewScoped(Config{Root: root, AllowGPU: true})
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
	status := call(t, e, "shell_exec", map[string]any{"read_only": true, "allow_gpu": true, "command": fmt.Sprintf(`
set -eu
[ "$(cat tracked)" = "tracked content" ]
[ ! -s .git ] && [ ! -e .harness ]
[ ! -e %q ]
[ ! -e ../sibling/marker ]
[ ! -e /dev/nvidia0 ]
! touch illegal 2>/dev/null
printf verified
`, filepath.Join(workspace, ".harness/private/scoped_env.json"))})
	if status["stdout"] != "verified" || status["exit_code"] != 0 {
		t.Fatal(status)
	}
	if got := git(t, root, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Fatalf("read-only Bubblewrap dirtied the linked checkout: %q", got)
	}
	writeFixture(t, filepath.Join(root, ".harness/private/scoped_env.json"), `{"local":{"TOKEN":"local secret"}}`)
	status = call(t, e, "shell_exec", map[string]any{"command": `test -z "$(ls -A .harness)" && printf changed > local-result`})
	if status["exit_code"] != 0 {
		t.Fatal(status)
	}
	if data, err := os.ReadFile(filepath.Join(root, "local-result")); err != nil || string(data) != "changed" {
		t.Fatalf("writable scoped checkout result: %q, %v", data, err)
	}
	for _, args := range []map[string]any{
		{"command": ":", "env_profile": "local"},
		{"command": ":", "credential_profile": "workspace"},
		{"command": ":", "allow_network": true},
		{"command": ":", "cwd": ".."},
	} {
		failCall(t, e, "shell_exec", args)
	}
	alias := filepath.Join(workspace, ".wt", "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{workspace, alias} {
		if other, err := NewScoped(Config{Root: invalid}); err == nil {
			other.Close()
			t.Fatalf("invalid scoped root accepted: %s", invalid)
		}
	}
	if err := os.Link(filepath.Join(workspace, ".harness/private/scoped_env.json"), filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	tool := trustedTool("git")
	if tool == "" {
		t.Skip("Git is unavailable")
	}
	cmd := exec.Command(tool, append([]string{"-c", "init.templateDir=", "-c", "core.hooksPath=/dev/null", "-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSpace(string(out))
}
