//go:build linux

package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
	"github.com/LazyGreed/gemini-harness/internal/telemetry"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func mockBuilder(root string) jobs.Builder {
	return func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		if args["detached"] != true {
			return nil, errors.New("builder did not receive detached mode")
		}
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args["command"].(string))
		cmd.Dir = filepath.Join(root, args["cwd"].(string))
		return cmd, nil
	}
}

func manager(t *testing.T, root string, builder jobs.Builder, opts jobs.Options) *jobs.Manager {
	t.Helper()
	m, err := jobs.NewWithOptions(root, builder, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.Stop()
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func call(t *testing.T, m *jobs.Manager, name string, args map[string]any) map[string]any {
	t.Helper()
	result, err := m.Call(context.Background(), name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return result.(map[string]any)
}

func enqueue(t *testing.T, m *jobs.Manager, command string) string {
	t.Helper()
	return call(t, m, "job_start", map[string]any{"command": command})["id"].(string)
}

func waitFor(t *testing.T, m *jobs.Manager, id string, status jobs.JobStatus) map[string]any {
	t.Helper()
	want := string(status)
	return testutil.WaitUntilValue(t, 5*time.Second, fmt.Sprintf("job %s to reach %s", id, want), func() (map[string]any, bool) {
		view := call(t, m, "job_inspect", map[string]any{"job_id": id})
		return view, view["status"] == want
	})
}

func exitCode(t *testing.T, result map[string]any) int {
	t.Helper()
	code, ok := result["exit_code"].(int)
	if !ok {
		t.Fatalf("missing exit code: %+v", result)
	}
	return code
}

func TestLifecycleMetricsAndCursor(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	result, err := m.Call(ctx, "job_start", map[string]any{
		"command":         `printf '%s\n' '{"epoch":1,"loss":0.75}'; sleep .1; printf 'step=2 acc=0.91\n' >&2; printf ok >model.bin`,
		"name":            "metrics",
		"metric_regex":    `acc=(?P<acc>[0-9.]+)`,
		"checkpoint_path": "model.bin",
	})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	id := result.(map[string]any)["id"]
	complete := call(t, m, "job_control", map[string]any{"job_id": id, "action": "wait", "wait_sec": 4})
	if complete["status"] != string(jobs.StatusCompleted) || exitCode(t, complete) != 0 {
		t.Fatalf("unexpected completion: %+v", complete)
	}
	full := call(t, m, "job_inspect", map[string]any{"job_id": id})
	metrics := full["metrics"].(map[string]any)
	if metrics["epoch"] != json.Number("1") || metrics["loss"] != json.Number("0.75") || metrics["acc"] != 0.91 || full["total_lines"] != 2 {
		t.Fatalf("unexpected metrics: %+v", full)
	}
	checkpoints := full["checkpoints"].([]map[string]any)
	if len(checkpoints) != 1 || checkpoints[0]["available"] != true {
		t.Fatalf("checkpoint was not reported: %+v", checkpoints)
	}
	first := call(t, m, "job_inspect", map[string]any{"job_id": id, "cursor": 0, "tail_lines": 1})
	second := call(t, m, "job_inspect", map[string]any{"job_id": id, "cursor": first["next_cursor"], "tail_lines": 1})
	if first["tail"] != `{"epoch":1,"loss":0.75}` || second["tail"] != "step=2 acc=0.91" || second["next_cursor"] != full["next_cursor"] {
		t.Fatalf("cursor output: %+v, %+v", first, second)
	}
	failure := enqueue(t, m, "echo boom; exit 7")
	failedJob := call(t, m, "job_control", map[string]any{"job_id": failure, "action": "wait", "wait_sec": 4})
	if failedJob["status"] != string(jobs.StatusFailed) || exitCode(t, failedJob) != 7 {
		t.Fatalf("unexpected failure: %+v", failedJob)
	}
}

func TestConcurrentStopAndAdmission(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1, MaxQueued: 1})
	active := enqueue(t, m, "sleep 30")
	live := waitFor(t, m, active, jobs.StatusRunning)
	if live["proc_stats"] == nil {
		t.Fatalf("missing live process stats: %+v", live)
	}
	pending := enqueue(t, m, "touch should-not-exist")
	if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("queue limit was ignored")
	}
	if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true", "allow_gpu": true}); err == nil {
		t.Fatal("GPU configuration was ignored")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := m.Call(ctx, "job_control", map[string]any{"job_id": active, "action": "wait", "wait_sec": 5}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("poll failed to honor the context: %v", err)
	}
	var checks sync.WaitGroup
	for range 8 {
		checks.Add(1)
		go func() {
			defer checks.Done()
			for range 5 {
				if _, err := m.Call(context.Background(), "job_inspect", map[string]any{"job_id": active}); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	checks.Wait()
	stopped := waitFor(t, m, active, jobs.StatusKilled)
	if exitCode(t, stopped) != -9 || stopped["stop_reason"] != "emergency" {
		t.Fatalf("unexpected stop: %+v", stopped)
	}
	waitFor(t, m, pending, jobs.StatusCanceled)
	if _, err := os.Stat(filepath.Join(root, "should-not-exist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled job ran: %v", err)
	}
	if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("manager accepted a job after emergency stop")
	}
}

func TestCloseSurvivalAndUnknownMockExit(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1})
	id := enqueue(t, m, "while [ ! -f release ]; do sleep .05; done; echo released")
	waitFor(t, m, id, jobs.StatusRunning)
	pending := enqueue(t, m, "echo second")
	if other, err := jobs.New(root, mockBuilder(root)); err == nil {
		_ = other.Close()
		t.Fatal("concurrent managers acquired the same store")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	adopted := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1})
	waitFor(t, adopted, id, jobs.StatusRunning)
	waitFor(t, adopted, pending, jobs.StatusQueued)
	if err := os.WriteFile(filepath.Join(root, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unknown := waitFor(t, adopted, id, jobs.StatusInterrupted)
	if unknown["exit_code"] != nil || unknown["tail"] != "released" {
		t.Fatalf("unknown exit was reported as known: %+v", unknown)
	}
	waitFor(t, adopted, pending, jobs.StatusCompleted)
}

func TestDeadlineAndPartialLine(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	id := call(t, m, "job_start", map[string]any{"command": `printf '{"step":1}'; sleep 30`, "timeout_sec": 1})["id"]
	waitFor(t, m, id.(string), jobs.StatusRunning)
	log := call(t, m, "job_inspect", map[string]any{"job_id": id, "cursor": 0, "wait_sec": .2})
	if log["next_cursor"] != int64(0) || log["tail"] != "" {
		t.Fatalf("active partial line consumed the cursor: %+v", log)
	}
	done := call(t, m, "job_control", map[string]any{"job_id": id, "action": "wait", "wait_sec": 4})
	if done["status"] != string(jobs.StatusTimedOut) || exitCode(t, done) != -9 {
		t.Fatalf("deadline did not terminate the job: %+v", done)
	}
	log = call(t, m, "job_inspect", map[string]any{"job_id": id, "cursor": 0})
	if log["metrics"].(map[string]any)["step"] != json.Number("1") || log["next_cursor"] != int64(10) {
		t.Fatalf("terminal partial line was lost: %+v", log)
	}
}

func TestRejectsSymlinkPathsAndStaleIdentity(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"link/secret", "../secret", ".harness/private/secret", outside} {
		_, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true", "artifact_paths": []string{path}})
		if err == nil {
			t.Fatalf("accepted unsafe artifact path %q", path)
		}
	}
	id := enqueue(t, m, "echo test")
	waitFor(t, m, id, jobs.StatusCompleted)
	logPath := filepath.Join(root, jobs.StoreRelPath, id+".log")
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), logPath); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Call(context.Background(), "job_inspect", map[string]any{"job_id": id}); err == nil {
		t.Fatal("opened a symlink in private storage")
	}
	bootID := m.BootID()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	own, err := jobs.CurrentProcessIdentity()
	if err != nil {
		t.Fatal(err)
	}
	s, err := jobs.OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := jobs.NewID()
	if err != nil {
		t.Fatal(err)
	}
	candidate := own
	candidate.Start++
	if err := s.Save(&jobs.Record{
		Version: 1, ID: stale, Status: jobs.StatusRunning, BootID: bootID,
		Leader: candidate, Target: candidate, Sandbox: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := manager(t, root, mockBuilder(root), jobs.Options{})
	view := call(t, reopened, "job_control", map[string]any{"job_id": stale, "action": "kill"})
	if view["status"] != string(jobs.StatusInterrupted) || view["exit_code"] != nil {
		t.Fatalf("stale identity was treated as live: %+v", view)
	}
}

func TestGPUUnavailableAndGPUCSV(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{NvidiaSMI: filepath.Join(root, "nvidia-smi")})
	view := call(t, m, "gpu_status", nil)
	if view["gpu_available"] != false || view["gpu_error"] == nil || len(view["gpus"].([]map[string]any)) != 0 {
		t.Fatalf("unexpected GPU status: %+v", view)
	}
	if view["host"].(map[string]any)["cpu_count"].(int) < 1 {
		t.Fatalf("missing host status: %+v", view)
	}
	devices, err := telemetry.ParseGPU([]byte("0, NVIDIA Test, 12, 1024, 4096, N/A, 17.5\n"))
	if err != nil || len(devices) != 1 || devices[0].MemoryTotalMB.Any() != int64(4096) || devices[0].PowerDrawW.Any() != 17.5 || devices[0].TemperatureC.Any() != nil {
		t.Fatalf("invalid CSV parse: %+v %v", devices, err)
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

const daemonRootEnv = "GEMINI_JOB_TEST_DAEMON_ROOT"

func TestDaemonProcess(t *testing.T) {
	root := os.Getenv(daemonRootEnv)
	if root == "" {
		return
	}
	m, err := jobs.New(root, bwrapBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	id := enqueue(t, m, `while [ ! -f release ]; do sleep .05; done; printf 'resumed\n'; exit 7`)
	waitFor(t, m, id, jobs.StatusRunning)
	fmt.Print(id)
	os.Exit(0) // The test daemon exits without running Manager.Close or Cmd.Wait.
}

func TestBubblewrapExitReceiptAfterDaemonExit(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	probe, _ := bwrapBuilder(root)(context.Background(), map[string]any{"command": "exit 0"})
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("Bubblewrap namespaces unavailable: %v %s", err, out)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDaemonProcess$")
	cmd.Env = append(os.Environ(), daemonRootEnv+"="+root)
	output, err := cmd.CombinedOutput()
	if err != nil || !jobs.ValidID(string(output)) {
		t.Fatalf("test daemon failed: %v %s", err, output)
	}
	id := string(output)
	m := manager(t, root, bwrapBuilder(root), jobs.Options{})
	waitFor(t, m, id, jobs.StatusRunning)
	if err := os.WriteFile(filepath.Join(root, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failure := waitFor(t, m, id, jobs.StatusFailed)
	if exitCode(t, failure) != 7 || failure["tail"] != "resumed" {
		t.Fatalf("missing post-restart exit receipt or log: %+v", failure)
	}
	if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("admission reopened automatically after abrupt daemon exit")
	}
	if err := m.ResetStop(); err != nil {
		t.Fatal(err)
	}
	kill := enqueue(t, m, `sleep 30 & printf '%s\n' "$!"; wait`)
	poll := call(t, m, "job_inspect", map[string]any{"job_id": kill, "cursor": 0, "wait_sec": 2})
	if _, err := strconv.Atoi(poll["tail"].(string)); err != nil {
		t.Fatalf("sandbox child never produced its PID: %+v", poll)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, bwrapBuilder(root), jobs.Options{})
	control := call(t, m, "job_control", map[string]any{"job_id": kill, "action": "kill", "wait_sec": 4})
	if control["status"] != string(jobs.StatusKilled) || exitCode(t, control) != 137 {
		t.Fatalf("sandbox process tree did not terminate: %+v", control)
	}
	t.Run("systemd-scope", func(t *testing.T) {
		builder := func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
			args["test_scope"] = true
			return bwrapBuilder(root)(ctx, args)
		}
		probe, _ := builder(context.Background(), map[string]any{"command": "exit 0"})
		if out, err := probe.CombinedOutput(); err != nil {
			t.Skipf("systemd user scope unavailable: %v %s", err, out)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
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
	})
}

func TestJobStopRunningQueuedAndOwnerIsolation(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1})
	alice := jobs.WithOwner(context.Background(), "issuer:alice")
	bob := jobs.WithOwner(context.Background(), "issuer:bob")

	res, err := m.Call(alice, "job_start", map[string]any{"command": "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	activeID := res.(map[string]any)["id"].(string)
	waitFor(t, m, activeID, jobs.StatusRunning)

	res, err = m.Call(alice, "job_start", map[string]any{"command": "touch should-not-run-stop"})
	if err != nil {
		t.Fatal(err)
	}
	queuedID := res.(map[string]any)["id"].(string)

	for _, id := range []string{activeID, queuedID} {
		if _, err := m.Call(bob, "job_stop", map[string]any{"job_id": id}); err == nil || err.Error() != fmt.Sprintf("unknown job_id %q", id) {
			t.Fatalf("bob stopped alice's job %s: %v", id, err)
		}
	}

	canceledView, err := m.Call(alice, "job_stop", map[string]any{"job_id": queuedID})
	if err != nil {
		t.Fatal(err)
	}
	if canceledView.(map[string]any)["status"] != string(jobs.StatusCanceled) {
		t.Fatalf("expected queued job canceled via job_stop: %+v", canceledView)
	}

	stoppedView, err := m.Call(alice, "job_stop", map[string]any{"job_id": activeID, "wait_sec": 4})
	if err != nil {
		t.Fatal(err)
	}
	if stoppedView.(map[string]any)["status"] != string(jobs.StatusKilled) {
		t.Fatalf("expected running job killed via job_stop: %+v", stoppedView)
	}
	if _, err := os.Stat(filepath.Join(root, "should-not-run-stop")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled job executed: %v", err)
	}
}

func TestQueuedBlockedByAndCancelActive(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1, AllowGPU: true, MaxGPU: 1})
	alice := jobs.WithOwner(context.Background(), "issuer:alice")
	bob := jobs.WithOwner(context.Background(), "issuer:bob")

	res, err := m.Call(alice, "job_start", map[string]any{"command": "sleep 30", "allow_gpu": true})
	if err != nil {
		t.Fatal(err)
	}
	gpu1 := res.(map[string]any)["id"].(string)
	waitFor(t, m, gpu1, jobs.StatusRunning)

	res, err = m.Call(alice, "job_start", map[string]any{"command": "echo queued-gpu", "allow_gpu": true})
	if err != nil {
		t.Fatal(err)
	}
	gpu2View := res.(map[string]any)
	gpu2 := gpu2View["id"].(string)
	if gpu2View["status"] != string(jobs.StatusQueued) || gpu2View["blocked_by"] != gpu1 {
		t.Fatalf("job_start missing blocked_by: %+v", gpu2View)
	}
	inspected, err := m.Call(alice, "job_inspect", map[string]any{"job_id": gpu2})
	if err != nil {
		t.Fatal(err)
	}
	if inspected.(map[string]any)["blocked_by"] != gpu1 {
		t.Fatalf("job_inspect missing blocked_by: %+v", inspected)
	}
	if _, err := m.Call(alice, "job_stop", map[string]any{"job_id": gpu2}); err != nil {
		t.Fatal(err)
	}

	// Cross-owner cancel_active must not cancel Alice's active job or leak Alice's job ID.
	bobRes, err := m.Call(bob, "job_start", map[string]any{"command": "echo bob", "allow_gpu": true, "cancel_active": true})
	if err != nil {
		t.Fatal(err)
	}
	bobView := bobRes.(map[string]any)
	bobID := bobView["id"].(string)
	if _, leaked := bobView["blocked_by"]; leaked {
		t.Fatalf("cross-owner blocked_by leaked: %+v", bobView)
	}
	if aliceNow := call(t, m, "job_inspect", map[string]any{"job_id": gpu1}); aliceNow["status"] != string(jobs.StatusRunning) {
		t.Fatalf("bob's cancel_active stopped alice's job: %+v", aliceNow)
	}
	if _, err := m.Call(bob, "job_stop", map[string]any{"job_id": bobID}); err != nil {
		t.Fatal(err)
	}

	// Same-owner cancel_active cancels Alice's blocking GPU job and lets the replacement run.
	replRes, err := m.Call(alice, "job_start", map[string]any{"command": "echo replaced", "allow_gpu": true, "cancel_active": true})
	if err != nil {
		t.Fatal(err)
	}
	replID := replRes.(map[string]any)["id"].(string)
	oldDone := waitFor(t, m, gpu1, jobs.StatusKilled)
	if oldDone["stop_reason"] != "cancel_active" {
		t.Fatalf("unexpected stop_reason on replaced job: %+v", oldDone)
	}
	newDone := waitFor(t, m, replID, jobs.StatusCompleted)
	if newDone["tail"] != "replaced" {
		t.Fatalf("replacement job did not complete cleanly: %+v", newDone)
	}
}

func TestNonGPUAsyncLaneConcurrentWithGPU(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 2, AllowGPU: true, MaxGPU: 1})

	gpu1 := call(t, m, "job_start", map[string]any{"command": "while [ ! -f release-gpu ]; do sleep .05; done; echo gpu1", "allow_gpu": true})["id"].(string)
	waitFor(t, m, gpu1, jobs.StatusRunning)

	gpu2View := call(t, m, "job_start", map[string]any{"command": "echo gpu2", "allow_gpu": true})
	gpu2 := gpu2View["id"].(string)
	if gpu2View["blocked_by"] != gpu1 {
		t.Fatalf("second GPU job should be blocked by first GPU job: %+v", gpu2View)
	}

	cpu1 := call(t, m, "job_start", map[string]any{"command": "while [ ! -f release-cpu ]; do sleep .05; done; echo cpu1", "allow_gpu": false})["id"].(string)
	cpu2 := call(t, m, "job_start", map[string]any{"command": "while [ ! -f release-cpu ]; do sleep .05; done; echo cpu2", "allow_gpu": false})["id"].(string)
	waitFor(t, m, cpu1, jobs.StatusRunning)
	waitFor(t, m, cpu2, jobs.StatusRunning)

	// GPU job 2 must still be queued behind GPU job 1 while both CPU jobs run concurrently.
	if view := call(t, m, "job_inspect", map[string]any{"job_id": gpu2}); view["status"] != string(jobs.StatusQueued) || view["blocked_by"] != gpu1 {
		t.Fatalf("second GPU job did not stay serialized behind gpu1: %+v", view)
	}

	if err := os.WriteFile(filepath.Join(root, "release-cpu"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, cpu1, jobs.StatusCompleted)
	waitFor(t, m, cpu2, jobs.StatusCompleted)

	if err := os.WriteFile(filepath.Join(root, "release-gpu"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, gpu1, jobs.StatusCompleted)
	waitFor(t, m, gpu2, jobs.StatusCompleted)
}

func TestInspectPollingTrimsCommandAndTailLines(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	id := enqueue(t, m, `printf 'alpha\nbeta\n'`)
	waitFor(t, m, id, jobs.StatusCompleted)

	initial := call(t, m, "job_inspect", map[string]any{"job_id": id})
	if initial["command"] != `printf 'alpha\nbeta\n'` {
		t.Fatalf("initial inspect missing command: %+v", initial)
	}
	if _, ok := initial["tail_lines"]; !ok {
		t.Fatalf("initial inspect missing tail_lines: %+v", initial)
	}

	initialNoCmd := call(t, m, "job_inspect", map[string]any{"job_id": id, "include_command": false})
	if _, ok := initialNoCmd["command"]; ok {
		t.Fatalf("initial inspect with include_command=false kept command: %+v", initialNoCmd)
	}

	poll := call(t, m, "job_inspect", map[string]any{"job_id": id, "cursor": 0})
	if _, ok := poll["command"]; ok {
		t.Fatalf("cursor poll unexpectedly included command: %+v", poll)
	}
	if _, ok := poll["tail_lines"]; ok {
		t.Fatalf("cursor poll unexpectedly included redundant tail_lines: %+v", poll)
	}
	if poll["tail"] != "alpha\nbeta" {
		t.Fatalf("cursor poll lost tail output: %+v", poll)
	}

	pollWithCmd := call(t, m, "job_inspect", map[string]any{"job_id": id, "cursor": 0, "include_command": true})
	if pollWithCmd["command"] != `printf 'alpha\nbeta\n'` {
		t.Fatalf("cursor poll with include_command=true omitted command: %+v", pollWithCmd)
	}
	if _, ok := pollWithCmd["tail_lines"]; ok {
		t.Fatalf("cursor poll with include_command=true included redundant tail_lines: %+v", pollWithCmd)
	}
}
