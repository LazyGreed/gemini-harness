package devtools_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestMonitorJobIDAndSessionID(t *testing.T) {
	t.Run("job log skips initial lines unless FromStart", func(t *testing.T) {
		var mu sync.Mutex
		buf := "old ready line\n"

		ready := make(chan struct{})
		go func() {
			<-ready
			mu.Lock()
			buf += "server ready on :9000\n"
			mu.Unlock()
		}()

		res, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
			JobID:      "job_alpha",
			Pattern:    `ready on :\d+`,
			TimeoutSec: 3,
			IntervalMs: 50,
			OnReady:    func() { close(ready) },
			ReadJobLog: func(_ context.Context, jobID string) (string, error) {
				if jobID != "job_alpha" {
					t.Errorf("unexpected jobID %q", jobID)
				}
				mu.Lock()
				defer mu.Unlock()
				return buf, nil
			},
		})
		if err != nil {
			t.Fatalf("Monitor job error: %v", err)
		}
		if !res.OK || !res.Matched || res.Kind != "job" || res.Target != "job_alpha" || res.Match != "server ready on :9000" {
			t.Fatalf("unexpected job monitor result: %+v", res)
		}
	})

	t.Run("pty buffer matches chunked output", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		buf := "booting\n"

		res, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
			SessionID:  "pty_main",
			Pattern:    `PROMPT>`,
			TimeoutSec: 3,
			IntervalMs: 50,
			ReadPTY: func(_ context.Context, sessionID string) (string, error) {
				if sessionID != "pty_main" {
					t.Errorf("unexpected sessionID %q", sessionID)
				}
				mu.Lock()
				defer mu.Unlock()
				calls++
				if calls == 2 {
					buf += "PRO"
				} else if calls >= 3 {
					buf += "MPT>"
				}
				return buf, nil
			},
		})
		if err != nil {
			t.Fatalf("Monitor pty error: %v", err)
		}
		if !res.OK || !res.Matched || res.Kind != "pty" || res.Target != "pty_main" || res.Match != "PROMPT>" {
			t.Fatalf("unexpected pty monitor result: %+v", res)
		}
	})

	t.Run("missing callback errors clearly", func(t *testing.T) {
		if _, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
			JobID:   "job_missing_cb",
			Pattern: "ready",
		}); err == nil {
			t.Fatal("expected error when ReadJobLog is nil")
		}
		if _, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
			SessionID: "pty_missing_cb",
			Pattern:   "ready",
		}); err == nil {
			t.Fatal("expected error when ReadPTY is nil")
		}
	})
}

func TestMonitorEmitsProgressHeartbeats(t *testing.T) {
	ctx := gateway.WithProgressInterval(context.Background(), 25*time.Millisecond)
	var mu sync.Mutex
	var msgs []string
	var gwUpdates []gateway.ProgressUpdate

	ctx = gateway.WithProgressReporter(ctx, func(u gateway.ProgressUpdate) {
		mu.Lock()
		gwUpdates = append(gwUpdates, u)
		mu.Unlock()
	})

	var pollCount int
	res, err := devtools.Monitor(ctx, t.TempDir(), devtools.MonitorOptions{
		JobID:      "job_hb",
		Pattern:    "DONE",
		TimeoutSec: 3,
		IntervalMs: 50,
		ReadJobLog: func(_ context.Context, _ string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			pollCount++
			if pollCount >= 4 {
				return "DONE\n", nil
			}
			return "working...\n", nil
		},
		Progress: func(msg string) {
			mu.Lock()
			msgs = append(msgs, msg)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Monitor heartbeat error: %v", err)
	}
	if !res.OK || !res.Matched {
		t.Fatalf("expected match, got %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) < 3 {
		t.Fatalf("expected >=3 progress callback messages (start + heartbeat + finish), got %v", msgs)
	}
	if len(gwUpdates) < 3 {
		t.Fatalf("expected >=3 gateway progress updates, got %+v", gwUpdates)
	}
}
