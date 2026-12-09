package locks_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/locks"
)

func TestAdvisoryLocksLifecycleAndConflict(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	m, err := locks.NewWithClock(root, clock)
	if err != nil {
		t.Fatalf("NewWithClock: %v", err)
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
	m2, err := locks.NewWithClock(root, clock)
	if err != nil {
		t.Fatalf("reload NewWithClock: %v", err)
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
	m, err := locks.New(root)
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
	m, err := locks.New(root)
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
	if got := res.(map[string]any); got["ok"] != false || got["conflict"] != true {
		t.Fatalf("expected conflict on empty-holder renew, got %+v", got)
	}

	res, err = m.Call(ctx, "resource_lock", map[string]any{
		"action":   "release",
		"resource": "gpu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(map[string]any); got["ok"] != false || got["conflict"] != true {
		t.Fatalf("expected conflict on empty-holder release, got %+v", got)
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

func TestRenewValidationAndPruneSaveError(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m, err := locks.NewWithClock(root, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "acquire",
		"resource": "gpu",
		"holder":   "agent-a",
		"ttl_sec":  60,
	}); err != nil {
		t.Fatal(err)
	}

	// Renew must validate holder > 128 bytes and note > 256 bytes instead of ignoring/dropping.
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "renew",
		"resource": "gpu",
		"holder":   strings.Repeat("h", 129),
	}); err == nil || !strings.Contains(err.Error(), "holder exceeds") {
		t.Fatalf("expected holder length error on renew, got %v", err)
	}
	if _, err := m.Call(ctx, "resource_lock", map[string]any{
		"action":   "renew",
		"resource": "gpu",
		"holder":   "agent-a",
		"note":     strings.Repeat("n", 257),
	}); err == nil || !strings.Contains(err.Error(), "note exceeds") {
		t.Fatalf("expected note length error on renew, got %v", err)
	}

	// Expire lease and remove store directory so prune save fails and surfaces error.
	now = now.Add(61 * time.Second)
	storeDir := filepath.Dir(m.StorePath())
	if err := os.RemoveAll(storeDir); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Call(ctx, "resource_lock", map[string]any{"action": "list"}); err == nil {
		t.Fatal("expected list to surface prune save error")
	}
}

func TestSaveLockedErrorRollsBackInMemoryLeases(t *testing.T) {
	root := t.TempDir()
	m, err := locks.New(root)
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

	// Remove the locks directory so saveLocked fails on atomic write.
	storeDir := filepath.Dir(m.StorePath())
	backupDir := storeDir + ".bak"
	if err := os.Rename(storeDir, backupDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(backupDir, storeDir) }()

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
}
