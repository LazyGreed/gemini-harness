package locks

import (
	"context"
	"testing"
	"time"
)

func TestAdvisoryLocksLifecycleAndConflict(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	m, err := newWithClock(root, clock)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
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
	m2, err := newWithClock(root, clock)
	if err != nil {
		t.Fatalf("reload New: %v", err)
	}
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

func TestEmptyHolderCannotBypassRenewOrRelease(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Acquire with explicit holder.
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "gpu",
		"holder":   "agent-a",
	}); err != nil {
		t.Fatal(err)
	}

	// Empty holder must NOT bypass ownership on renew or release without force.
	res, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "renew",
		"resource": "gpu",
		"ttl_sec":  900,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["ok"] != false || m["conflict"] != true {
		t.Fatalf("expected conflict on empty-holder renew, got %+v", m)
	}

	res, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":   "release",
		"resource": "gpu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["ok"] != false || m["conflict"] != true {
		t.Fatalf("expected conflict on empty-holder release, got %+v", m)
	}

	// Default holder acquire can still renew and release with empty holder.
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "build",
	}); err != nil {
		t.Fatal(err)
	}
	res, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":   "renew",
		"resource": "build",
	})
	if err != nil || res.(map[string]any)["ok"] != true {
		t.Fatalf("default holder renew failed: %+v %v", res, err)
	}
	res, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":   "release",
		"resource": "build",
	})
	if err != nil || res.(map[string]any)["released"] != true {
		t.Fatalf("default holder release failed: %+v %v", res, err)
	}
}

func TestSaveLockedErrorRollsBackInMemoryLeases(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "gpu",
		"holder":   "agent-a",
		"ttl_sec":  300,
	}); err != nil {
		t.Fatal(err)
	}

	// Point storeFile to a non-existent directory path so saveLocked fails.
	origStore := m.storeFile
	m.storeFile = root + "/no-such-dir/leases.json"

	// Failed acquire must roll back new lease.
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "git",
		"holder":   "agent-b",
	}); err == nil {
		t.Fatal("expected acquire save error")
	}
	if len(m.ActiveLeases()) != 1 || m.ActiveLeases()[0].Resource != "gpu" {
		t.Fatalf("acquire rollback failed, leases=%+v", m.ActiveLeases())
	}

	// Failed renew must roll back TTL.
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "renew",
		"resource": "gpu",
		"holder":   "agent-a",
		"ttl_sec":  900,
	}); err == nil {
		t.Fatal("expected renew save error")
	}
	if got := m.ActiveLeases()[0].TTLSec; got != 300 {
		t.Fatalf("renew rollback failed, TTLSec=%d want 300", got)
	}

	// Failed release must roll back deletion.
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "release",
		"resource": "gpu",
		"holder":   "agent-a",
	}); err == nil {
		t.Fatal("expected release save error")
	}
	if len(m.ActiveLeases()) != 1 || m.ActiveLeases()[0].Resource != "gpu" {
		t.Fatalf("release rollback failed, leases=%+v", m.ActiveLeases())
	}
	m.storeFile = origStore
}
