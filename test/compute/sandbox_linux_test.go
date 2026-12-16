//go:build linux

package compute_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func requireBwrap(t *testing.T) {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("bwrap not installed: %v", err)
	}
	cmd := exec.Command(bwrap,
		"--unshare-all", "--unshare-user", "--disable-userns", "--cap-drop", "ALL",
		"--new-session", "--clearenv",
		"--ro-bind", "/usr", "/usr", "--ro-bind", "/bin", "/bin", "--ro-bind", "/lib", "/lib",
		"--ro-bind-try", "/lib64", "/lib64",
		"--proc", "/proc", "--dev", "/dev",
		"--", "/bin/true",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("bwrap unprivileged namespaces unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
}

func TestDefaultSandboxExecutionModeAndRestartOnlyPolicy(t *testing.T) {
	e := engine(t, nil)
	mode, allowNet, allowGPU, allowGit := e.Policy()
	if mode != "sandbox" || allowNet || allowGPU || allowGit {
		t.Fatalf("expected default Policy()=(sandbox,false,false,false), got (%q,%v,%v,%v)", mode, allowNet, allowGPU, allowGit)
	}

	// Changing execution_mode live must be rejected (requires restart).
	if err := e.SetPolicy("host", false, false, false); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("expected restart error when toggling sandbox->host, got: %v", err)
	}
	if err := e.SetPolicy("invalid", false, false, false); err == nil {
		t.Fatal("expected error for invalid execution_mode")
	}

	// Same mode or empty mode updates live flags cleanly.
	if err := e.SetPolicy("", true, false, true); err != nil {
		t.Fatalf("SetPolicy with empty mode failed: %v", err)
	}
	mode, allowNet, allowGPU, allowGit = e.Policy()
	if mode != "sandbox" || !allowNet || allowGPU || !allowGit {
		t.Fatalf("unexpected Policy() after live update: (%q,%v,%v,%v)", mode, allowNet, allowGPU, allowGit)
	}
	if err := e.SetPolicy("sandbox", false, true, false); err != nil {
		t.Fatalf("SetPolicy with same mode failed: %v", err)
	}
	mode, allowNet, allowGPU, allowGit = e.Policy()
	if mode != "sandbox" || allowNet || !allowGPU || allowGit {
		t.Fatalf("unexpected Policy() after second live update: (%q,%v,%v,%v)", mode, allowNet, allowGPU, allowGit)
	}

	// Host engine also rejects live toggle back to sandbox.
	hostEng := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	if err := hostEng.SetPolicy("sandbox", false, false, false); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("expected restart error when toggling host->sandbox, got: %v", err)
	}
}

func TestSandboxWorkspaceConfinementForFilesAndPatch(t *testing.T) {
	e := engine(t, nil)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	writeFixture(t, outsideFile, "outside content\n")

	// Create a symlink inside the workspace pointing outside.
	escapeLink := filepath.Join(e.Root(), "escape.txt")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{outsideFile, "../outside.txt", "~/outside.txt", "escape.txt"} {
		failCall(t, e, "file_read", map[string]any{"path": target})
		failCall(t, e, "file_write", map[string]any{"path": target, "content": "nope\n"})
		failCall(t, e, "file_edit", map[string]any{"path": target, "old_text": "outside", "new_text": "inside"})
		failCall(t, e, "file_search", map[string]any{"path": target, "pattern": "outside"})
		failCall(t, e, "file_tree", map[string]any{"path": target})
		patch := "--- a/" + target + "\n+++ b/" + target + "\n@@ -1 +1 @@\n-outside content\n+modified\n"
		failCall(t, e, "apply_patch", map[string]any{"patch": patch})
	}
	failCall(t, e, "shell_exec", map[string]any{"command": "pwd", "cwd": outsideDir})
	failCall(t, e, "shell_exec", map[string]any{"command": "pwd", "cwd": ".."})
}

