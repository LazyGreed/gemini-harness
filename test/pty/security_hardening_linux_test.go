//go:build linux

package pty_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/pty"
)

func TestPTYOpenFailsClosedInSandboxMode(t *testing.T) {
	m, err := pty.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Unset hostMode must fail closed.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
	}); err == nil || !strings.Contains(err.Error(), `execution_mode = "host"`) {
		t.Fatalf("expected sandbox fail-closed error with unset hostMode, got: %v", err)
	}

	// Explicit sandbox mode (hostMode returns false) must also fail closed.
	m.SetHostMode(func() bool { return false })
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
	}); err == nil || !strings.Contains(err.Error(), `execution_mode = "host"`) {
		t.Fatalf("expected sandbox fail-closed error with hostMode=false, got: %v", err)
	}
	if got := len(m.Snapshot()); got != 0 {
		t.Fatalf("expected 0 sessions after rejected opens, got %d", got)
	}
}

func TestPTYMaxSessionsConcurrentCapEnforced(t *testing.T) {
	m, err := pty.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	const attempts = 12
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		succeeded int
		ptyDenied bool
	)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, openErr := m.Call(context.Background(), "pty_session", map[string]any{
				"action":  "open",
				"command": "/bin/cat",
			})
			mu.Lock()
			defer mu.Unlock()
			if openErr == nil {
				succeeded++
			} else if strings.Contains(openErr.Error(), "permission denied") || strings.Contains(openErr.Error(), "no such file") {
				ptyDenied = true
			}
		}()
	}
	wg.Wait()
	if ptyDenied && succeeded == 0 {
		t.Skip("pty allocation unavailable in environment")
	}
	if succeeded > 8 {
		t.Fatalf("concurrent opens bypassed maxSessions cap: %d succeeded (max 8)", succeeded)
	}
	running := 0
	for _, s := range m.Snapshot() {
		if s.Running {
			running++
		}
	}
	if running > 8 {
		t.Fatalf("running PTY sessions exceeded cap: %d (max 8)", running)
	}
}
