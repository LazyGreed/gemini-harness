//go:build linux

package pty_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/pty"
)

func TestPTYExecActionRoundTrip(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	info := openTestSession(t, m, "/bin/sh")

	// Reject missing data/command.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":     "exec",
		"session_id": info.ID,
	}); err == nil {
		t.Fatal("expected exec without data/command to fail")
	}

	// Single-call exec appends newline and returns settled output.
	res, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":     "exec",
		"session_id": info.ID,
		"command":    "echo PTY_EXEC_SINGLE_CALL",
		"wait_ms":    2000,
		"settle_ms":  150,
	})
	if err != nil {
		t.Fatalf("pty exec failed: %v", err)
	}
	rm := res.(map[string]any)
	if rm["ok"] != true {
		t.Fatalf("expected ok=true, got: %+v", rm)
	}
	if !strings.Contains(rm["output"].(string), "PTY_EXEC_SINGLE_CALL") {
		t.Fatalf("expected PTY_EXEC_SINGLE_CALL in output, got: %q", rm["output"])
	}
	if rm["bytes_written"].(int) <= 0 {
		t.Fatalf("expected positive bytes_written, got: %+v", rm)
	}
}
