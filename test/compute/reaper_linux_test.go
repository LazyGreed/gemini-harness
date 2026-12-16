//go:build linux

package compute_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestEnableChildSubreaper(t *testing.T) {
	if err := compute.EnableChildSubreaper(); err != nil {
		t.Fatalf("EnableChildSubreaper failed: %v", err)
	}
	t.Cleanup(func() {
		_ = compute.DisableChildSubreaper()
	})
	ok, err := compute.IsChildSubreaper()
	if err != nil {
		t.Fatalf("IsChildSubreaper failed: %v", err)
	}
	if !ok {
		t.Fatal("expected IsChildSubreaper()=true after EnableChildSubreaper()")
	}
}

func TestShellExecTimeoutKillsSetsidChild(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	pidFile := filepath.Join(e.Root(), "setsid_timeout.pid")
	tmpFile := pidFile + ".tmp"
	script := fmt.Sprintf(
		`python3 -c 'import os, subprocess, sys, time
p = subprocess.Popen(["sleep", "60"], start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
with open(sys.argv[1], "w") as f:
    f.write(str(p.pid))
os.replace(sys.argv[1], sys.argv[2])
time.sleep(60)' %q %q`,
		tmpFile, pidFile,
	)

	res := call(t, e, "shell_exec", map[string]any{
		"command":     script,
		"timeout_sec": 1,
	})
	if res["timed_out"] != true || res["exit_code"] != 124 {
		t.Fatalf("expected timeout_sec=1 result with exit_code=124, got: %+v", res)
	}
	childPID := readPIDFile(t, pidFile)
	assertProcessGone(t, childPID, fmt.Sprintf("setsid child %d exit on timeout", childPID))
}

func TestShellExecEmergencyStopKillsDoubleForkedSetsidDaemon(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
	pidFile := filepath.Join(e.Root(), "setsid_doublefork.pid")
	tmpFile := pidFile + ".tmp"
	// Intermediate child spawns a setsid() grandchild and exits immediately so the
	// grandchild is reparented before Engine.Stop() (Emergency Stop) triggers.
	script := fmt.Sprintf(
		`python3 -c 'import os, subprocess, sys, time
mid = subprocess.Popen([
    "python3", "-c",
    "import os, subprocess, sys; "
    "p = subprocess.Popen([\"sleep\", \"60\"], start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL); "
    "open(sys.argv[1], \"w\").write(str(p.pid)); os.replace(sys.argv[1], sys.argv[2])",
    sys.argv[1], sys.argv[2],
])
mid.wait()
time.sleep(60)' %q %q`,
		tmpFile, pidFile,
	)

	type outcome struct {
		res map[string]any
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		raw, err := e.Call(context.Background(), "shell_exec", map[string]any{
			"command":     script,
			"timeout_sec": 30,
		})
		if err != nil {
			done <- outcome{err: err}
			return
		}
		done <- outcome{res: raw.(map[string]any)}
	}()

	testutil.WaitForFile(t, pidFile, 3*time.Second)
	daemonPID := readPIDFile(t, pidFile)

	// Emergency stop cancels all active foreground executions.
	e.Stop()
	got := testutil.WaitForChan(t, done, 3*time.Second, "emergency-stopped shell_exec return")
	if got.err != nil {
		t.Fatalf("expected structured canceled result, got error: %v", got.err)
	}
	if got.res["canceled"] != true {
		t.Fatalf("expected canceled=true after Engine.Stop, got: %+v", got.res)
	}
	assertProcessGone(t, daemonPID, fmt.Sprintf("double-forked setsid daemon %d exit on Engine.Stop", daemonPID))
}
