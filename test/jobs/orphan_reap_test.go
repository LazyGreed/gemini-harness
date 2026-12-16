//go:build linux

package jobs_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func readJobPIDFile(t *testing.T, path string) int {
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

func assertJobProcessGone(t *testing.T, pid int, desc string) {
	t.Helper()
	testutil.WaitUntil(t, 3*time.Second, desc, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

func TestJobKillReapsSetsidChild(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})

	pidFile := filepath.Join(root, "job_setsid_kill.pid")
	tmpFile := pidFile + ".tmp"
	script := fmt.Sprintf(
		`python3 -c 'import os, subprocess, sys, time
p = subprocess.Popen(["sleep", "60"], start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
open(sys.argv[1], "w").write(str(p.pid))
os.replace(sys.argv[1], sys.argv[2])
time.sleep(60)' %q %q`,
		tmpFile, pidFile,
	)

	id := enqueue(t, m, script)
	testutil.WaitForFile(t, pidFile, 5*time.Second)
	childPID := readJobPIDFile(t, pidFile)

	call(t, m, "job_control", map[string]any{
		"job_id":   id,
		"action":   "kill",
		"wait_sec": 3,
	})
	waitFor(t, m, id, jobs.StatusKilled)
	assertJobProcessGone(t, childPID, fmt.Sprintf("setsid child %d exit on job_control kill", childPID))
}

func TestJobEmergencyStopReapsDoubleForkedSetsidDaemon(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})

	pidFile := filepath.Join(root, "job_setsid_emergency.pid")
	tmpFile := pidFile + ".tmp"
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

	id := enqueue(t, m, script)
	testutil.WaitForFile(t, pidFile, 5*time.Second)
	daemonPID := readJobPIDFile(t, pidFile)

	if err := m.Stop(); err != nil {
		t.Fatalf("Manager.Stop (Emergency Stop) failed: %v", err)
	}
	waitFor(t, m, id, jobs.StatusKilled)
	assertJobProcessGone(t, daemonPID, fmt.Sprintf("double-forked setsid daemon %d exit on Emergency Stop", daemonPID))
}

func TestJobTimeoutReapsSetsidChild(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})

	pidFile := filepath.Join(root, "job_setsid_timeout.pid")
	tmpFile := pidFile + ".tmp"
	script := fmt.Sprintf(
		`python3 -c 'import os, subprocess, sys, time
p = subprocess.Popen(["sleep", "60"], start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
open(sys.argv[1], "w").write(str(p.pid))
os.replace(sys.argv[1], sys.argv[2])
time.sleep(60)' %q %q`,
		tmpFile, pidFile,
	)

	id := call(t, m, "job_start", map[string]any{
		"command":     script,
		"timeout_sec": 1,
	})["id"].(string)
	testutil.WaitForFile(t, pidFile, 5*time.Second)
	childPID := readJobPIDFile(t, pidFile)

	waitFor(t, m, id, jobs.StatusTimedOut)
	assertJobProcessGone(t, childPID, fmt.Sprintf("setsid child %d exit on timeout", childPID))
}
