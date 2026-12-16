//go:build linux

package jobs_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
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

func bwrapBuilder(root string) jobs.Builder {
	return func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		argv := []string{"/usr/bin/bwrap", "--unshare-all", "--new-session", "--ro-bind", "/usr", "/usr",
			"--ro-bind", "/bin", "/bin", "--ro-bind", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--proc", "/proc", "--dev", "/dev",
			"--bind", root, root, "--tmpfs", filepath.Join(root, ".harness"), "--chdir", root,
			"--", "/bin/sh", "-c", args["command"].(string)}
		if args["test_scope"] == true {
			argv = append([]string{"/usr/bin/systemd-run", "--user", "--scope", "--quiet", "-p", "TasksMax=128", "--"}, argv...)
		}
		return exec.CommandContext(ctx, argv[0], argv[1:]...), nil
	}
}

func TestBubblewrapJobLifecycleWithComputeEngine(t *testing.T) {
	requireBwrap(t)
	root := t.TempDir()
	eng, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	builder := func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		return eng.Command(ctx, compute.Request{
			Command:    args["command"].(string),
			CWD:        args["cwd"].(string),
			Detached:   args["detached"] == true,
			TimeoutSec: args["timeout_sec"].(int),
		})
	}
	m := manager(t, eng.Root(), builder, jobs.Options{
		ReleaseCommandFiles: compute.ReleaseCommandFiles,
	})
	m.SetHostMode(func() bool { return false })

	// 1. Successful sandboxed job completes via --json-status-fd (no .exit file created).
	okID := enqueue(t, m, "echo sandbox-ok")
	done := waitFor(t, m, okID, jobs.StatusCompleted)
	if exitCode(t, done) != 0 || done["tail"] != "sandbox-ok" {
		t.Fatalf("unexpected completed sandbox job: %+v", done)
	}
	statusPath := filepath.Join(eng.Root(), jobs.StoreRelPath, okID+".status")
	if _, err := os.Stat(statusPath); err != nil {
		t.Fatalf("expected .status file for sandbox job: %v", err)
	}
	exitPath := filepath.Join(eng.Root(), jobs.StoreRelPath, okID+".exit")
	if _, err := os.Stat(exitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox job should not create host .exit receipt file: %v", err)
	}

	// 2. Non-zero exit code is captured from --json-status-fd.
	failID := enqueue(t, m, "echo fail-msg; exit 7")
	failed := waitFor(t, m, failID, jobs.StatusFailed)
	if exitCode(t, failed) != 7 || failed["tail"] != "fail-msg" {
		t.Fatalf("unexpected failed sandbox job: %+v", failed)
	}

	// 3. Kill terminates sandboxed process tree cleanly.
	killID := enqueue(t, m, `sleep 30 & printf '%s\n' "$!"; wait`)
	poll := call(t, m, "job_inspect", map[string]any{"job_id": killID, "cursor": 0, "wait_sec": 3})
	if _, err := strconv.Atoi(strings.TrimSpace(poll["tail"].(string))); err != nil {
		t.Fatalf("sandbox child never produced its PID: %+v", poll)
	}
	killed := call(t, m, "job_control", map[string]any{"job_id": killID, "action": "kill", "wait_sec": 4})
	if killed["status"] != string(jobs.StatusKilled) || exitCode(t, killed) != 137 {
		t.Fatalf("sandbox process tree did not terminate cleanly: %+v", killed)
	}
}

func TestBubblewrapJobSystemdScopeAndReleaseCommandFiles(t *testing.T) {
	requireBwrap(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	builder := func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		args["test_scope"] = true
		return bwrapBuilder(root)(ctx, args)
	}
	probe, _ := builder(context.Background(), map[string]any{"command": "exit 0"})
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("systemd user scope unavailable: %v %s", err, out)
	}

	shared, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	owned, err := os.CreateTemp(root, "scope-builder-file-")
	if err != nil {
		t.Fatal(err)
	}
	defer owned.Close()

	scoped := manager(t, root, func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		cmd, err := builder(ctx, args)
		cmd.ExtraFiles = []*os.File{shared, owned}
		return cmd, err
	}, jobs.Options{ReleaseCommandFiles: func(cmd *exec.Cmd) {
		if files := cmd.ExtraFiles; len(files) != 2 || files[0] != shared || files[1] != owned {
			t.Errorf("callback received the jobs status descriptor: %+v", files)
		}
		if err := owned.Close(); err != nil {
			t.Error(err)
		}
	}})
	id := enqueue(t, scoped, "echo scoped; exit 3")
	failedJob := waitFor(t, scoped, id, jobs.StatusFailed)
	if exitCode(t, failedJob) != 3 || failedJob["tail"] != "scoped" {
		t.Fatalf("scope lost the status receipt: %+v", failedJob)
	}
	if _, err := owned.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("builder file was left open: %v", err)
	}
	if _, err := shared.Stat(); err != nil {
		t.Fatalf("closing one job released the shared descriptor: %v", err)
	}
}

func TestBubblewrapRejectsInvalidDetachedFlags(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := manager(t, root, func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		return exec.CommandContext(ctx, "/usr/bin/bwrap", "--die-with-parent", "--", "/bin/true"), nil
	}, jobs.Options{})
	id := enqueue(t, m, "true")
	failed := waitFor(t, m, id, jobs.StatusFailed)
	if !strings.Contains(failed["error"].(string), "--die-with-parent") {
		t.Fatalf("expected --die-with-parent rejection, got: %+v", failed)
	}
}
