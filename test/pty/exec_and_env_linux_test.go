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
	m.SetHostMode(func() bool { return true })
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

func TestPTYOpenCustomEnvAndExtraSignals(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	// 1. Reject invalid env key.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
		"env":     map[string]any{"BAD=KEY": "val"},
	}); err == nil {
		t.Fatal("expected invalid env key to fail")
	}

	// 2. Custom env vars are passed into spawned PTY process.
	openRes, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
		"env": map[string]any{
			"PTY_TEST_FOO": "hello_env",
			"PTY_TEST_NUM": "42",
		},
	})
	if err != nil {
		t.Fatalf("pty open with env failed: %v", err)
	}
	sessionID := openRes.(map[string]any)["session"].(pty.SessionInfo).ID

	execRes, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":     "exec",
		"session_id": sessionID,
		"command":    `echo "ENV=${PTY_TEST_FOO}:${PTY_TEST_NUM}"`,
		"wait_ms":    2000,
		"settle_ms":  150,
	})
	if err != nil {
		t.Fatalf("pty exec env check failed: %v", err)
	}
	out := execRes.(map[string]any)["output"].(string)
	if !strings.Contains(out, "ENV=hello_env:42") {
		t.Fatalf("expected custom env vars in PTY output, got %q", out)
	}

	// 3. Extra signals (SIGUSR1, SIGUSR2 via trapped shell; SIGTSTP, SIGQUIT, SIGHUP via child process).
	trapCmd := `trap 'echo GOT_USR1' USR1; trap 'echo GOT_USR2' USR2; echo TRAPS_ARMED`
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":     "exec",
		"session_id": sessionID,
		"command":    trapCmd,
		"wait_ms":    2000,
		"settle_ms":  200,
	}); err != nil {
		t.Fatalf("arm traps failed: %v", err)
	}

	for _, tc := range []struct {
		sig  string
		want string
	}{
		{sig: "SIGUSR1", want: "GOT_USR1"},
		{sig: "SIGUSR2", want: "GOT_USR2"},
	} {
		if _, err := m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "write",
			"session_id": sessionID,
			"signal":     tc.sig,
		}); err != nil {
			t.Fatalf("send %s failed: %v", tc.sig, err)
		}
		sigOutRes, err := m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "exec",
			"session_id": sessionID,
			"command":    "echo AFTER_" + tc.sig,
			"wait_ms":    2000,
			"settle_ms":  200,
		})
		if err != nil {
			t.Fatalf("read after %s failed: %v", tc.sig, err)
		}
		sigOut := sigOutRes.(map[string]any)["output"].(string)
		if !strings.Contains(sigOut, tc.want) {
			t.Fatalf("expected %s in PTY output, got %q", tc.want, sigOut)
		}
	}

	// Verify SIGTSTP, SIGHUP, and SIGQUIT are accepted and delivered without error on live child processes.
	for _, sig := range []string{"SIGTSTP", "SIGHUP", "SIGQUIT"} {
		sleepOpen, err := m.Call(context.Background(), "pty_session", map[string]any{
			"action":  "open",
			"command": "/bin/sleep 30",
		})
		if err != nil {
			t.Fatalf("open sleep session for %s failed: %v", sig, err)
		}
		sleepID := sleepOpen.(map[string]any)["session"].(pty.SessionInfo).ID
		if _, err := m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "write",
			"session_id": sleepID,
			"signal":     sig,
		}); err != nil {
			t.Fatalf("send %s failed: %v", sig, err)
		}
		if _, err := m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "close",
			"session_id": sleepID,
		}); err != nil {
			t.Fatalf("close sleep session for %s failed: %v", sig, err)
		}
	}
}
