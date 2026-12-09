package idempotency

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultsAndKey(t *testing.T) {
	s := New(0, 0)
	if s.maxEntries != DefaultMaxEntries || s.ttl != DefaultTTL {
		t.Fatalf("unexpected defaults: maxEntries=%d ttl=%v", s.maxEntries, s.ttl)
	}
	if got := Key("alice", "job_start", ""); got != "" {
		t.Fatalf("expected empty key for empty idempotencyKey, got %q", got)
	}
	k1 := Key("alice", "job_start", "k1")
	k2 := Key("bob", "job_start", "k1")
	k3 := Key("alice", "file_write", "k1")
	k4 := Key("alice\x00job_start", "k1", "x")
	k5 := Key("alice", "job_start\x00k1", "x")
	if k1 == k2 || k1 == k3 || k4 == k5 {
		t.Fatalf("key collision detected: %q %q %q %q %q", k1, k2, k3, k4, k5)
	}
}

func TestEmptyKeyBypassesCache(t *testing.T) {
	s := New(16, time.Minute)
	var runs atomic.Int32
	for i := 0; i < 3; i++ {
		res, replayed, err := s.Execute(context.Background(), "", func() (any, error) {
			return runs.Add(1), nil
		})
		if err != nil || replayed || res.(int32) != int32(i+1) {
			t.Fatalf("call %d: res=%v replayed=%v err=%v", i, res, replayed, err)
		}
	}
	if s.Len() != 0 {
		t.Fatalf("expected 0 cached entries, got %d", s.Len())
	}
}

func TestReplayCachesSuccess(t *testing.T) {
	s := New(16, time.Minute)
	key := Key("alice", "file_write", "req-1")
	var runs atomic.Int32

	res1, rep1, err1 := s.Execute(context.Background(), key, func() (any, error) {
		runs.Add(1)
		return map[string]any{"ok": true, "n": 42}, nil
	})
	if err1 != nil || rep1 {
		t.Fatalf("first call failed: res=%v rep=%v err=%v", res1, rep1, err1)
	}

	res2, rep2, err2 := s.Execute(context.Background(), key, func() (any, error) {
		runs.Add(1)
		return map[string]any{"ok": false}, nil
	})
	if err2 != nil || !rep2 {
		t.Fatalf("second call should replay: res=%v rep=%v err=%v", res2, rep2, err2)
	}
	if res2.(map[string]any)["n"] != 42 {
		t.Fatalf("unexpected replayed payload: %+v", res2)
	}
	if runs.Load() != 1 {
		t.Fatalf("expected fn to run once, ran %d times", runs.Load())
	}
}

func TestInFlightCoalescingAndContextCancel(t *testing.T) {
	s := New(16, time.Minute)
	key := Key("alice", "job_start", "inflight-1")

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	const waiters = 8
	var wg sync.WaitGroup
	results := make([]any, waiters)
	replayed := make([]bool, waiters)
	errs := make([]error, waiters)

	// Leader
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], replayed[0], errs[0] = s.Execute(context.Background(), key, func() (any, error) {
			runs.Add(1)
			close(started)
			<-release
			return "created-once", nil
		})
	}()

	<-started

	// One waiter cancels its context before leader finishes.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan error, 1)
	go func() {
		_, rep, err := s.Execute(cancelCtx, key, func() (any, error) {
			runs.Add(1)
			return "should-not-run", nil
		})
		if rep {
			cancelDone <- errors.New("canceled waiter reported replayed=true")
			return
		}
		cancelDone <- err
	}()

	// Remaining waiters wait for leader completion.
	for i := 1; i < waiters; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], replayed[i], errs[i] = s.Execute(context.Background(), key, func() (any, error) {
				runs.Add(1)
				return "duplicate", nil
			})
		}()
	}

	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for canceled waiter, got %v", err)
	}

	close(release)
	wg.Wait()

	if runs.Load() != 1 {
		t.Fatalf("expected fn to execute exactly once, ran %d times", runs.Load())
	}
	if errs[0] != nil || replayed[0] || results[0] != "created-once" {
		t.Fatalf("unexpected leader result: res=%v rep=%v err=%v", results[0], replayed[0], errs[0])
	}
	for i := 1; i < waiters; i++ {
		if errs[i] != nil || !replayed[i] || results[i] != "created-once" {
			t.Fatalf("waiter %d mismatch: res=%v rep=%v err=%v", i, results[i], replayed[i], errs[i])
		}
	}
}

