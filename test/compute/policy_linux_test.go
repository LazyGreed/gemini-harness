package compute_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func initNestedGit(t *testing.T, root, path string) {
	t.Helper()
	nested := filepath.Join(root, path)
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, nested, "init", "-q")
}

func TestMetadataFileProtection(t *testing.T) {
	fixtures := map[string]string{
		".git/config":               "primary configuration",
		"embedded/repo/.git/config": "embedded configuration",
		"linked/worktree/.git":      "gitdir: ../../.git/worktrees/linked\n",
		"nested/.harness/state/db":  "state data",
	}
	e := engine(t, func(cfg *compute.Config) {
		git(t, cfg.Root, "init", "-q")
		initNestedGit(t, cfg.Root, "embedded/repo")
		fixtures[".git/worktrees/linked/gitdir"] = filepath.Join(cfg.Root, "linked/worktree/.git") + "\n"
		for path, value := range fixtures {
			writeFixture(t, filepath.Join(cfg.Root, path), value)
		}
	})
	for path := range fixtures {
		failCall(t, e, "file_read", map[string]any{"path": path})
	}
	if err := os.Symlink("embedded/repo/.git/config", filepath.Join(e.Root(), "metadata-alias")); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "file_read", map[string]any{"path": "metadata-alias"})
	if err := os.Link(filepath.Join(e.Root(), "linked/worktree/.git"), filepath.Join(e.Root(), "linked-alias")); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "file_read", map[string]any{"path": "linked-alias"})
}

func TestPlainWorkspaceReservesRootGit(t *testing.T) {
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	for _, phase := range []string{"fresh", "restart", "after_git_init"} {
		t.Run(phase, func(t *testing.T) {
			initialized := phase == "after_git_init"
			if initialized {
				git(t, root, "init", "-q")
			}
			e, err := compute.New(compute.Config{Root: root})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			info, err := os.Lstat(gitDir)
			if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
				t.Fatalf("expected a mode-0700 .git directory, got %v, %v", info, err)
			}
			if initialized {
				if got := git(t, root, "check-ignore", "--", ".wt/task/future"); got != ".wt/task/future" {
					t.Fatalf("ordinary Git exclusion failed: %q", got)
				}
			} else if entries, err := os.ReadDir(gitDir); err != nil || len(entries) != 0 {
				t.Fatalf("expected an empty placeholder, got %v, %v", entries, err)
			}
			result := call(t, e, "shell_exec", map[string]any{"command": `printf writable > ordinary.txt`})
			if result["exit_code"] != 0 {
				t.Fatal(result)
			}
			if data, err := os.ReadFile(filepath.Join(root, "ordinary.txt")); err != nil || string(data) != "writable" {
				t.Fatalf("ordinary workspace write: %q, %v", data, err)
			}
		})
	}
}

func TestRootMetadataRequiresSafeType(t *testing.T) {
	e := engine(t, nil)
	gitDir := filepath.Join(e.Root(), ".git")
	if err := os.Remove(gitDir); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(gitDir, 0600); err != nil {
		t.Fatal(err)
	}
	if other, err := compute.New(compute.Config{Root: e.Root()}); err == nil {
		other.Close()
		t.Fatal("accepted a FIFO as root .git at startup")
	}
	if err := os.Remove(gitDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(gitDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(e.Root(), ".harness"), filepath.Join(e.Root(), "original-harness")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(e.Root(), ".harness")); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
}

func TestShellConcurrency(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		initNestedGit(t, cfg.Root, "one")
		writeFixture(t, filepath.Join(cfg.Root, "two/.harness/state/db"), "protected")
	})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			command := fmt.Sprintf("printf %d > output-%d", i, i)
			result, err := e.Call(context.Background(), "shell_exec", map[string]any{"command": command})
			if err != nil || result.(map[string]any)["exit_code"] != 0 {
				t.Errorf("call %d: %v, %v", i, result, err)
			}
		})
	}
	wg.Wait()
}

func TestExpectedSHAConcurrency(t *testing.T) {
	e := engine(t, nil)
	first := call(t, e, "file_write", map[string]any{"path": "data", "content": "original"})
	results := make(chan error, 2)
	for _, replacement := range []string{"first", "second"} {
		go func() {
			_, err := e.Call(context.Background(), "file_write", map[string]any{
				"path": "data", "content": replacement, "expected_sha256": first["sha256"],
			})
			results <- err
		}()
	}
	if a, b := <-results, <-results; (a == nil) == (b == nil) {
		t.Fatalf("expected one write to succeed and one to conflict: %v, %v", a, b)
	}
}

func TestDetachedCommand(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	foreground, err := e.Command(context.Background(), compute.Request{Command: ":"})
	if err != nil {
		t.Fatal(err)
	}
	if foreground.SysProcAttr == nil || foreground.SysProcAttr.Pdeathsig != syscall.SIGKILL || !foreground.SysProcAttr.Setpgid {
		t.Fatalf("foreground command lacks process-group and parent-death isolation: %+v", foreground.SysProcAttr)
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":", "detached": true})
	failCall(t, e, "code_run", map[string]any{"code": ":", "detached": true})
	launcher := exec.Command(os.Args[0], "-test.run=^TestDetachedLauncher$")
	launcher.Env = append(os.Environ(), "COMPUTE_TEST_DETACHED_ROOT="+e.Root(), "GORACE=atexit_sleep_ms=0")
	if data, err := launcher.CombinedOutput(); err != nil {
		t.Fatalf("launcher: %s (%v)", data, err)
	}
	writeFixture(t, filepath.Join(e.Root(), "launcher-exited"), "")
	waitForFile(t, filepath.Join(e.Root(), "survived-launcher"))
}

func TestDetachedLauncher(t *testing.T) {
	root := os.Getenv("COMPUTE_TEST_DETACHED_ROOT")
	if root == "" {
		return
	}
	e, err := compute.New(compute.Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := e.Command(context.Background(), compute.Request{
		Command:    `touch launched; until test -e launcher-exited; do sleep .05; done; touch survived-launcher`,
		TimeoutSec: 4, Detached: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pdeathsig != 0 {
		t.Fatalf("detached command violates native detached contract: %+v", cmd.SysProcAttr)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, filepath.Join(root, "launched"))
	os.Exit(0)
}
