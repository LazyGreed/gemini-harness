//go:build linux

package jobs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestCheckIdleSpecificErrors(t *testing.T) {
	t.Run("closed manager", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		err = m.CheckIdle()
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("expected closed CheckIdle error, got: %v", err)
		}
	})

	t.Run("unclean shutdown and local recovery", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		guardPath := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if _, statErr := os.Stat(guardPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected clean Close to remove %s, stat err: %v", guardPath, statErr)
		}
		// Simulate unclean shutdown by recreating admission.open.
		if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		reopened := manager(t, root, mockBuilder(root), jobs.Options{})
		err = reopened.CheckIdle()
		if err == nil {
			t.Fatal("expected CheckIdle error after unclean shutdown")
		}
		msg := err.Error()
		for _, want := range []string{"unclean shutdown", "local operator", "Control Center"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("unclean CheckIdle error missing %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, "resume_admission") {
			t.Fatalf("CheckIdle error must not instruct potentially remote callers to invoke resume_admission: %s", msg)
		}

		// Local operator resumes admission; CheckIdle should succeed again.
		call(t, reopened, "job_control", map[string]any{"action": "resume_admission"})
		if err := reopened.CheckIdle(); err != nil {
			t.Fatalf("expected CheckIdle to succeed after local resume_admission, got: %v", err)
		}
	})

	t.Run("emergency stop error", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })

		marker := filepath.Join(root, jobs.StoreRelPath, jobs.EmergencyStopFile)
		if err := os.Mkdir(marker, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(marker) })

		if err := m.Stop(); err == nil {
			t.Fatal("expected Stop() to fail when emergency.stop is a directory")
		}
		err = m.CheckIdle()
		if err == nil {
			t.Fatal("expected CheckIdle error after emergency stop failure")
		}
		msg := err.Error()
		for _, want := range []string{"emergency stop error", "local operator", "Control Center"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("stopErr CheckIdle error missing %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, root) || strings.Contains(msg, "resume_admission") {
			t.Fatalf("stopErr CheckIdle error leaked internal detail or resume_admission: %s", msg)
		}
	})

	t.Run("persistence save error", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			m.SetSyncDirHook(nil)
			_ = m.Close()
		})

		injected := errors.New("injected disk sync failure on " + root)
		m.SetSyncDirHook(func(func() error) error { return injected })
		if _, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"}); err == nil {
			t.Fatal("expected job_start to fail on injected syncDir error")
		}
		m.SetSyncDirHook(nil)

		err = m.CheckIdle()
		if err == nil {
			t.Fatal("expected CheckIdle error after persistence failure")
		}
		msg := err.Error()
		for _, want := range []string{"persistence error", "local operator", "Control Center"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("saveErr CheckIdle error missing %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, root) || strings.Contains(msg, "injected disk sync") || strings.Contains(msg, "resume_admission") {
			t.Fatalf("saveErr CheckIdle error leaked internal detail or resume_admission: %s", msg)
		}
	})

	t.Run("active job preserves existing error", func(t *testing.T) {
		root := t.TempDir()
		m := manager(t, root, mockBuilder(root), jobs.Options{})
		id := enqueue(t, m, "sleep 30")
		waitFor(t, m, id, jobs.StatusRunning)

		err := m.CheckIdle()
		if err == nil || err.Error() != "workspace has queued or active jobs; retry when they finish" {
			t.Fatalf("unexpected active job CheckIdle error: %v", err)
		}
		if strings.Contains(err.Error(), id) {
			t.Fatalf("CheckIdle leaked active job ID %s: %v", id, err)
		}
		call(t, m, "job_control", map[string]any{"job_id": id, "action": "kill"})
		waitFor(t, m, id, jobs.StatusKilled)
		if err := m.CheckIdle(); err != nil {
			t.Fatalf("expected CheckIdle to succeed after active job stopped, got: %v", err)
		}
	})
}

