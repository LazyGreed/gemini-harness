//go:build linux

package jobs_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestEpochMonotonicPersistenceAndControls(t *testing.T) {
	root := t.TempDir()
	m1, err := jobs.NewWithOptions(root, mockBuilder(root), jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	e1 := m1.Epoch()
	if e1 < 1 {
		t.Fatalf("initial epoch = %d, want >= 1", e1)
	}
	epochPath := filepath.Join(root, jobs.StoreRelPath, jobs.EpochFile)
	if _, err := os.Stat(epochPath); err != nil {
		t.Fatalf("expected persisted epoch file %s: %v", epochPath, err)
	}

	id := enqueue(t, m1, "echo epoch-ok")
	done := waitFor(t, m1, id, jobs.StatusCompleted)
	if got, ok := done["birth_epoch"].(uint64); !ok || got != e1 {
		t.Fatalf("birth_epoch = %#v, want %d", done["birth_epoch"], e1)
	}

	if err := m1.Stop(); err != nil {
		t.Fatal(err)
	}
	e2 := m1.Epoch()
	if e2 <= e1 {
		t.Fatalf("epoch after Stop() = %d, want > %d", e2, e1)
	}
	if err := m1.ResetStop(); err != nil {
		t.Fatal(err)
	}
	e3 := m1.Epoch()
	if e3 <= e2 {
		t.Fatalf("epoch after ResetStop() = %d, want > %d", e3, e2)
	}
	listView := call(t, m1, "job_inspect", nil)
	admission, ok := listView["admission"].(map[string]any)
	if !ok || admission["epoch"] != e3 {
		t.Fatalf("admission view epoch = %#v, want %d", admission["epoch"], e3)
	}
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}

	// Restarting on the same workspace must advance the persisted epoch monotonically.
	m2 := manager(t, root, mockBuilder(root), jobs.Options{})
	if m2.Epoch() <= e3 {
		t.Fatalf("epoch after restart = %d, want > %d", m2.Epoch(), e3)
	}
}

func TestEpochFencesInFlightLaunchAcrossStopReset(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "ran.marker")
	entered := make(chan struct{})
	release := make(chan struct{})

	blockingBuilder := func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args["command"].(string))
		cmd.Dir = filepath.Join(root, args["cwd"].(string))
		return cmd, nil
	}

	m := manager(t, root, blockingBuilder, jobs.Options{})
	id := enqueue(t, m, "echo ran > "+marker)

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for builder entry")
	}

	// Advance epoch via Stop() + ResetStop() while launch is in flight.
	// m.stopped is false again afterward, so only epoch fencing can reject the stale launch.
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := m.ResetStop(); err != nil {
		t.Fatal(err)
	}
	close(release)

	// Wait briefly to confirm the fenced launch terminates without running the payload.
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		view := call(t, m, "job_inspect", map[string]any{"job_id": id})
		status := view["status"].(string)
		if status == string(jobs.StatusCanceled) || status == string(jobs.StatusFailed) {
			break
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("timed out waiting for fenced job %s to terminate (status=%s)", id, status)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("fenced job payload executed despite epoch advance")
	}
}

func TestEpochDoesNotDivergeOnFailedStopPersistence(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	before := m.Epoch()

	injected := errors.New("injected epoch sync failure")
	m.SetSyncDirHook(func(next func() error) error {
		return injected
	})
	stopErr := m.Stop()
	m.SetSyncDirHook(nil)
	if !errors.Is(stopErr, injected) {
		t.Fatalf("expected injected error from Stop(), got %v", stopErr)
	}
	if got := m.Epoch(); got != before {
		t.Fatalf("in-memory epoch diverged on failed Stop persistence: got %d, want %d", got, before)
	}
}
