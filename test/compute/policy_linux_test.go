package compute_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

func TestMetadataIsolation(t *testing.T) {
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
	r := call(t, e, "shell_exec", map[string]any{"command": `
set -eu
[ ! -e .git/config ]
[ ! -e metadata-alias ]
[ ! -e embedded/repo/.git/config ]
[ ! -s linked/worktree/.git ]
[ ! -e nested/.harness/state/db ]
! mv embedded shifted 2>/dev/null
! mv embedded/repo shifted 2>/dev/null
! mv linked shifted 2>/dev/null
! mv nested shifted 2>/dev/null
printf sandbox > embedded/repo/user.txt
`})
	if r["exit_code"] != 0 {
		t.Fatal(r)
	}
	for path, want := range fixtures {
		if data, err := os.ReadFile(filepath.Join(e.Root(), path)); err != nil || string(data) != want {
			t.Fatalf("host metadata %s = %q, %v", path, data, err)
		}
	}
}

func TestNestedSpecialMetadataDoesNotBlockLaunch(t *testing.T) {
	e := engine(t, nil)
	writeFixture(t, filepath.Join(e.Root(), ".harness/private/value"), "private")
	r := call(t, e, "shell_exec", map[string]any{"command": `
set -eu
mkdir fake pipe
ln -s ../.harness/private fake/.git
mkfifo pipe/.git
ln -s ../.harness/private pipe/.harness
`})
	if r["exit_code"] != 0 {
		t.Fatal(r)
	}
	r = call(t, e, "shell_exec", map[string]any{"command": `
set -eu
test -L fake/.git && test -p pipe/.git
test ! -e fake/.git/value && test ! -e pipe/.harness/value
printf ok
`})
	if r["exit_code"] != 0 || r["stdout"] != "ok" {
		t.Fatal(r)
	}
	failCall(t, e, "file_read", map[string]any{"path": "fake/.git/value"})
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
			result := call(t, e, "shell_exec", map[string]any{"command": `
set -eu
[ -d .git ]
[ -z "$(ls -A .git)" ]
if touch .git/marker 2>/dev/null || mv .git git-moved 2>/dev/null; then exit 1; fi
printf writable > ordinary.txt
`})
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
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
	if err := syscall.Mkfifo(gitDir, 0600); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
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

func TestReleaseCommandFilesKeepsCallerAndEngineFiles(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { initNestedGit(t, cfg.Root, "nested") })
	cmd, err := e.Command(context.Background(), compute.Request{Command: "test ! -e nested/.git/config"})
	if err != nil {
		t.Fatal(err)
	}
	owned := cmd.ExtraFiles[1:]
	if len(owned) != 2 {
		t.Fatalf("expected a socket filter and a pinned metadata parent, got %d", len(owned))
	}
	caller, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cmd.ExtraFiles = append(cmd.ExtraFiles, caller)
	err = cmd.Start()
	compute.ReleaseCommandFiles(cmd)
	compute.ReleaseCommandFiles(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	for _, file := range owned {
		if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("compute descriptor remained open: %v", err)
		}
	}
	if _, err := caller.Stat(); err != nil {
		t.Fatalf("caller descriptor was closed: %v", err)
	}
	if _, err := e.Call(context.Background(), "file_tree", nil); err != nil {
		t.Fatalf("engine root descriptor was closed: %v", err)
	}
}

func TestSocketPolicy(t *testing.T) {
	const probe = `
import errno
import os
import socket
import stat

assert stat.S_ISSOCK(os.stat('host.sock').st_mode)
for sock_type in (socket.SOCK_STREAM, socket.SOCK_DGRAM):
    try:
        socket.socket(socket.AF_UNIX, sock_type)
    except OSError as err:
        assert err.errno == errno.EPERM
    else:
        raise AssertionError('AF_UNIX socket was allowed')
for sock_type in (socket.SOCK_DGRAM, socket.SOCK_SEQPACKET):
    try:
        socket.socketpair(socket.AF_UNIX, sock_type)
    except OSError as err:
        assert err.errno == errno.EPERM
    else:
        raise AssertionError(f'AF_UNIX {sock_type.name} socketpair was allowed')
a, b = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
a.close()
b.close()
if allow_network:
    for family in (socket.AF_NETLINK, socket.AF_PACKET):
        try:
            socket.socket(family, socket.SOCK_RAW)
        except OSError as err:
            assert err.errno == errno.EPERM
        else:
            raise AssertionError(f'{family.name} socket was allowed')
    for family in (socket.AF_INET, socket.AF_INET6):
        for sock_type in (socket.SOCK_STREAM, socket.SOCK_DGRAM):
            try:
                socket.socket(family, sock_type).close()
            except OSError as err:
                assert family == socket.AF_INET6 and err.errno == errno.EAFNOSUPPORT
`
	for _, allowNetwork := range []bool{false, true} {
		e := engine(t, func(cfg *compute.Config) { cfg.AllowNetwork = allowNetwork })
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(e.Root(), "host.sock"), Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		want := "False"
		if allowNetwork {
			want = "True"
		}
		r := call(t, e, "code_run", map[string]any{
			"language": "python", "code": "allow_network = " + want + "\n" + probe,
		})
		if r["exit_code"] != 0 || r["allow_network"] != allowNetwork {
			t.Fatalf("allow_network=%t: %v", allowNetwork, r)
		}
	}
}

