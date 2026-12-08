package locks

import (
	"context"
	"testing"
	"time"
)

func TestAdvisoryLocksLifecycleAndConflict(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	ctx := context.Background()

	// Acquire GPU lock.
	res, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "GPU",
		"holder":   "bench-agent",
		"ttl_sec":  300,
		"note":     "qwen4 sweep on :8091",
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	got := res.(map[string]any)
	if got["ok"] != true || got["acquired"] != true || got["renewed"] != false {
		t.Fatalf("unexpected acquire result: %+v", got)
	}

	// Conflicting acquire by another holder returns conflict (not error).
	res, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "gpu",
		"holder":   "other-agent",
	})
	if err != nil {
		t.Fatalf("conflict acquire returned error: %v", err)
	}
	got = res.(map[string]any)
	if got["ok"] != false || got["conflict"] != true || got["acquired"] != false {
		t.Fatalf("expected conflict response: %+v", got)
	}

	// Idempotent re-acquire by same holder renews lease.
	now = now.Add(60 * time.Second)
	res, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "gpu",
		"holder":   "bench-agent",
		"ttl_sec":  600,
	})
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	got = res.(map[string]any)
	if got["ok"] != true || got["renewed"] != true {
		t.Fatalf("expected renewed=true: %+v", got)
	}

	// Status reports locked.
	res, err = m.Call(ctx, "resource_lock", map[string]any{"action": "status", "resource": "gpu"})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if res.(map[string]any)["locked"] != true {
		t.Fatalf("expected locked=true: %+v", res)
	}

	// Persistence across reload.
	m2, err := New(root)
	if err != nil {
		t.Fatalf("reload New: %v", err)
	}
	m2.now = func() time.Time { return now }
	if len(m2.ActiveLeases()) != 1 {
		t.Fatalf("expected 1 persisted lease, got %d", len(m2.ActiveLeases()))
	}

	// Non-holder release is rejected without force.
	res, err = m2.Call(ctx, "resource_lock", map[string]any{
		"action":   "release",
		"resource": "gpu",
		"holder":   "other-agent",
	})
	if err != nil {
		t.Fatalf("wrong-holder release error: %v", err)
	}
	if res.(map[string]any)["conflict"] != true || res.(map[string]any)["released"] != false {
		t.Fatalf("expected release conflict: %+v", res)
	}

	// Expiry auto-prunes lease.
	now = now.Add(601 * time.Second)
	if len(m2.ActiveLeases()) != 0 {
		t.Fatalf("expected expired lease to be pruned, got %+v", m2.ActiveLeases())
	}
}

func TestAdvisoryLockAutoReleaseOnDeadJob(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	alive := true
	m.SetJobActiveChecker(func(jobID string) bool {
		return jobID == "job-123" && alive
	})
	ctx := context.Background()

	_, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":       "acquire",
		"resource":     "git",
		"holder":       "sweep",
		"owner_job_id": "job-123",
		"ttl_sec":      3600,
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if len(m.ActiveLeases()) != 1 {
		t.Fatalf("expected active lease while job alive")
	}

	// Once job completes, lease is automatically pruned.
	alive = false
	if len(m.ActiveLeases()) != 0 {
		t.Fatalf("expected lease auto-pruned when owner job ended")
	}
}
