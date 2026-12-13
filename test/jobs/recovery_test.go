//go:build linux

package jobs_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestOwnerIsolationAndTaskAssociationAcrossRestart(t *testing.T) {
	root := t.TempDir()
	operator := context.Background()
	alice := jobs.WithOwner(operator, "issuer:alice")
	bob := jobs.WithOwner(operator, "issuer:bob")
	options := jobs.Options{AuthorizeTask: func(_ context.Context, owner, taskID string) error {
		if owner == "issuer:alice" && taskID == "alice-task" {
			return nil
		}
		return errors.New("private task ownership detail")
	}}
	m := manager(t, root, mockBuilder(root), options)
	legacy := enqueue(t, m, "true")
	if _, err := m.Call(bob, "job_start", map[string]any{"command": "true", "task_id": "alice-task"}); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("cross-owner task association leaked or succeeded: %v", err)
	}
	for _, key := range []string{"owner", "principal"} {
		if _, err := m.Call(bob, "job_start", map[string]any{"command": "true", key: "issuer:alice"}); err == nil {
			t.Fatalf("owner override via %s was accepted", key)
		}
	}
	if _, err := m.Call(jobs.WithOwner(operator, ""), "job_inspect", nil); err == nil {
		t.Fatal("an empty authenticated principal gained operator access")
	}
	value, err := m.Call(alice, "job_start", map[string]any{"command": "true", "task_id": "alice-task"})
	if err != nil {
		t.Fatal(err)
	}
	id := value.(map[string]any)["id"].(string)
	waitFor(t, m, id, jobs.StatusCompleted)
	waitFor(t, m, legacy, jobs.StatusCompleted)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, mockBuilder(root), jobs.Options{})
	if _, err := m.Call(alice, "job_start", map[string]any{"command": "true", "task_id": "alice-task"}); err == nil {
		t.Fatal("remote task association succeeded without the authorization hook")
	}
	var checks sync.WaitGroup
	for range 6 {
		checks.Go(func() {
			for _, attempt := range []struct {
				ctx  context.Context
				id   string
				tool string
			}{
				{bob, id, "job_inspect"}, {bob, id, "job_control"}, {alice, legacy, "job_inspect"}, {alice, legacy, "job_control"},
			} {
				_, err := m.Call(attempt.ctx, attempt.tool, map[string]any{"job_id": attempt.id})
				if err == nil || err.Error() != fmt.Sprintf("unknown job_id %q", attempt.id) {
					t.Errorf("%s exposed another owner’s job: %v", attempt.tool, err)
				}
			}
		})
	}
	checks.Wait()
	for _, expected := range []struct {
		ctx   context.Context
		count int
	}{{alice, 1}, {bob, 0}, {operator, 2}} {
		v, err := m.Call(expected.ctx, "job_inspect", nil)
		if err != nil || v.(map[string]any)["count"] != expected.count {
			t.Fatalf("unexpected list for principal: %+v %v", v, err)
		}
	}
	associated := call(t, m, "job_inspect", map[string]any{"job_id": id})
	if associated["owner"] != "issuer:alice" || associated["task_id"] != "alice-task" {
		t.Fatalf("owner-bound task reference lost on restart: %+v", associated)
	}
}

func TestWorkspaceNetworkModeForRestoredJobs(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow_network=%t", enabled), func(t *testing.T) {
			root := t.TempDir()
			options := jobs.Options{MaxRunning: 1, AllowNetwork: !enabled, ManageNetwork: true}
			m := manager(t, root, mockBuilder(root), options)
			active := enqueue(t, m, "while [ ! -f release ]; do sleep .05; done")
			if view := waitFor(t, m, active, jobs.StatusRunning); view["allow_network"] != !enabled {
				t.Fatalf("running job lost its launch setting: %v", view)
			}
			pending := enqueue(t, m, "true")
			if view := waitFor(t, m, pending, jobs.StatusQueued); view["allow_network"] != !enabled {
				t.Fatalf("queued job lost its submission setting: %v", view)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			options.AllowNetwork = enabled
			build := mockBuilder(root)
			m = manager(t, root, func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
				if args["allow_network"] != enabled {
					return nil, fmt.Errorf("builder received allow_network=%v, want %t", args["allow_network"], enabled)
				}
				return build(ctx, args)
			}, options)
			if view := waitFor(t, m, active, jobs.StatusRunning); view["allow_network"] != !enabled {
				t.Fatalf("restored running job was assigned a new setting: %v", view)
			}
			if view := waitFor(t, m, pending, jobs.StatusQueued); view["allow_network"] != enabled {
				t.Fatalf("restored queued job kept a stale setting: %v", view)
			}
			if err := os.WriteFile(filepath.Join(root, "release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if view := waitFor(t, m, pending, jobs.StatusCompleted); view["allow_network"] != enabled {
				t.Fatalf("completed job has a stale setting: %v", view)
			}
		})
	}
}

func TestEmergencyStopSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1})
	active := enqueue(t, m, "sleep 30")
	waitFor(t, m, active, jobs.StatusRunning)
	pending := enqueue(t, m, "touch should-not-run")
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, active, jobs.StatusKilled)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, mockBuilder(root), jobs.Options{})
	if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("restart cleared the emergency stop latch")
	}
	status := call(t, m, "job_inspect", nil)["admission"].(map[string]any)
	if status["accepting"] != false || status["emergency_stop_durable"] != true {
		t.Fatalf("operator lost stop status after restart: %+v", status)
	}
	waitFor(t, m, pending, jobs.StatusCanceled)
	if err := m.ResetStop(); err != nil {
		t.Fatal(err)
	}
	id := enqueue(t, m, "true")
	waitFor(t, m, id, jobs.StatusCompleted)
	if _, err := os.Stat(filepath.Join(root, "should-not-run")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending job escaped emergency stop: %v", err)
	}
}

func TestFailedResetSyncPreservesAdmissionGuard(t *testing.T) {
	root := t.TempDir()
	m, err := jobs.New(root, mockBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}

	resetSyncErr := errors.New("injected directory sync failure")
	marker := filepath.Join(root, jobs.StoreRelPath, jobs.EmergencyStopFile)
	var fired atomic.Bool
	m.SetSyncDirHook(func(next func() error) error {
		if !fired.CompareAndSwap(false, true) {
			return next()
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("emergency marker was still present at directory sync: %v", err)
		}
		return resetSyncErr
	})
	resetErr := m.ResetStop()
	m.SetSyncDirHook(nil)
	if !errors.Is(resetErr, resetSyncErr) {
		t.Fatalf("reset did not surface directory sync failure: %v", resetErr)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)); err != nil {
		t.Fatalf("shutdown removed the admission guard after failed reset: %v", err)
	}

	reopened := manager(t, root, mockBuilder(root), jobs.Options{})
	status := call(t, reopened, "job_inspect", nil)["admission"].(map[string]any)
	if status["accepting"] != false || (status["unclean_shutdown"] != true && status["emergency_stop_durable"] != true) {
		t.Fatalf("failed reset reopened admission: %+v", status)
	}
	if _, err := reopened.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("accepted a job before the operator retried reset")
	}
	if err := reopened.ResetStop(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reopened, enqueue(t, reopened, "true"), jobs.StatusCompleted)
}

func TestFailedStopPersistenceLeavesDurableAdmissionGuard(t *testing.T) {
	root := t.TempDir()
	m, err := jobs.New(root, mockBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	id := enqueue(t, m, "sleep 30")
	waitFor(t, m, id, jobs.StatusRunning)
	marker := filepath.Join(root, jobs.StoreRelPath, jobs.EmergencyStopFile)
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(); err == nil || !strings.Contains(err.Error(), "persist emergency stop") {
		t.Fatalf("stop persistence failure was hidden: %v", err)
	}
	waitFor(t, m, id, jobs.StatusRunning)
	status := call(t, m, "job_inspect", nil)["admission"].(map[string]any)
	if status["accepting"] != false || status["error"] == "" {
		t.Fatalf("operator lost persistence failure: %+v", status)
	}
	if err := m.Close(); err == nil {
		t.Fatal("shutdown dropped the stop error")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	adopted := manager(t, root, mockBuilder(root), jobs.Options{})
	status = call(t, adopted, "job_inspect", nil)["admission"].(map[string]any)
	if status["accepting"] != false || status["unclean_shutdown"] != true {
		t.Fatalf("a failed durable stop reopened admission: %+v", status)
	}
	waitFor(t, adopted, id, jobs.StatusRunning)
	if err := adopted.Stop(); err != nil {
		t.Fatal(err)
	}
	// The first manager may still reap its child. The adopted manager has no
	// Bubblewrap receipt from this mock and must report the exit as unknown.
	waitFor(t, adopted, id, jobs.StatusInterrupted)
}

func TestSignalRequiresDurableIntent(t *testing.T) {
	root := t.TempDir()
	m, err := jobs.New(root, mockBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.Stop()
		_ = m.Close()
	})
	id := enqueue(t, m, "sleep 30")
	waitFor(t, m, id, jobs.StatusRunning)
	path := filepath.Join(root, jobs.StoreRelPath, id+".json")
	backup := path + ".bak"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	_, controlErr := m.Call(context.Background(), "job_control", map[string]any{"job_id": id, "action": "kill"})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatal(err)
	}
	if controlErr == nil || !strings.Contains(controlErr.Error(), "persist signal intent") {
		t.Fatalf("intent write failure was hidden: %v", controlErr)
	}
	live := waitFor(t, m, id, jobs.StatusRunning)
	if live["pending_signal"] != nil || live["delivered_signal"] != nil {
		t.Fatalf("a signal was recorded despite the failed intent write: %+v", live)
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, id, jobs.StatusKilled)
}

