//go:build linux

package jobs_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestAutoResumeUncleanShutdown(t *testing.T) {
	t.Run("opt-in clears unclean pause when zero active jobs remain", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		id := enqueue(t, m, "echo done")
		waitFor(t, m, id, jobs.StatusCompleted)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}

		// Simulate unclean shutdown by recreating admission.open.
		guard := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if err := os.WriteFile(guard, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		recovered := manager(t, root, mockBuilder(root), jobs.Options{AutoResumeUnclean: true})
		if !recovered.UncleanAutoRecovered() {
			t.Fatal("expected UncleanAutoRecovered() == true")
		}
		adm := call(t, recovered, "job_inspect", nil)["admission"].(map[string]any)
		if adm["accepting"] != true || adm["unclean_shutdown"] != false || adm["unclean_auto_recovered"] != true {
			t.Fatalf("expected auto-recovered admission, got %+v", adm)
		}
		// Remote job_start should now succeed without operator intervention.
		res, err := recovered.Call(jobs.WithOwner(context.Background(), "remote-user"), "job_start", map[string]any{"command": "echo ok"})
		if err != nil {
			t.Fatalf("expected remote job_start to succeed after auto-resume, got: %v", err)
		}
		newID := res.(map[string]any)["job_id"].(string)
		waitFor(t, recovered, newID, jobs.StatusCompleted)
	})

	t.Run("opt-in stays paused when active job survives", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		id := enqueue(t, m, "sleep 30")
		waitFor(t, m, id, jobs.StatusRunning)
		// Leave admission.open behind by writing it after Close or simulating crash.
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		guard := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if err := os.WriteFile(guard, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		adopted := manager(t, root, mockBuilder(root), jobs.Options{AutoResumeUnclean: true})
		t.Cleanup(func() {
			_ = adopted.Stop()
		})
		if adopted.UncleanAutoRecovered() {
			t.Fatal("expected UncleanAutoRecovered() == false while active job remains")
		}
		adm := call(t, adopted, "job_inspect", nil)["admission"].(map[string]any)
		if adm["accepting"] != false || adm["unclean_shutdown"] != true {
			t.Fatalf("expected admission to stay paused with active job, got %+v", adm)
		}
	})

	t.Run("opt-in never clears emergency stop", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}

		restarted := manager(t, root, mockBuilder(root), jobs.Options{AutoResumeUnclean: true})
		if restarted.UncleanAutoRecovered() {
			t.Fatal("expected UncleanAutoRecovered() == false for emergency stop")
		}
		adm := call(t, restarted, "job_inspect", nil)["admission"].(map[string]any)
		if adm["accepting"] != false || adm["emergency_stop"] != true {
			t.Fatalf("expected emergency_stop to stay latched, got %+v", adm)
		}
	})

	t.Run("default false remains fail-closed", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		guard := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if err := os.WriteFile(guard, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := manager(t, root, mockBuilder(root), jobs.Options{})
		if restarted.UncleanAutoRecovered() {
			t.Fatal("expected UncleanAutoRecovered() == false by default")
		}
		adm := call(t, restarted, "job_inspect", nil)["admission"].(map[string]any)
		if adm["accepting"] != false || adm["unclean_shutdown"] != true {
			t.Fatalf("expected fail-closed unclean_shutdown by default, got %+v", adm)
		}
	})
}
