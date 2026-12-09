//go:build linux

package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestOwnerIsolationAndTaskAssociationAcrossRestart(t *testing.T) {
	root := t.TempDir()
	operator := context.Background()
	alice := WithOwner(operator, "issuer:alice")
	bob := WithOwner(operator, "issuer:bob")
	options := Options{AuthorizeTask: func(_ context.Context, owner, taskID string) error {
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
	if _, err := m.Call(WithOwner(operator, ""), "job_inspect", nil); err == nil {
		t.Fatal("an empty authenticated principal gained operator access")
	}
	value, err := m.Call(alice, "job_start", map[string]any{"command": "true", "task_id": "alice-task"})
	if err != nil {
		t.Fatal(err)
	}
	id := value.(map[string]any)["id"].(string)
	waitFor(t, m, id, completed)
	waitFor(t, m, legacy, completed)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, mockBuilder(root), Options{})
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
			options := Options{MaxRunning: 1, AllowNetwork: !enabled, ManageNetwork: true}
			m := manager(t, root, mockBuilder(root), options)
			active := enqueue(t, m, "while [ ! -f release ]; do sleep .05; done")
			if view := waitFor(t, m, active, running); view["allow_network"] != !enabled {
				t.Fatalf("running job lost its launch setting: %v", view)
			}
			pending := enqueue(t, m, "true")
			if view := waitFor(t, m, pending, queued); view["allow_network"] != !enabled {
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
			if view := waitFor(t, m, active, running); view["allow_network"] != !enabled {
				t.Fatalf("restored running job was assigned a new setting: %v", view)
			}
			if view := waitFor(t, m, pending, queued); view["allow_network"] != enabled {
				t.Fatalf("restored queued job kept a stale setting: %v", view)
			}
			if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if view := waitFor(t, m, pending, completed); view["allow_network"] != enabled {
				t.Fatalf("completed job has a stale setting: %v", view)
			}
		})
	}
}

func TestEmergencyStopSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), Options{MaxRunning: 1})
	active := enqueue(t, m, "sleep 30")
	waitFor(t, m, active, running)
	pending := enqueue(t, m, "touch should-not-run")
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, active, killed)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, mockBuilder(root), Options{})
	if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("restart cleared the emergency stop latch")
	}
	status := call(t, m, "job_inspect", nil)["admission"].(map[string]any)
	if status["accepting"] != false || status["emergency_stop_durable"] != true {
		t.Fatalf("operator lost stop status after restart: %+v", status)
	}
	waitFor(t, m, pending, canceled)
	if err := m.ResetStop(); err != nil {
		t.Fatal(err)
	}
	id := enqueue(t, m, "true")
	waitFor(t, m, id, completed)
	if _, err := os.Stat(filepath.Join(root, "should-not-run")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending job escaped emergency stop: %v", err)
	}
}

func TestFailedResetSyncPreservesAdmissionGuard(t *testing.T) {
	root := t.TempDir()
	m, err := New(root, mockBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}

	resetSyncErr := errors.New("injected directory sync failure")
	marker := filepath.Join(root, storePath, emergencyLatch)
	m.mu.Lock()
	syncDir := m.store.syncDir
	m.store.syncDir = func() error {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("emergency marker was still present at directory sync: %v", err)
		}
		return resetSyncErr
	}
	m.mu.Unlock()
	resetErr := m.ResetStop()
	m.mu.Lock()
	m.store.syncDir = syncDir
	m.mu.Unlock()
	if !errors.Is(resetErr, resetSyncErr) {
		t.Fatalf("reset did not surface directory sync failure: %v", resetErr)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, storePath, admissionGuard)); err != nil {
		t.Fatalf("shutdown removed the admission guard after failed reset: %v", err)
	}

	reopened := manager(t, root, mockBuilder(root), Options{})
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
	waitFor(t, reopened, enqueue(t, reopened, "true"), completed)
}

func TestFailedStopPersistenceLeavesDurableAdmissionGuard(t *testing.T) {
	root := t.TempDir()
	m, err := New(root, mockBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	id := enqueue(t, m, "sleep 30")
	waitFor(t, m, id, running)
	marker := filepath.Join(root, storePath, emergencyLatch)
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(); err == nil || !strings.Contains(err.Error(), "persist emergency stop") {
		t.Fatalf("stop persistence failure was hidden: %v", err)
	}
	waitFor(t, m, id, running)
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
	adopted := manager(t, root, mockBuilder(root), Options{})
	status = call(t, adopted, "job_inspect", nil)["admission"].(map[string]any)
	if status["accepting"] != false || status["unclean_shutdown"] != true {
		t.Fatalf("a failed durable stop reopened admission: %+v", status)
	}
	waitFor(t, adopted, id, running)
	if err := adopted.Stop(); err != nil {
		t.Fatal(err)
	}
	// The first manager may still reap its child. The adopted manager has no
	// Bubblewrap receipt from this mock and must report the exit as unknown.
	waitFor(t, adopted, id, interrupted)
}

func TestSignalRequiresDurableIntent(t *testing.T) {
	root := t.TempDir()
	m, err := New(root, mockBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		m.Stop()
		m.Close()
	})
	id := enqueue(t, m, "sleep 30")
	waitFor(t, m, id, running)
	path := filepath.Join(root, storePath, id+".json")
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
	live := waitFor(t, m, id, running)
	if live["pending_signal"] != nil || live["delivered_signal"] != nil {
		t.Fatalf("a signal was recorded despite the failed intent write: %+v", live)
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, id, killed)
}

func TestReleaseBuilderFilesOnEveryLaunchPath(t *testing.T) {
	for _, test := range []struct {
		name, status string
	}{
		{"success", completed}, {"start-failure", failed}, {"build-failure", failed}, {"abandoned", canceled},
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
			}, Options{ReleaseCommandFiles: func(cmd *exec.Cmd) {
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
	s, err := openStore(root)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		record record
		code   int
		error  string
	}{
		{record{Status: starting, LaunchPhase: releasePending, Sandbox: true}, 125, "payload release"},
		{record{Status: running, LaunchPhase: releaseSent, Sandbox: true, PendingSignal: int(syscall.SIGKILL)}, 137, "signal delivery"},
	}
	for i := range tests {
		test := &tests[i]
		test.record.ID, err = newID()
		if err != nil {
			t.Fatal(err)
		}
		test.record.Version = 1
		if err := s.save(&test.record); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, storePath, test.record.ID+".status")
		if err := os.WriteFile(path, fmt.Appendf(nil, "{\"exit-code\":%d}\n", test.code), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	m := manager(t, root, mockBuilder(root), Options{})
	for _, test := range tests {
		view := waitFor(t, m, test.record.ID, interrupted)
		if view["exit_code"] != nil || view["observed_exit_code"] != test.code || !strings.Contains(view["error"].(string), test.error) {
			t.Fatalf("crash state asserted an unconfirmed result: %+v", view)
		}
	}
}