func TestErrorsAreNotCached(t *testing.T) {
	s := New(16, time.Minute)
	key := Key("alice", "file_write", "err-1")
	wantErr := errors.New("transient failure")
	var runs atomic.Int32

	_, rep1, err1 := s.Execute(context.Background(), key, func() (any, error) {
		runs.Add(1)
		return nil, wantErr
	})
	if !errors.Is(err1, wantErr) || rep1 {
		t.Fatalf("first call: rep=%v err=%v", rep1, err1)
	}
	if s.Len() != 0 {
		t.Fatalf("failed call should not be cached, len=%d", s.Len())
	}

	res2, rep2, err2 := s.Execute(context.Background(), key, func() (any, error) {
		runs.Add(1)
		return "recovered", nil
	})
	if err2 != nil || rep2 || res2 != "recovered" {
		t.Fatalf("retry after error should run fresh: res=%v rep=%v err=%v", res2, rep2, err2)
	}
	if runs.Load() != 2 {
		t.Fatalf("expected 2 executions, got %d", runs.Load())
	}
}

func TestTTLExpiry(t *testing.T) {
	s := New(16, 10*time.Second)
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	key := Key("alice", "file_edit", "ttl-1")
	var runs atomic.Int32

	res1, rep1, err1 := s.Execute(context.Background(), key, func() (any, error) {
		return fmt.Sprintf("v%d", runs.Add(1)), nil
	})
	if err1 != nil || rep1 || res1 != "v1" {
		t.Fatalf("first call: res=%v rep=%v err=%v", res1, rep1, err1)
	}

	advance(9 * time.Second)
	res2, rep2, err2 := s.Execute(context.Background(), key, func() (any, error) {
		return fmt.Sprintf("v%d", runs.Add(1)), nil
	})
	if err2 != nil || !rep2 || res2 != "v1" {
		t.Fatalf("before TTL should replay: res=%v rep=%v err=%v", res2, rep2, err2)
	}

	advance(1 * time.Second)
	res3, rep3, err3 := s.Execute(context.Background(), key, func() (any, error) {
		return fmt.Sprintf("v%d", runs.Add(1)), nil
	})
	if err3 != nil || rep3 || res3 != "v2" {
		t.Fatalf("after TTL should re-execute: res=%v rep=%v err=%v", res3, rep3, err3)
	}
	if runs.Load() != 2 {
		t.Fatalf("expected 2 runs across TTL expiry, got %d", runs.Load())
	}
}

func TestLRUEviction(t *testing.T) {
	s := New(3, time.Minute)
	run := func(id, val string) (any, bool) {
		t.Helper()
		res, rep, err := s.Execute(context.Background(), Key("alice", "act", id), func() (any, error) {
			return val, nil
		})
		if err != nil {
			t.Fatalf("Execute(%s): %v", id, err)
		}
		return res, rep
	}

	run("k1", "v1")
	run("k2", "v2")
	run("k3", "v3")

	// Touch k1 so k2 becomes least recently used.
	if res, rep := run("k1", "unused"); !rep || res != "v1" {
		t.Fatalf("expected k1 replay, got res=%v rep=%v", res, rep)
	}

	// Inserting k4 should evict k2.
	run("k4", "v4")
	if s.Len() != 3 {
		t.Fatalf("expected len=3, got %d", s.Len())
	}

	if res, rep := run("k1", "unused"); !rep || res != "v1" {
		t.Fatalf("k1 should remain cached: res=%v rep=%v", res, rep)
	}
	if res, rep := run("k3", "unused"); !rep || res != "v3" {
		t.Fatalf("k3 should remain cached: res=%v rep=%v", res, rep)
	}
	if res, rep := run("k4", "unused"); !rep || res != "v4" {
		t.Fatalf("k4 should remain cached: res=%v rep=%v", res, rep)
	}
	// k2 was evicted, so it must execute fresh.
	if res, rep := run("k2", "v2-fresh"); rep || res != "v2-fresh" {
		t.Fatalf("k2 should have been evicted: res=%v rep=%v", res, rep)
	}
}

