//go:build linux

package jobs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdmissionDeniedErrorsAndResumeAdmission(t *testing.T) {
	t.Run("unclean shutdown descriptive error and resume_admission", func(t *testing.T) {
		root := t.TempDir()
		m, err := New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		// Simulate an unclean shutdown by leaving admission.open behind with no active jobs.
		guardPath := filepath.Join(root, storePath, admissionGuard)
		if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		reopened := manager(t, root, mockBuilder(root), Options{})
		_, err = reopened.Call(context.Background(), "job_start", map[string]any{"command": "true"})
		if err == nil {
			t.Fatal("expected job_start to fail while unclean")
		}
		msg := err.Error()
		for _, want := range []string{"unclean shutdown", "no active jobs remain", "resume_admission", "Control Center"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("unclean admission error missing %q: %s", want, msg)
			}
		}

		res := call(t, reopened, "job_control", map[string]any{"action": "resume_admission"})
		if res["ok"] != true || res["action"] != "resume_admission" {
			t.Fatalf("unexpected resume_admission response: %+v", res)
		}
		adm := res["admission"].(map[string]any)
		if adm["accepting"] != true || adm["unclean_shutdown"] != false {
			t.Fatalf("admission did not reopen after resume_admission: %+v", adm)
		}
		id := enqueue(t, reopened, "true")
		waitFor(t, reopened, id, completed)
	})

	t.Run("emergency stop descriptive error, owner isolation, and resume_admission", func(t *testing.T) {
		root := t.TempDir()
		m := manager(t, root, mockBuilder(root), Options{MaxRunning: 2})
		alice := WithOwner(context.Background(), "issuer:alice")
		bob := WithOwner(context.Background(), "issuer:bob")

		res, err := m.Call(alice, "job_start", map[string]any{"command": "sleep 30"})
		if err != nil {
			t.Fatal(err)
		}
		activeID := res.(map[string]any)["id"].(string)
		waitFor(t, m, activeID, running)

		if err := m.Stop(); err != nil {
			t.Fatal(err)
		}
		// Operator sees emergency stop message and recovery hint.
		_, err = m.Call(context.Background(), "job_start", map[string]any{"command": "true"})
		if err == nil {
			t.Fatal("expected job_start to fail after emergency stop")
		}
		if !strings.Contains(err.Error(), "emergency stop") || !strings.Contains(err.Error(), "resume_admission") {
			t.Fatalf("unexpected emergency stop error: %v", err)
		}
		// Cross-owner caller must not see Alice's job ID even if still active.
		_, bobErr := m.Call(bob, "job_start", map[string]any{"command": "true"})
		if bobErr == nil || strings.Contains(bobErr.Error(), activeID) {
			t.Fatalf("bob error leaked alice job ID or succeeded: %v", bobErr)
		}

		waitFor(t, m, activeID, killed)

		resumed := call(t, m, "job_control", map[string]any{"action": "resume_admission"})
		adm := resumed["admission"].(map[string]any)
		if adm["accepting"] != true || adm["emergency_stop"] != false {
			t.Fatalf("emergency stop did not clear via resume_admission: %+v", adm)
		}
		id := enqueue(t, m, "true")
		waitFor(t, m, id, completed)
	})

	t.Run("resume_admission rejects while active jobs remain", func(t *testing.T) {
		root := t.TempDir()
		m, err := New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		activeID := enqueue(t, m, "sleep 30")
		waitFor(t, m, activeID, running)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		guardPath := filepath.Join(root, storePath, admissionGuard)
		if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		reopened := manager(t, root, mockBuilder(root), Options{})
		waitFor(t, reopened, activeID, running)

		_, err = reopened.Call(context.Background(), "job_start", map[string]any{"command": "true"})
		if err == nil || !strings.Contains(err.Error(), activeID) {
			t.Fatalf("expected unclean error to mention active job %s, got: %v", activeID, err)
		}
		_, err = reopened.Call(context.Background(), "job_control", map[string]any{"action": "resume_admission"})
		if err == nil || !strings.Contains(err.Error(), activeID) {
			t.Fatalf("expected resume_admission to refuse while %s is active, got: %v", activeID, err)
		}
	})

	t.Run("closed manager error", func(t *testing.T) {
		root := t.TempDir()
		m, err := New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = m.Call(context.Background(), "job_start", map[string]any{"command": "true"})
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("expected closed error, got: %v", err)
		}
	})
}

