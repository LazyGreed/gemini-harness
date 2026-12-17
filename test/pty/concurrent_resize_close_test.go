//go:build linux

package pty_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/pty"
)

func TestPTYConcurrentResizeAndCloseSafe(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	openRes, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
	})
	if err != nil {
		if strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "no such file") {
			t.Skipf("pty allocation unavailable in sandbox: %v", err)
		}
		t.Fatal(err)
	}
	info := openRes.(map[string]any)["session"].(pty.SessionInfo)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, _ = m.Call(context.Background(), "pty_session", map[string]any{
				"action":     "resize",
				"session_id": info.ID,
				"cols":       80 + i,
				"rows":       24,
			})
		}
	}()
	go func() {
		defer wg.Done()
		_ = m.Close()
	}()
	wg.Wait()

	// Opening after Close must fail.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
	}); err == nil {
		t.Fatal("expected open on closed manager to fail")
	}
}
