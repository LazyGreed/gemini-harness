//go:build linux

package compute_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func assertNoOrphan(t *testing.T, name string) {
	t.Helper()
	testutil.AssertNever(t, 500*time.Millisecond, "descendant survived cancellation", func() bool {
		_, err := os.Stat(name)
		return !errors.Is(err, os.ErrNotExist)
	})
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid pid %q in %s: %v", string(raw), path, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
	return pid
}

func assertProcessGone(t *testing.T, pid int, desc string) {
	t.Helper()
	testutil.WaitUntil(t, 2*time.Second, desc, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

func processExitedOrZombie(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	text := string(raw)
	idx := strings.LastIndexByte(text, ')')
	if idx < 0 || idx+1 >= len(text) {
		return false
	}
	fields := strings.Fields(text[idx+1:])
	return len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X")
}

func TestCommandContextCancelKillsProcessGroup(t *testing.T) {
	e := engine(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd, err := e.Command(ctx, compute.Request{Command: "touch ready; (sleep 0.35; touch orphaned) & wait"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	})
	testutil.WaitForFile(t, filepath.Join(e.Root(), "ready"), 3*time.Second)
	cancel()
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("expected canceled command exit, got %v", err)
	}
	waited = true
	assertNoOrphan(t, filepath.Join(e.Root(), "orphaned"))
}

func TestShellExecTimeoutKillsGrandchildProcess(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	pidFile := filepath.Join(e.Root(), "timeout_grandchild.pid")
	tmpFile := pidFile + ".tmp"
	script := fmt.Sprintf("sh -c 'sleep 60 & echo $! > \"$1\" && mv \"$1\" \"$2\"; wait' _ %q %q", tmpFile, pidFile)

	res := call(t, e, "shell_exec", map[string]any{
		"command":     script,
		"timeout_sec": 1,
	})
	if res["timed_out"] != true || res["exit_code"] != 124 {
		t.Fatalf("expected timeout_sec=1 result with exit_code=124, got: %+v", res)
	}
	childPID := readPIDFile(t, pidFile)
	assertProcessGone(t, childPID, fmt.Sprintf("timeout grandchild %d exit", childPID))
}

func TestShellExecContextCancelKillsTrappedLeaderAndGrandchild(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	leaderFile := filepath.Join(e.Root(), "trapped_leader.pid")
	childFile := filepath.Join(e.Root(), "trapped_child.pid")
	script := fmt.Sprintf(
		"trap '' TERM; echo $$ > %q; sh -c 'sleep 60 & echo $! > \"$1\" && mv \"$1\" \"$2\"; wait' _ %q %q",
		leaderFile, childFile+".tmp", childFile,
	)

	type callOutcome struct {
		res map[string]any
		err error
	}
	done := make(chan callOutcome, 1)
	go func() {
		raw, err := e.Call(ctx, "shell_exec", map[string]any{
			"command":     script,
			"timeout_sec": 30,
		})
		if err != nil {
			done <- callOutcome{err: err}
			return
		}
		done <- callOutcome{res: raw.(map[string]any)}
	}()

	testutil.WaitForFile(t, childFile, 3*time.Second)
	leaderPID := readPIDFile(t, leaderFile)
	childPID := readPIDFile(t, childFile)

	cancel()
	outcome := testutil.WaitForChan(t, done, 3*time.Second, "canceled shell_exec return")
	if outcome.err != nil {
		t.Fatalf("expected structured canceled result, got error: %v", outcome.err)
	}
	if outcome.res["canceled"] != true || outcome.res["exit_code"] != 130 {
		t.Fatalf("expected canceled=true exit_code=130, got: %+v", outcome.res)
	}
	assertProcessGone(t, leaderPID, fmt.Sprintf("trapped leader %d exit", leaderPID))
	assertProcessGone(t, childPID, fmt.Sprintf("trapped grandchild %d exit", childPID))
}

func TestShellExecContextCancelKillsGrandchildAfterLeaderExitsEarly(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	leaderFile := filepath.Join(e.Root(), "early_leader.pid")
	childFile := filepath.Join(e.Root(), "early_child.pid")
	// Leader spawns grandchild that inherits stdout/stderr, writes both PIDs, and exits immediately.
	script := fmt.Sprintf(
		"echo $$ > %q; sleep 60 & echo $! > %q && mv %q %q; exit 0",
		leaderFile, childFile+".tmp", childFile+".tmp", childFile,
	)

	type callOutcome struct {
		res map[string]any
		err error
	}
	done := make(chan callOutcome, 1)
	go func() {
		raw, err := e.Call(ctx, "shell_exec", map[string]any{
			"command":     script,
			"timeout_sec": 30,
		})
		if err != nil {
			done <- callOutcome{err: err}
			return
		}
		done <- callOutcome{res: raw.(map[string]any)}
	}()

	testutil.WaitForFile(t, childFile, 3*time.Second)
	leaderPID := readPIDFile(t, leaderFile)
	childPID := readPIDFile(t, childFile)

	testutil.WaitUntil(t, 2*time.Second, fmt.Sprintf("leader %d early exit", leaderPID), func() bool {
		return processExitedOrZombie(leaderPID)
	})
	cancel()
	outcome := testutil.WaitForChan(t, done, 3*time.Second, "early-exit canceled shell_exec return")
	if outcome.err != nil {
		t.Fatalf("unexpected error from canceled early-exit shell_exec: %v", outcome.err)
	}
	assertProcessGone(t, childPID, fmt.Sprintf("early-exit grandchild %d exit", childPID))
}

func TestCommandTimeoutKillsGrandchildProcess(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	pidFile := filepath.Join(e.Root(), "cmd_timeout_grandchild.pid")
	tmpFile := pidFile + ".tmp"
	script := fmt.Sprintf("sh -c 'sleep 60 & echo $! > \"$1\" && mv \"$1\" \"$2\"; wait' _ %q %q", tmpFile, pidFile)

	cmd, err := e.Command(context.Background(), compute.Request{
		Command:    script,
		TimeoutSec: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exitErr) {
		t.Fatalf("expected timeout ExitError, got %v", err)
	}
	childPID := readPIDFile(t, pidFile)
	assertProcessGone(t, childPID, fmt.Sprintf("command timeout grandchild %d exit", childPID))
}