func TestRemoteReadOnlyAdmissionDiagnostics(t *testing.T) {
	t.Run("healthy and unclean shutdown visibility", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		remoteCtx := jobs.WithOwner(context.Background(), "issuer:remote-alice")

		raw, err := m.Call(remoteCtx, "job_inspect", map[string]any{"tail_lines": 0})
		if err != nil {
			t.Fatalf("remote job_inspect failed: %v", err)
		}
		adm, ok := raw.(map[string]any)["admission"].(map[string]any)
		if !ok {
			t.Fatalf("expected read-only admission block in remote job_inspect, got: %+v", raw)
		}
		if adm["accepting"] != true || adm["emergency_stop"] != false || adm["unclean_shutdown"] != false || adm["local_recovery_required"] != false {
			t.Fatalf("unexpected healthy remote admission: %+v", adm)
		}
		if _, leaked := adm["error"]; leaked {
			t.Fatalf("remote admission must not expose raw error field: %+v", adm)
		}
		if _, leaked := adm["persistence_error"]; leaked {
			t.Fatalf("remote admission must not expose raw persistence_error field: %+v", adm)
		}

		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		// Simulate unclean shutdown.
		guardPath := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		reopened := manager(t, root, mockBuilder(root), jobs.Options{})
		raw, err = reopened.Call(remoteCtx, "job_inspect", map[string]any{"tail_lines": 0})
		if err != nil {
			t.Fatalf("remote job_inspect after unclean shutdown failed: %v", err)
		}
		adm = raw.(map[string]any)["admission"].(map[string]any)
		if adm["accepting"] != false || adm["unclean_shutdown"] != true || adm["local_recovery_required"] != true {
			t.Fatalf("unexpected unclean remote admission: %+v", adm)
		}
		// Remote caller must still be rejected from resume_admission.
		if _, err := reopened.Call(remoteCtx, "job_control", map[string]any{"action": "resume_admission"}); err == nil || !strings.Contains(err.Error(), "reserved for local operators") {
			t.Fatalf("expected remote resume_admission rejection, got: %v", err)
		}
	})

	t.Run("emergency stop and stop error do not leak internal errors to remote", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })

		marker := filepath.Join(root, jobs.StoreRelPath, jobs.EmergencyStopFile)
		if err := os.Mkdir(marker, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(marker) })

		if err := m.Stop(); err == nil {
			t.Fatal("expected Stop() to fail when emergency.stop is a directory")
		}

		remoteCtx := jobs.WithOwner(context.Background(), "issuer:remote-bob")
		raw, err := m.Call(remoteCtx, "job_inspect", map[string]any{"tail_lines": 0})
		if err != nil {
			t.Fatalf("remote job_inspect failed: %v", err)
		}
		adm := raw.(map[string]any)["admission"].(map[string]any)
		if adm["accepting"] != false || adm["emergency_stop"] != true || adm["has_stop_error"] != true || adm["local_recovery_required"] != true {
			t.Fatalf("unexpected remote admission during stop error: %+v", adm)
		}
		if _, leaked := adm["error"]; leaked {
			t.Fatalf("remote admission leaked raw error string: %+v", adm)
		}
		if _, leaked := adm["persistence_error"]; leaked {
			t.Fatalf("remote admission leaked raw persistence_error string: %+v", adm)
		}

		// Local operator still sees the full error diagnostic.
		localRaw := call(t, m, "job_inspect", map[string]any{"tail_lines": 0})
		localAdm := localRaw["admission"].(map[string]any)
		if localAdm["error"] == "" {
			t.Fatalf("expected local operator admission to include error detail, got: %+v", localAdm)
		}

		// Remote caller still cannot invoke resume_admission.
		if _, err := m.Call(remoteCtx, "job_control", map[string]any{"action": "resume_admission"}); err == nil || !strings.Contains(err.Error(), "reserved for local operators") {
			t.Fatalf("expected remote resume_admission rejection, got: %v", err)
		}
	})
}