func TestBubblewrapIsolationAndReadOnly(t *testing.T) {
	requireBwrap(t)
	t.Setenv("HOST_SECRET_TOKEN", "must-not-leak")
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	writeFixture(t, outsideFile, "host-secret\n")

	e := engine(t, func(cfg *compute.Config) {
		git(t, cfg.Root, "init", "-q")
		writeFixture(t, filepath.Join(cfg.Root, ".harness", "private", "secret.txt"), "control-plane-secret\n")
		writeFixture(t, filepath.Join(cfg.Root, "hello.txt"), "hello\n")
	})

	// 1. Clean env, workspace accessible, host outside file invisible, .harness and .git masked.
	res := call(t, e, "shell_exec", map[string]any{
		"command": `
set -eu
[ -z "${HOST_SECRET_TOKEN:-}" ]
[ "$HOME" = "/tmp/compute-home" ]
[ "$(cat hello.txt)" = "hello" ]
! test -e "` + outsideFile + `"
! test -e .harness/private/secret.txt
! test -e .git/HEAD
printf ok > writable.txt
printf isolated
`,
	})
	if res["exit_code"] != 0 || res["stdout"] != "isolated" || res["read_only"] != false || res["allow_network"] != false || res["allow_gpu"] != false {
		t.Fatalf("unexpected sandbox isolation result: %+v", res)
	}
	if data, err := os.ReadFile(filepath.Join(e.Root(), "writable.txt")); err != nil || string(data) != "ok" {
		t.Fatalf("expected writable workspace file, got %q, %v", data, err)
	}

	// 2. read_only=true prevents writes to workspace.
	ro := call(t, e, "shell_exec", map[string]any{
		"command":   `printf nope > blocked.txt`,
		"read_only": true,
	})
	if ro["exit_code"] == 0 || ro["read_only"] != true {
		t.Fatalf("expected read_only write to fail, got: %+v", ro)
	}
	if _, err := os.Stat(filepath.Join(e.Root(), "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read_only sandbox created file on host: %v", err)
	}

	// 3. Live SetPolicy(allowGit=true) exposes .git while keeping .harness masked.
	if err := e.SetPolicy("", false, false, true); err != nil {
		t.Fatal(err)
	}
	gitRes := call(t, e, "shell_exec", map[string]any{
		"command": `set -eu; test -f .git/HEAD; ! test -e .harness/private/secret.txt; printf git-ok`,
	})
	if gitRes["exit_code"] != 0 || gitRes["stdout"] != "git-ok" {
		t.Fatalf("expected .git visible when allowGit=true, got: %+v", gitRes)
	}
}

func TestSandboxSeccompAndNetworkPolicy(t *testing.T) {
	requireBwrap(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for socket policy test")
	}

	e := engine(t, nil)

	// Offline mode: AF_UNIX denied (EPERM), SOCK_STREAM socketpair allowed.
	offline := call(t, e, "code_run", map[string]any{
		"language": "python3",
		"code": `
import errno, socket, sys
try:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.close()
    sys.exit("AF_UNIX unexpectedly allowed")
except OSError as exc:
    assert exc.errno == errno.EPERM, f"expected EPERM, got {exc}"

a, b = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
a.send(b"ping")
assert b.recv(4) == b"ping"
a.close()
b.close()
print("offline-ok")
`,
	})
	if offline["exit_code"] != 0 || strings.TrimSpace(offline["stdout"].(string)) != "offline-ok" || offline["allow_network"] != false {
		t.Fatalf("unexpected offline seccomp result: %+v", offline)
	}

	// Toggle allowNetwork=true live: AF_INET allowed, AF_UNIX still denied.
	if err := e.SetPolicy("", true, false, false); err != nil {
		t.Fatal(err)
	}
	online := call(t, e, "code_run", map[string]any{
		"language": "python3",
		"code": `
import errno, socket, sys
try:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.close()
    sys.exit("AF_UNIX unexpectedly allowed online")
except OSError as exc:
    assert exc.errno == errno.EPERM, f"expected EPERM, got {exc}"

inet = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
inet.close()
print("online-ok")
`,
	})
	if online["exit_code"] != 0 || strings.TrimSpace(online["stdout"].(string)) != "online-ok" || online["allow_network"] != true {
		t.Fatalf("unexpected online seccomp result: %+v", online)
	}
}