func TestReleaseBuilderFilesOnEveryLaunchPath(t *testing.T) {
	for _, test := range []struct {
		name   string
		status jobs.JobStatus
	}{
		{"success", jobs.StatusCompleted},
		{"start-failure", jobs.StatusFailed},
		{"build-failure", jobs.StatusFailed},
		{"abandoned", jobs.StatusCanceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			shared, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer shared.Close()
			owned, err := os.CreateTemp(root, "builder-file-")
			if err != nil {
				t.Fatal(err)
			}
			defer owned.Close()
			building, proceed := make(chan struct{}), make(chan struct{})
			released := make(chan struct{}, 2)
			m := manager(t, root, func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
				cmd, err := mockBuilder(root)(ctx, args)
				cmd.ExtraFiles = []*os.File{shared, owned}
				switch test.name {
				case "start-failure":
					cmd.Path = filepath.Join(root, "missing-command")
				case "build-failure":
					err = errors.New("builder failure after opening files")
				case "abandoned":
					close(building)
					<-proceed
				}
				return cmd, err
			}, jobs.Options{ReleaseCommandFiles: func(cmd *exec.Cmd) {
				if files := cmd.ExtraFiles; len(files) != 2 || files[0] != shared || files[1] != owned {
					t.Errorf("callback received modified builder descriptors: %+v", files)
				}
				if err := owned.Close(); err != nil {
					t.Error(err)
				}
				released <- struct{}{}
			}})
			id := enqueue(t, m, "test -r /proc/self/fd/4")
			if test.name == "abandoned" {
				select {
				case <-building:
				case <-time.After(5 * time.Second):
					close(proceed)
					t.Fatal("builder did not start")
				}
				stopErr := m.Stop()
				close(proceed)
				if stopErr != nil {
					t.Fatal(stopErr)
				}
			}
			waitFor(t, m, id, test.status)
			select {
			case <-released:
			case <-time.After(5 * time.Second):
				t.Fatal("builder descriptors were not released")
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if len(released) != 0 {
				t.Fatal("builder callback ran more than once")
			}
			if _, err := shared.Stat(); err != nil {
				t.Fatalf("shared descriptor was closed: %v", err)
			}
		})
	}
}

func TestUnconfirmedCrashStatesDoNotClaimExitCode(t *testing.T) {
	root := t.TempDir()
	s, err := jobs.OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		record jobs.Record
		code   int
		error  string
	}{
		{jobs.Record{Status: jobs.StatusStarting, LaunchPhase: jobs.PhaseReleasePending, Sandbox: true}, 125, "payload release"},
		{jobs.Record{Status: jobs.StatusRunning, LaunchPhase: jobs.PhaseReleaseSent, Sandbox: true, PendingSignal: int(syscall.SIGKILL)}, 137, "signal delivery"},
	}
	for i := range tests {
		test := &tests[i]
		test.record.ID, err = jobs.NewID()
		if err != nil {
			t.Fatal(err)
		}
		test.record.Version = 1
		if err := s.Save(&test.record); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, jobs.StoreRelPath, test.record.ID+".status")
		if err := os.WriteFile(path, fmt.Appendf(nil, "{\"exit-code\":%d}\n", test.code), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	for _, test := range tests {
		view := waitFor(t, m, test.record.ID, jobs.StatusInterrupted)
		if view["exit_code"] != nil || view["observed_exit_code"] != test.code || !strings.Contains(view["error"].(string), test.error) {
			t.Fatalf("crash state asserted an unconfirmed result: %+v", view)
		}
	}
}