func TestCompactJobReceipts(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), Options{})

	started := call(t, m, "job_start", map[string]any{"command": "echo hi"})
	for _, omitted := range []string{
		"owner", "task_id", "env_profile", "project_id", "dedupe_key", "priority",
		"error", "timeout_sec", "metric_regex", "artifact_paths", "checkpoint_paths",
		"artifacts", "checkpoints", "latest_metrics", "stop_reason", "observed_exit_code",
		"exit_code", "started_at", "finished_at",
	} {
		if _, exists := started[omitted]; exists {
			t.Fatalf("job_start receipt unexpectedly included empty field %q: %+v", omitted, started)
		}
	}

	id := started["id"].(string)
	waitFor(t, m, id, completed)
	inspected := call(t, m, "job_inspect", map[string]any{"job_id": id})
	for _, omitted := range []string{
		"owner", "task_id", "env_profile", "project_id", "dedupe_key", "priority",
		"error", "timeout_sec", "metric_regex", "artifact_paths", "checkpoint_paths",
		"artifacts", "checkpoints", "latest_metrics", "metrics", "metric_history",
		"stop_reason", "observed_exit_code", "log_truncated", "proc_stats",
	} {
		if _, exists := inspected[omitted]; exists {
			t.Fatalf("job_inspect receipt unexpectedly included empty field %q: %+v", omitted, inspected)
		}
	}
	if inspected["exit_code"] != 0 || inspected["tail"] != "hi" {
		t.Fatalf("expected populated exit_code and tail, got: %+v", inspected)
	}
}

func TestGB10UnifiedMemoryFallback(t *testing.T) {
	t.Run("synthetic meminfo fallback", func(t *testing.T) {
		gpus := []map[string]any{
			{
				"index":               int64(0),
				"name":                "NVIDIA GB10",
				"utilization_gpu_pct": int64(5),
				"memory_used_mb":      nil,
				"memory_total_mb":     nil,
				"temperature_c":       int64(42),
				"power_draw_w":        18.2,
			},
		}
		meminfo := []byte("MemTotal:       131072000 kB\nMemFree:        10000000 kB\nMemAvailable:   98304000 kB\n")
		applyUnifiedMemoryFallback(gpus, meminfo)
		if gpus[0]["memory_total_mb"] != int64(128000) || gpus[0]["memory_used_mb"] != int64(32000) || gpus[0]["unified_memory"] != true {
			t.Fatalf("unexpected unified memory fallback result: %+v", gpus[0])
		}
	})

	t.Run("parseGPU GB10 N/A triggers host /proc/meminfo fallback", func(t *testing.T) {
		devices, err := parseGPU([]byte("0, NVIDIA GB10, 5, [N/A], [N/A], 42, 18.2\n"))
		if err != nil || len(devices) != 1 {
			t.Fatalf("parseGPU failed on GB10 CSV: %+v %v", devices, err)
		}
		total, ok := devices[0]["memory_total_mb"].(int64)
		if !ok || total <= 0 {
			t.Fatalf("expected positive int64 memory_total_mb from /proc/meminfo, got: %+v", devices[0])
		}
		used, ok := devices[0]["memory_used_mb"].(int64)
		if !ok || used < 0 || used > total {
			t.Fatalf("expected valid int64 memory_used_mb from /proc/meminfo, got: %+v", devices[0])
		}
		if devices[0]["unified_memory"] != true {
			t.Fatalf("expected unified_memory=true, got: %+v", devices[0])
		}
	})

	t.Run("discrete GPU keeps nvidia-smi VRAM without unified_memory flag", func(t *testing.T) {
		devices, err := parseGPU([]byte("0, NVIDIA RTX 5070 Ti, 12, 1024, 16384, 55, 110.5\n"))
		if err != nil || len(devices) != 1 {
			t.Fatalf("parseGPU failed on discrete CSV: %+v %v", devices, err)
		}
		if devices[0]["memory_total_mb"] != int64(16384) || devices[0]["memory_used_mb"] != int64(1024) {
			t.Fatalf("discrete VRAM altered: %+v", devices[0])
		}
		if _, exists := devices[0]["unified_memory"]; exists {
			t.Fatalf("discrete GPU should not set unified_memory: %+v", devices[0])
		}
	})
}