func TestSandboxResourceLimitsTmpHostAndReleaseCommandFiles(t *testing.T) {
	requireBwrap(t)
	tmpHost := filepath.Join(t.TempDir(), "sandbox-tmp")
	e := engine(t, func(cfg *compute.Config) {
		cfg.TmpSize = "256M"
		cfg.TmpHostPath = tmpHost
	})
	if e.TmpSizeBytes() != 256<<20 || !e.HasTmpHost() {
		t.Fatalf("unexpected tmp config: size=%d hasTmpHost=%v", e.TmpSizeBytes(), e.HasTmpHost())
	}

	// Host-backed /tmp persists files written inside sandbox /tmp.
	res := call(t, e, "shell_exec", map[string]any{
		"command": `printf hello-tmp > /tmp/host-backed.txt`,
	})
	if res["exit_code"] != 0 {
		t.Fatalf("sandbox write to host-backed /tmp failed: %+v", res)
	}
	if data, err := os.ReadFile(filepath.Join(tmpHost, "host-backed.txt")); err != nil || string(data) != "hello-tmp" {
		t.Fatalf("expected host-backed /tmp file, got %q, %v", data, err)
	}

	// Spill file and merge_stderr work in sandbox mode.
	spillRes := call(t, e, "shell_exec", map[string]any{
		"command":          `printf 'ERR_LINE\n' >&2; head -c 3000 /dev/zero | tr '\0' 'A'`,
		"max_output_chars": 200,
		"merge_stderr":     true,
	})
	if spillRes["exit_code"] != 0 || spillRes["stderr"] != "" || spillRes["spill_path"] == nil {
		t.Fatalf("expected merge_stderr + spill_path in sandbox mode, got: %+v", spillRes)
	}
	if path, ok := spillRes["spill_path"].(string); ok && path != "" {
		t.Cleanup(func() { _ = os.Remove(path) })
	}

	// DisableSystemdScope falls back to prlimit; RequireAggregateLimits rejects execution.
	e.DisableSystemdScope()
	if e.UsesSystemdScope() {
		t.Fatal("expected UsesSystemdScope()=false after DisableSystemdScope()")
	}
	prlimitRes := call(t, e, "shell_exec", map[string]any{"command": "printf prlimit-ok"})
	if prlimitRes["exit_code"] != 0 || prlimitRes["stdout"] != "prlimit-ok" || prlimitRes["used_systemd_scope"] != false {
		t.Fatalf("unexpected prlimit fallback result: %+v", prlimitRes)
	}

	// ReleaseCommandFiles closes compute-owned ExtraFiles while keeping caller files and engine root open.
	cmd, err := e.Command(context.Background(), compute.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.ExtraFiles) < 2 {
		t.Fatalf("expected root + seccomp ExtraFiles, got %d", len(cmd.ExtraFiles))
	}
	rootFile := cmd.ExtraFiles[0]
	seccompFile := cmd.ExtraFiles[1]
	callerFile, err := os.CreateTemp(t.TempDir(), "caller-*")
	if err != nil {
		t.Fatal(err)
	}
	defer callerFile.Close()
	cmd.ExtraFiles = append(cmd.ExtraFiles, callerFile)
	compute.ReleaseCommandFiles(cmd)
	if _, err := seccompFile.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected compute seccomp FD to be closed, got: %v", err)
	}
	if _, err := rootFile.Stat(); err != nil {
		t.Fatalf("engine root FD must remain open: %v", err)
	}
	if _, err := callerFile.Stat(); err != nil {
		t.Fatalf("caller FD must remain open: %v", err)
	}

	// Missing bwrap produces actionable error.
	e.SetBwrapPath("")
	if _, err := e.Command(context.Background(), compute.Request{Command: "true"}); err == nil || !strings.Contains(err.Error(), "bwrap") {
		t.Fatalf("expected missing bwrap error, got: %v", err)
	}

	// RequireAggregateLimits rejects when systemd scope is disabled.
	agg := engine(t, func(cfg *compute.Config) { cfg.RequireAggregateLimits = true })
	agg.DisableSystemdScope()
	if _, err := agg.Command(context.Background(), compute.Request{Command: "true"}); err == nil || !strings.Contains(err.Error(), "systemd") {
		t.Fatalf("expected aggregate limits error, got: %v", err)
	}
}
