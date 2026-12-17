//go:build linux

package pty_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/pty"
)

func openTestSession(t *testing.T, m *pty.Manager, command string) pty.SessionInfo {
	t.Helper()
	res, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": command,
	})
	if err != nil {
		if strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "no such file") {
			t.Skipf("pty allocation unavailable in sandbox: %v", err)
		}
		t.Fatal(err)
	}
	return res.(map[string]any)["session"].(pty.SessionInfo)
}

func TestPTYIdempotentReattach(t *testing.T) {
	m, err := pty.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	info := openTestSession(t, m, "/bin/sh")
	first, err := m.Call(context.Background(), "pty_session", map[string]any{"action": "attach", "session_id": info.ID})
	if err != nil {
		t.Fatal(err)
	}
	attachment := first.(map[string]any)
	reattached := attachment["session"].(pty.SessionInfo)
	if attachment["reattached"] != true || reattached.ID != info.ID || reattached.PID != info.PID || !reattached.Running {
		t.Fatalf("unexpected reattach result: %+v", attachment)
	}

	// Opening with the saved session ID is idempotent instead of spawning a duplicate.
	second, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action": "open", "session_id": info.ID, "command": "/bin/sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened := second.(map[string]any)["session"].(pty.SessionInfo)
	if reopened.ID != info.ID || reopened.PID != info.PID {
		t.Fatalf("open with session_id created a new session: %+v", reopened)
	}
	if sessions := m.Snapshot(); len(sessions) != 1 {
		t.Fatalf("reattach created %d sessions, want 1", len(sessions))
	}
}

func TestPTYOpenRejectsCanceledContext(t *testing.T) {
	m, err := pty.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Call(ctx, "pty_session", map[string]any{"action": "open", "command": "/bin/sh"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("open with canceled context error = %v, want context.Canceled", err)
	}
	if sessions := m.Snapshot(); len(sessions) != 0 {
		t.Fatalf("canceled open left %d sessions", len(sessions))
	}
}

func TestPTYReadReturnsOnContextCancel(t *testing.T) {
	m, err := pty.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	info := openTestSession(t, m, "/bin/cat")
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(30*time.Millisecond, cancel)
	defer timer.Stop()

	started := time.Now()
	if _, err := m.Call(ctx, "pty_session", map[string]any{
		"action": "read", "session_id": info.ID, "wait_ms": 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("read ignored context cancellation for %v", elapsed)
	}
}
