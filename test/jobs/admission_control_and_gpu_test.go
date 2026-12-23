//go:build linux

package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
	"github.com/LazyGreed/gemini-harness/internal/telemetry"
)

func TestAdmissionDeniedErrorsAndResumeAdmission(t *testing.T) {
	t.Run("unclean shutdown descriptive error and resume_admission", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		// Simulate an unclean shutdown by leaving admission.open behind with no active jobs.
		guardPath := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		reopened := manager(t, root, mockBuilder(root), jobs.Options{})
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
		waitFor(t, reopened, id, jobs.StatusCompleted)
	})

	t.Run("emergency stop descriptive error, owner isolation, and resume_admission", func(t *testing.T) {
		root := t.TempDir()
		m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 2})
		alice := jobs.WithOwner(context.Background(), "issuer:alice")
		bob := jobs.WithOwner(context.Background(), "issuer:bob")

		res, err := m.Call(alice, "job_start", map[string]any{"command": "sleep 30"})
		if err != nil {
			t.Fatal(err)
		}
		activeID := res.(map[string]any)["id"].(string)
		waitFor(t, m, activeID, jobs.StatusRunning)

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

		waitFor(t, m, activeID, jobs.StatusKilled)

		resumed := call(t, m, "job_control", map[string]any{"action": "resume_admission"})
		adm := resumed["admission"].(map[string]any)
		if adm["accepting"] != true || adm["emergency_stop"] != false {
			t.Fatalf("emergency stop did not clear via resume_admission: %+v", adm)
		}
		id := enqueue(t, m, "true")
		waitFor(t, m, id, jobs.StatusCompleted)
	})

	t.Run("resume_admission rejects while active jobs remain", func(t *testing.T) {
		root := t.TempDir()
		m, err := jobs.New(root, mockBuilder(root))
		if err != nil {
			t.Fatal(err)
		}
		activeID := enqueue(t, m, "sleep 30")
		waitFor(t, m, activeID, jobs.StatusRunning)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		guardPath := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
		if err := os.WriteFile(guardPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		reopened := manager(t, root, mockBuilder(root), jobs.Options{})
		waitFor(t, reopened, activeID, jobs.StatusRunning)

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
		m, err := jobs.New(root, mockBuilder(root))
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
	m := manager(t, root, mockBuilder(root), jobs.Options{})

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
	waitFor(t, m, id, jobs.StatusCompleted)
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

func TestUnifiedMemoryGPUFallback(t *testing.T) {
	t.Run("synthetic meminfo fallback", func(t *testing.T) {
		gpus := []telemetry.GPUDevice{
			{
				Index:             telemetry.IntValue(0),
				Name:              "Test Unified-Memory GPU",
				UtilizationGPUPct: telemetry.IntValue(5),
				TemperatureC:      telemetry.IntValue(42),
				PowerDrawW:        telemetry.FloatValue(18.2),
			},
		}
		meminfo := []byte("MemTotal:       131072000 kB\nMemFree:        10000000 kB\nMemAvailable:   98304000 kB\n")
		telemetry.ApplyUnifiedMemoryFallback(gpus, meminfo)
		if gpus[0].MemoryTotalMB.Any() != int64(128000) || gpus[0].MemoryUsedMB.Any() != int64(32000) || !gpus[0].UnifiedMemory {
			t.Fatalf("unexpected unified memory fallback result: %+v", gpus[0])
		}
	})

	t.Run("ParseGPU unified-memory N/A triggers host /proc/meminfo fallback", func(t *testing.T) {
		devices, err := telemetry.ParseGPU([]byte("0, Test Unified-Memory GPU, 5, [N/A], [N/A], 42, 18.2\n"))
		if err != nil || len(devices) != 1 {
			t.Fatalf("ParseGPU failed on unified-memory CSV: %+v %v", devices, err)
		}
		total, ok := devices[0].MemoryTotalMB.Any().(int64)
		if !ok || total <= 0 {
			t.Fatalf("expected positive int64 memory_total_mb from /proc/meminfo, got: %+v", devices[0])
		}
		used, ok := devices[0].MemoryUsedMB.Any().(int64)
		if !ok || used < 0 || used > total {
			t.Fatalf("expected valid int64 memory_used_mb from /proc/meminfo, got: %+v", devices[0])
		}
		if !devices[0].UnifiedMemory {
			t.Fatalf("expected unified_memory=true, got: %+v", devices[0])
		}
	})

	t.Run("discrete GPU keeps nvidia-smi VRAM without unified_memory flag", func(t *testing.T) {
		devices, err := telemetry.ParseGPU([]byte("0, Test Discrete GPU, 12, 1024, 16384, 55, 110.5\n"))
		if err != nil || len(devices) != 1 {
			t.Fatalf("ParseGPU failed on discrete CSV: %+v %v", devices, err)
		}
		if devices[0].MemoryTotalMB.Any() != int64(16384) || devices[0].MemoryUsedMB.Any() != int64(1024) {
			t.Fatalf("discrete VRAM altered: %+v", devices[0])
		}
		if _, exists := devices[0].Map()["unified_memory"]; exists {
			t.Fatalf("discrete GPU should not set unified_memory: %+v", devices[0])
		}
	})
}

func TestCompactJobInspectListMode(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 4, MaxQueued: 32})

	longPayload := strings.Repeat("x", 3000)
	// Start 24 short terminal jobs with multi-KB commands.
	terminalIDs := make([]string, 0, 24)
	for i := range 24 {
		cmd := fmt.Sprintf("true # job-%02d %s", i, longPayload)
		id := enqueue(t, m, cmd)
		terminalIDs = append(terminalIDs, id)
	}
	for _, id := range terminalIDs {
		waitFor(t, m, id, jobs.StatusCompleted)
	}

	active1 := enqueue(t, m, fmt.Sprintf("sleep 30 # active-1 %s", longPayload))
	waitFor(t, m, active1, jobs.StatusRunning)

	// Complete one more terminal job AFTER active1 so active1 is NOT the newest job in m.order.
	newestTerminal := enqueue(t, m, fmt.Sprintf("true # newest-terminal %s", longPayload))
	waitFor(t, m, newestTerminal, jobs.StatusCompleted)

	active2 := enqueue(t, m, fmt.Sprintf("sleep 30 # active-2 %s", longPayload))
	waitFor(t, m, active2, jobs.StatusRunning)

	// Default job_inspect({}) with 27 total jobs.
	listed := call(t, m, "job_inspect", map[string]any{})
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) >= 2500 {
		t.Fatalf("job_inspect({}) payload too large: %d bytes (want < 2500): %s", len(encoded), string(encoded))
	}
	jobsList := listed["jobs"].([]map[string]any)
	if len(jobsList) != 10 || listed["count"] != 10 {
		t.Fatalf("expected default list cap of 10 jobs, got len=%d count=%v", len(jobsList), listed["count"])
	}
	if listed["total"] != 27 {
		t.Fatalf("expected total=27, got %v", listed["total"])
	}
	// Active jobs must appear first (even though newestTerminal was created after active1).
	if jobsList[0]["id"] != active2 || jobsList[1]["id"] != active1 {
		t.Fatalf("expected active jobs first [%s, %s], got [%v, %v]", active2, active1, jobsList[0]["id"], jobsList[1]["id"])
	}
	if jobsList[2]["id"] != newestTerminal {
		t.Fatalf("expected newest terminal job third (%s), got %v", newestTerminal, jobsList[2]["id"])
	}
	// Command must be omitted by default in list mode.
	for i, item := range jobsList {
		if _, exists := item["command"]; exists {
			t.Fatalf("job_inspect({}) item %d unexpectedly included command", i)
		}
	}

	// Explicit limit and include_command=true truncates long commands to <= 240 chars.
	withCmd := call(t, m, "job_inspect", map[string]any{"limit": 15, "include_command": true})
	withCmdJobs := withCmd["jobs"].([]map[string]any)
	if len(withCmdJobs) != 15 || withCmd["count"] != 15 {
		t.Fatalf("expected limit=15 jobs, got len=%d count=%v", len(withCmdJobs), withCmd["count"])
	}
	for i, item := range withCmdJobs {
		cmd, ok := item["command"].(string)
		if !ok || cmd == "" {
			t.Fatalf("item %d missing command when include_command=true: %+v", i, item)
		}
		if len([]rune(cmd)) > 240 || !strings.HasSuffix(cmd, "...") {
			t.Fatalf("item %d command not truncated to <=240 chars: len=%d", i, len([]rune(cmd)))
		}
	}

	// Single-job inspect keeps full command intact.
	single := call(t, m, "job_inspect", map[string]any{"job_id": newestTerminal})
	if singleCmd, _ := single["command"].(string); !strings.Contains(singleCmd, longPayload) {
		t.Fatalf("single-job inspect truncated command: len=%d", len(singleCmd))
	}
}