func TestPersistentWALReplayExpiryAndCompaction(t *testing.T) {
	walPath := filepath.Join(t.TempDir(), "sub", "idempotency.jsonl")

	s1, err := NewPersistent(walPath, 3, 10*time.Second)
	if err != nil {
		t.Fatalf("NewPersistent(s1): %v", err)
	}

	// Insert an entry that will expire before replay, and one that stays valid.
	expiredKey := Key("alice", "file_write", "expired-1")
	liveKey := Key("alice", "file_write", "live-1")

	now := time.Now().UTC()
	s1.now = func() time.Time { return now.Add(-20 * time.Second) }
	if _, rep, err := s1.Execute(context.Background(), expiredKey, func() (any, error) {
		return map[string]any{"v": "old"}, nil
	}); err != nil || rep {
		t.Fatalf("expiredKey insert failed: rep=%v err=%v", rep, err)
	}

	s1.now = func() time.Time { return now }
	if _, rep, err := s1.Execute(context.Background(), liveKey, func() (any, error) {
		return map[string]any{"v": "fresh"}, nil
	}); err != nil || rep {
		t.Fatalf("liveKey insert failed: rep=%v err=%v", rep, err)
	}

	// Check WAL file permissions are 0600.
	info, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("stat wal: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected WAL mode 0600, got %o", info.Mode().Perm())
	}

	// Create a new Store from the same WAL file.
	s2, err := NewPersistent(walPath, 3, 10*time.Second)
	if err != nil {
		t.Fatalf("NewPersistent(s2): %v", err)
	}

	// Unexpired key must replay from WAL without running fn.
	var liveRuns atomic.Int32
	res, rep, err := s2.Execute(context.Background(), liveKey, func() (any, error) {
		liveRuns.Add(1)
		return map[string]any{"v": "should-not-run"}, nil
	})
	if err != nil || !rep || liveRuns.Load() != 0 {
		t.Fatalf("expected liveKey replay from WAL, got res=%v rep=%v err=%v runs=%d", res, rep, err, liveRuns.Load())
	}
	if res.(map[string]any)["v"] != "fresh" {
		t.Fatalf("unexpected replayed payload: %+v", res)
	}

	// Expired key must be skipped on replay and execute fresh.
	var expRuns atomic.Int32
	res, rep, err = s2.Execute(context.Background(), expiredKey, func() (any, error) {
		expRuns.Add(1)
		return map[string]any{"v": "rerun"}, nil
	})
	if err != nil || rep || expRuns.Load() != 1 || res.(map[string]any)["v"] != "rerun" {
		t.Fatalf("expected expiredKey to execute fresh, got res=%v rep=%v err=%v runs=%d", res, rep, err, expRuns.Load())
	}

	// Verify WAL compaction when writes exceed 2 * maxEntries (maxEntries=3 -> compact on 7th line).
	for i := 0; i < 10; i++ {
		k := Key("alice", "file_write", fmt.Sprintf("compact-%d", i))
		if _, _, err := s2.Execute(context.Background(), k, func() (any, error) {
			return fmt.Sprintf("val-%d", i), nil
		}); err != nil {
			t.Fatalf("compact insert %d: %v", i, err)
		}
	}

	raw, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read compacted wal: %v", err)
	}
	lines := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	if lines > 2*3 {
		t.Fatalf("expected compacted WAL <= %d lines, got %d", 2*3, lines)
	}
	infoAfter, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("stat compacted wal: %v", err)
	}
	if infoAfter.Mode().Perm() != 0o600 {
		t.Fatalf("expected compacted WAL mode 0600, got %o", infoAfter.Mode().Perm())
	}
}
