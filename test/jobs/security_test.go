//go:build linux

package jobs_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func testSecurityBuilder(root string) jobs.Builder {
	return func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		cmdStr, _ := args["command"].(string)
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr)
		cmd.Dir = root
		return cmd, nil
	}
}

func TestRemotePrincipalCannotResumeAdmissionAfterEmergencyStop(t *testing.T) {
	root := t.TempDir()

	// 1. Trigger durable Emergency Stop and close manager to simulate harness restart.
	m1, err := jobs.New(root, testSecurityBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := m1.Stop(); err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}
	if err := m1.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}

	// 2. Reopen manager on same workspace (durable emergency.stop persists).
	m2, err := jobs.New(root, testSecurityBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()

	remoteCtx := jobs.WithOwner(context.Background(), "link:remote-client")

	// Remote principal cannot start jobs while emergency stop is active.
	_, err = m2.Call(remoteCtx, "job_start", map[string]any{"command": "true"})
	if err == nil || !strings.Contains(err.Error(), "emergency stop") {
		t.Fatalf("expected remote job_start to fail with emergency stop, got: %v", err)
	}
	if strings.Contains(err.Error(), "resume_admission") {
		t.Fatalf("remote admission error should not instruct remote caller to call resume_admission: %v", err)
	}

	// Remote principal MUST be rejected from calling resume_admission.
	_, err = m2.Call(remoteCtx, "job_control", map[string]any{"action": "resume_admission"})
	if err == nil || !strings.Contains(err.Error(), "reserved for local operators") {
		t.Fatalf("expected remote resume_admission to be rejected, got: %v", err)
	}

	// Durable emergency.stop marker must still exist and admission must remain closed.
	stopMarker := filepath.Join(root, jobs.StoreRelPath, jobs.EmergencyStopFile)
	if _, statErr := os.Stat(stopMarker); statErr != nil {
		t.Fatalf("expected %s to remain present after rejected remote resume_admission: %v", stopMarker, statErr)
	}
	if _, err := m2.Call(remoteCtx, "job_start", map[string]any{"command": "true"}); err == nil {
		t.Fatal("expected remote job_start to remain blocked after rejected resume_admission")
	}

	// Local operator (owner == "") can still resume admission and clear emergency.stop.
	res, err := m2.Call(context.Background(), "job_control", map[string]any{"action": "resume_admission"})
	if err != nil {
		t.Fatalf("expected local operator resume_admission to succeed, got: %v", err)
	}
	rm := res.(map[string]any)
	adm := rm["admission"].(map[string]any)
	if adm["accepting"] != true || adm["emergency_stop"] != false {
		t.Fatalf("expected admission reopened by local operator, got: %+v", adm)
	}
	if _, statErr := os.Stat(stopMarker); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be cleared by local operator, stat err: %v", stopMarker, statErr)
	}
}

func TestRemotePrincipalCannotResumeAdmissionAfterUncleanShutdown(t *testing.T) {
	root := t.TempDir()

	m1, err := jobs.New(root, testSecurityBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate unclean shutdown by leaving admission.open behind.
	guardPath := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
	if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	m2, err := jobs.New(root, testSecurityBuilder(root))
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()

	remoteCtx := jobs.WithOwner(context.Background(), "link:remote-client")
	_, err = m2.Call(remoteCtx, "job_control", map[string]any{"action": "resume_admission"})
	if err == nil || !strings.Contains(err.Error(), "reserved for local operators") {
		t.Fatalf("expected remote resume_admission after unclean shutdown to be rejected, got: %v", err)
	}
}