func TestJobQueueFullBackpressureError(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 1, MaxQueued: 2})

	active := enqueue(t, m, "sleep 30")
	waitFor(t, m, active, jobs.StatusRunning)

	_ = enqueue(t, m, "sleep 30")
	_ = enqueue(t, m, "sleep 30")

	_, err := m.Call(context.Background(), "job_start", map[string]any{"command": "true"})
	if err == nil {
		t.Fatal("expected queue_full error when queue is saturated")
	}
	msg := err.Error()
	for _, want := range []string{"queue_full:", "active=1", "queued=2", "max_queued=2"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("queue saturation error missing %q: %s", want, msg)
		}
	}
}

func TestJobStartAllowGPUDefaultParallelVsSerialized(t *testing.T) {
	t.Run("omitted allow_gpu defaults false and runs concurrently", func(t *testing.T) {
		root := t.TempDir()
		m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 2, AllowGPU: true, MaxGPU: 1})

		j1View := call(t, m, "job_start", map[string]any{"command": "sleep 30"})
		j1 := j1View["id"].(string)
		if j1View["allow_gpu"] != false {
			t.Fatalf("expected omitted allow_gpu to default false on job 1: %+v", j1View)
		}
		if _, blocked := j1View["blocked_by"]; blocked {
			t.Fatalf("unexpected blocked_by on first CPU job: %+v", j1View)
		}
		waitFor(t, m, j1, jobs.StatusRunning)

		j2View := call(t, m, "job_start", map[string]any{"command": "sleep 30"})
		j2 := j2View["id"].(string)
		if j2View["allow_gpu"] != false {
			t.Fatalf("expected omitted allow_gpu to default false on job 2: %+v", j2View)
		}
		if _, blocked := j2View["blocked_by"]; blocked {
			t.Fatalf("second CPU job should run in parallel without blocked_by: %+v", j2View)
		}
		waitFor(t, m, j2, jobs.StatusRunning)

		for _, id := range []string{j1, j2} {
			inspected := call(t, m, "job_inspect", map[string]any{"job_id": id})
			if inspected["status"] != string(jobs.StatusRunning) {
				t.Fatalf("expected job %s running concurrently, got %+v", id, inspected)
			}
			if _, blocked := inspected["blocked_by"]; blocked {
				t.Fatalf("expected no blocked_by on concurrent CPU job %s: %+v", id, inspected)
			}
		}

		call(t, m, "job_stop", map[string]any{"job_id": j1})
		call(t, m, "job_stop", map[string]any{"job_id": j2})
	})

	t.Run("allow_gpu true serializes with blocked_by on second job", func(t *testing.T) {
		root := t.TempDir()
		m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 2, AllowGPU: true, MaxGPU: 1})

		gpu1View := call(t, m, "job_start", map[string]any{"command": "sleep 30", "allow_gpu": true})
		gpu1 := gpu1View["id"].(string)
		if gpu1View["allow_gpu"] != true {
			t.Fatalf("expected allow_gpu=true on gpu1: %+v", gpu1View)
		}
		if _, blocked := gpu1View["blocked_by"]; blocked {
			t.Fatalf("unexpected blocked_by on first GPU job: %+v", gpu1View)
		}
		waitFor(t, m, gpu1, jobs.StatusRunning)

		gpu2View := call(t, m, "job_start", map[string]any{"command": "sleep 30", "allow_gpu": true})
		gpu2 := gpu2View["id"].(string)
		if gpu2View["allow_gpu"] != true {
			t.Fatalf("expected allow_gpu=true on gpu2: %+v", gpu2View)
		}
		if gpu2View["status"] != string(jobs.StatusQueued) || gpu2View["blocked_by"] != gpu1 {
			t.Fatalf("expected second GPU job queued and blocked_by %s, got: %+v", gpu1, gpu2View)
		}

		inspected := call(t, m, "job_inspect", map[string]any{"job_id": gpu2})
		if inspected["status"] != string(jobs.StatusQueued) || inspected["blocked_by"] != gpu1 {
			t.Fatalf("expected job_inspect blocked_by=%s on second GPU job, got: %+v", gpu1, inspected)
		}

		call(t, m, "job_stop", map[string]any{"job_id": gpu2})
		call(t, m, "job_stop", map[string]any{"job_id": gpu1})
	})
}