func TestMetadataAliases(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		metadata := filepath.Join(cfg.Root, "linked/.git")
		writeFixture(t, metadata, "gitdir: ../.git/worktrees/linked\n")
		writeFixture(t, filepath.Join(cfg.Root, ".git/worktrees/linked/gitdir"), metadata+"\n")
	})
	metadata := filepath.Join(e.Root(), "linked/.git")
	if err := os.Link(metadata, filepath.Join(e.Root(), "linked-alias")); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
	failCall(t, e, "file_read", map[string]any{"path": "linked-alias"})
}

func TestShellConcurrency(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		initNestedGit(t, cfg.Root, "one")
		writeFixture(t, filepath.Join(cfg.Root, "two/.harness/state/db"), "protected")
	})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			command := fmt.Sprintf("test ! -e one/.git/config && test ! -e two/.harness/state/db && printf %%s > output-%d", i)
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

func TestAggregateLimitsRequireScope(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.RequireAggregateLimits = true })
	e.DisableSystemdScope()
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
	failCall(t, e, "code_run", map[string]any{"code": ":"})
	if cmd, err := e.Command(context.Background(), compute.Request{Command: ":", Detached: true}); err == nil {
		t.Fatalf("detached command accepted memory-only fallback: %v", cmd.Args)
	}
}

func TestDetachedCommand(t *testing.T) {
	e := engine(t, nil)
	foreground, err := e.Command(context.Background(), compute.Request{Command: ":"})
	if err != nil {
		t.Fatal(err)
	}
	compute.ReleaseCommandFiles(foreground)
	if !slices.Contains(foreground.Args, "--die-with-parent") {
		t.Fatal("foreground command lacks parent-death signal")
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":", "detached": true})
	failCall(t, e, "code_run", map[string]any{"code": ":", "detached": true})
	writeFixture(t, filepath.Join(e.Root(), ".harness/private/secret"), "hidden")
	launcher := exec.Command(os.Args[0], "-test.run=^TestDetachedLauncher$")
	launcher.Env = append(os.Environ(), "COMPUTE_TEST_DETACHED_ROOT="+e.Root(), "GORACE=atexit_sleep_ms=0")
	// Keep sandbox stderr out of the pipe waiting for the launcher to exit.
	launcher.ExtraFiles = []*os.File{sandboxTestStderr(t)}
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
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := e.Command(context.Background(), compute.Request{
		Command:    `touch launched; until test -e launcher-exited; do sleep .05; done; test ! -e .harness/private/secret && touch survived-launcher`,
		TimeoutSec: 4, Detached: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Stat(e.Root())
	if err != nil {
		t.Fatal(err)
	}
	extraInfo, extraErr := cmd.ExtraFiles[0].Stat()
	if slices.Contains(cmd.Args, "--die-with-parent") || !slices.Contains(cmd.Args, "--unshare-all") || len(cmd.ExtraFiles) < 2 || extraErr != nil || !os.SameFile(rootInfo, extraInfo) {
		t.Fatalf("detached command violates the sandbox contract: %v", cmd.Args)
	}
	t.Logf("sandbox command: %q", cmd.Args)
	cmd.Stderr = os.NewFile(3, "sandbox-stderr")
	err = cmd.Start()
	compute.ReleaseCommandFiles(cmd)
	if err != nil {
		t.Fatal(err)
	}
	waitForFile(t, filepath.Join(root, "launched"))
	os.Exit(0)
}

func TestSetPolicyTogglesSeccompNetworkFilter(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		cfg.AllowNetwork = false
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	checkConnect := fmt.Sprintf(`python3 -c '
import socket, sys
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.settimeout(1)
try:
    s.connect(("127.0.0.1", %d))
    print("connected")
except OSError as exc:
    print("blocked:" + str(exc.errno))
    sys.exit(1)
'`, port)

	// Initially offline: connection must fail.
	r := call(t, e, "shell_exec", map[string]any{"command": checkConnect})
	if r["exit_code"] == 0 {
		t.Fatalf("expected offline sandbox to block TCP connect, got %v", r)
	}

	// Toggle allowNetwork=true live via SetPolicy: seccomp filter must allow AF_INET.
	if err := e.SetPolicy("sandbox", true, false, false); err != nil {
		t.Fatal(err)
	}
	r = call(t, e, "shell_exec", map[string]any{"command": checkConnect})
	if r["exit_code"] != 0 {
		t.Fatalf("expected online sandbox after SetPolicy(allowNetwork=true) to connect, got %v", r)
	}

	// Toggle allowNetwork=false again: must block again.
	if err := e.SetPolicy("sandbox", false, false, false); err != nil {
		t.Fatal(err)
	}
	r = call(t, e, "shell_exec", map[string]any{"command": checkConnect})
	if r["exit_code"] == 0 {
		t.Fatalf("expected offline sandbox after SetPolicy(allowNetwork=false) to block again, got %v", r)
	}
}
