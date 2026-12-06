//go:build linux

package pty

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPTYManagerLifecycle(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Reject traversal and .harness cwd.
	for _, bad := range []string{"..", "../outside", ".harness", "/tmp"} {
		if _, err := m.Call(context.Background(), "pty_session", map[string]any{"action": "open", "cwd": bad}); err == nil {
			t.Fatalf("expected cwd %q to be rejected", bad)
		}
	}

	// Open interactive sh session in subdirectory.
	openRes, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh",
		"cwd":     "sub",
		"name":    "test-sh",
	})
	if err != nil {
		if strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "no such file") {
			t.Skipf("pty allocation unavailable in sandbox: %v", err)
		}
		t.Fatal(err)
	}
	info := openRes.(map[string]any)["session"].(SessionInfo)
	if info.ID == "" || !info.Running || info.CWD != "sub" {
		t.Fatalf("unexpected open session: %+v", info)
	}

	// Write command and read output.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":         "write",
		"session_id":     info.ID,
		"input":          "echo PTY_OK_123 && pwd",
		"append_newline": true,
	}); err != nil {
		t.Fatal(err)
	}

	var got strings.Builder
	var cursor int64
	for i := 0; i < 6; i++ {
		readRes, err := m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "read",
			"session_id": info.ID,
			"cursor":     int(cursor),
			"wait_ms":    250,
		})
		if err != nil {
			t.Fatal(err)
		}
		rm := readRes.(map[string]any)
		got.WriteString(rm["output"].(string))
		cursor = rm["next_cursor"].(int64)
		if strings.Contains(got.String(), "PTY_OK_123") && strings.Contains(got.String(), filepath.Join(root, "sub")) {
			break
		}
	}
	if !strings.Contains(got.String(), "PTY_OK_123") {
		t.Fatalf("missing command output in PTY: %q", got.String())
	}

	// Resize + ReadTail.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action": "resize", "session_id": info.ID, "cols": 100, "rows": 30,
	}); err != nil {
		t.Fatal(err)
	}
	tail, tailInfo, err := m.ReadTail(info.ID, 4096, true)
	if err != nil || !strings.Contains(tail, "PTY_OK_123") || tailInfo.Cols != 100 {
		t.Fatalf("unexpected ReadTail: tail=%q info=%+v err=%v", tail, tailInfo, err)
	}

	// Close session cleanly.
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action": "close", "session_id": info.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if len(m.Snapshot()) != 0 {
		t.Fatalf("expected closed session removed from snapshot, got %d", len(m.Snapshot()))
	}
}

func TestPTYHarnessSymlinkBlocked(t *testing.T) {
	root := t.TempDir()
	harnessDir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "sneaky")
	if err := os.Symlink(harnessDir, linkPath); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Confined mode: symlink into .harness and outside path must be rejected.
	if _, _, err := m.resolveCWD("sneaky"); err == nil {
		t.Fatal("expected symlink to .harness to be rejected in confined mode")
	}
	if _, _, err := m.resolveCWD(outside); err == nil {
		t.Fatal("expected outside path to be rejected in confined mode")
	}

	// Host mode: outside path allowed, but symlink to .harness still rejected.
	m.SetHostMode(func() bool { return true })
	if got, _, err := m.resolveCWD(outside); err != nil || got == "" {
		t.Fatalf("expected outside dir allowed in host mode, got %q err=%v", got, err)
	}
	if _, _, err := m.resolveCWD("sneaky"); err == nil {
		t.Fatal("expected symlink to .harness to be rejected in host mode")
	}
	if _, _, err := m.resolveCWD(linkPath); err == nil {
		t.Fatal("expected absolute symlink to .harness to be rejected in host mode")
	}
}

func TestPTYPruneExitedSessions(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	base := time.Now().UTC().Add(-time.Hour)
	m.mu.Lock()
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("exited_%02d", i)
		code := 0
		m.sessions[id] = &session{
			id:        id,
			createdAt: base.Add(time.Duration(i) * time.Second),
			exitedAt:  base.Add(time.Duration(i) * time.Second),
			running:   false,
			exitCode:  &code,
			notify:    make(chan struct{}),
		}
	}
	m.sessions["still_running"] = &session{
		id:        "still_running",
		createdAt: base,
		running:   true,
		notify:    make(chan struct{}),
	}
	m.mu.Unlock()

	m.pruneExited()

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions["still_running"]; !ok {
		t.Fatal("expected running session to be preserved")
	}
	if len(m.sessions) != maxExitedSessions+1 {
		t.Fatalf("expected %d sessions after prune, got %d", maxExitedSessions+1, len(m.sessions))
	}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("exited_%02d", i)
		if _, ok := m.sessions[id]; ok {
			t.Fatalf("expected oldest exited session %q to be pruned", id)
		}
	}
	for i := 4; i < 20; i++ {
		id := fmt.Sprintf("exited_%02d", i)
		if _, ok := m.sessions[id]; !ok {
			t.Fatalf("expected newer exited session %q to remain", id)
		}
	}
}

func TestPTYWaitForPatternNoMissedWakeup(t *testing.T) {
	s := &session{
		id:      "pty_wait",
		running: true,
		notify:  make(chan struct{}),
	}
	re := regexp.MustCompile(`READY_TOKEN`)
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		s.waitForPattern(context.Background(), 0, re, true, 2*time.Second)
		done <- time.Since(start)
	}()

	time.Sleep(15 * time.Millisecond)
	s.appendOutput([]byte("booting...\n"))
	time.Sleep(15 * time.Millisecond)
	s.appendOutput([]byte("READY_TOKEN\n"))

	elapsed := <-done
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("waitForPattern stalled (elapsed %v), possible missed wakeup", elapsed)
	}
}

func TestPTYNaturalExitClosesMasterAndCancelsKillTimer(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	openRes, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":  "open",
		"command": "/bin/sh -c 'echo PTY_NAT_EXIT'",
		"cwd":     ".",
	})
	if err != nil {
		if strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "no such file") {
			t.Skipf("pty allocation unavailable in sandbox: %v", err)
		}
		t.Fatal(err)
	}
	info := openRes.(map[string]any)["session"].(SessionInfo)
	s, err := m.get(info.ID)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !s.isRunning() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if s.isRunning() {
		t.Fatal("expected short-lived PTY session to exit naturally")
	}

	// Wait briefly for waitLoop to close master after readLoop finishes.
	closedMaster := false
	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, werr := s.master.Write([]byte("x")); werr != nil {
			closedMaster = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !closedMaster {
		t.Fatal("expected master FD to be closed after natural process exit")
	}

	s.mu.Lock()
	kt := s.killTimer
	s.mu.Unlock()
	if kt != nil {
		t.Fatal("expected killTimer to be nil after natural exit")
	}
}
