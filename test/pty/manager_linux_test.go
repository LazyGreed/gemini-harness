//go:build linux

package pty_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/pty"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestPTYManagerLifecycle(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Reject traversal and .harness cwd in sandbox mode, and reject pty_session open in sandbox mode.
	for _, bad := range []string{"..", "../outside", ".harness", "/tmp"} {
		if _, _, err := m.ResolveCWD(bad); err == nil {
			t.Fatalf("expected cwd %q to be rejected", bad)
		}
	}
	if _, err := m.Call(context.Background(), "pty_session", map[string]any{"action": "open", "command": "/bin/sh"}); err == nil {
		t.Fatal("expected pty_session open to be rejected in sandbox mode")
	}

	m.SetHostMode(func() bool { return true })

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
	info := openRes.(map[string]any)["session"].(pty.SessionInfo)
	if info.ID == "" || !info.Running || !strings.HasSuffix(info.CWD, string(filepath.Separator)+"sub") {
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

	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Confined mode: symlink into .harness and outside path must be rejected.
	if _, _, err := m.ResolveCWD("sneaky"); err == nil {
		t.Fatal("expected symlink to .harness to be rejected in confined mode")
	}
	if _, _, err := m.ResolveCWD(outside); err == nil {
		t.Fatal("expected outside path to be rejected in confined mode")
	}

	// Host mode: outside path allowed, but symlink to .harness still rejected.
	m.SetHostMode(func() bool { return true })
	if got, _, err := m.ResolveCWD(outside); err != nil || got == "" {
		t.Fatalf("expected outside dir allowed in host mode, got %q err=%v", got, err)
	}
	if _, _, err := m.ResolveCWD("sneaky"); err == nil {
		t.Fatal("expected symlink to .harness to be rejected in host mode")
	}
	if _, _, err := m.ResolveCWD(linkPath); err == nil {
		t.Fatal("expected absolute symlink to .harness to be rejected in host mode")
	}
}

func TestPTYPruneExitedSessions(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	runningInfo := openTestSession(t, m, "/bin/cat")

	totalExited := pty.MaxExitedSessions + 4
	exitedIDs := make([]string, 0, totalExited)
	for i := 0; i < totalExited; i++ {
		info := openTestSession(t, m, "/bin/sh -c true")
		exitedIDs = append(exitedIDs, info.ID)
		testutil.WaitUntil(t, 3*time.Second, "exited session "+info.ID, func() bool {
			for _, s := range m.Snapshot() {
				if s.ID == info.ID {
					return !s.Running
				}
			}
			return false
		})
	}

	m.PruneExited()

	snap := m.Snapshot()
	if len(snap) != pty.MaxExitedSessions+1 {
		t.Fatalf("expected %d sessions after prune, got %d", pty.MaxExitedSessions+1, len(snap))
	}
	byID := make(map[string]pty.SessionInfo, len(snap))
	for _, s := range snap {
		byID[s.ID] = s
	}
	if s, ok := byID[runningInfo.ID]; !ok || !s.Running {
		t.Fatalf("expected running session %q to be preserved", runningInfo.ID)
	}
	for i := 0; i < 4; i++ {
		if _, ok := byID[exitedIDs[i]]; ok {
			t.Fatalf("expected oldest exited session %q to be pruned", exitedIDs[i])
		}
	}
	for i := 4; i < totalExited; i++ {
		if _, ok := byID[exitedIDs[i]]; !ok {
			t.Fatalf("expected newer exited session %q to remain", exitedIDs[i])
		}
	}
}

func TestPTYWaitForPatternNoMissedWakeup(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	info := openTestSession(t, m, "/bin/sh")

	type readResult struct {
		matched bool
		elapsed time.Duration
		err     error
	}
	done := make(chan readResult, 1)
	go func() {
		start := time.Now()
		res, rErr := m.Call(context.Background(), "pty_session", map[string]any{
			"action":       "read",
			"session_id":   info.ID,
			"expect_regex": `READY_TOKEN`,
			"wait_ms":      2000,
		})
		matched := false
		if rErr == nil {
			matched = res.(map[string]any)["matched"] == true
		}
		done <- readResult{matched: matched, elapsed: time.Since(start), err: rErr}
	}()

	if _, err := m.Call(context.Background(), "pty_session", map[string]any{
		"action":         "write",
		"session_id":     info.ID,
		"input":          "echo booting... && echo READY_TOKEN",
		"append_newline": true,
	}); err != nil {
		t.Fatal(err)
	}

	got := testutil.WaitForChan(t, done, 2*time.Second, "pattern read")
	if got.err != nil {
		t.Fatal(got.err)
	}
	if !got.matched {
		t.Fatal("expected READY_TOKEN to match")
	}
	if got.elapsed >= 1500*time.Millisecond {
		t.Fatalf("waitForPattern stalled (elapsed %v), possible missed wakeup", got.elapsed)
	}
}

func TestPTYNaturalExitRejectsFurtherWritesAndSignals(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	info := openTestSession(t, m, "/bin/sh -c 'echo PTY_NAT_EXIT'")

	testutil.WaitUntil(t, 3*time.Second, "natural PTY exit", func() bool {
		for _, s := range m.Snapshot() {
			if s.ID == info.ID {
				return !s.Running && s.ExitCode != nil
			}
		}
		return false
	})

	testutil.WaitUntil(t, 2*time.Second, "master FD closed after natural exit", func() bool {
		_, wErr := m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "write",
			"session_id": info.ID,
			"input":      "x",
		})
		return wErr != nil
	})

	if _, sigErr := m.Call(context.Background(), "pty_session", map[string]any{
		"action":     "write",
		"session_id": info.ID,
		"signal":     "SIGINT",
	}); sigErr == nil {
		t.Fatal("expected signal to exited session to fail")
	}
}

func TestPTYConcurrentWriteAndCloseSafe(t *testing.T) {
	root := t.TempDir()
	m, err := pty.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetHostMode(func() bool { return true })
	defer m.Close()

	info := openTestSession(t, m, "/bin/cat")
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = m.Call(context.Background(), "pty_session", map[string]any{
				"action":     "write",
				"session_id": info.ID,
				"input":      "hello\n",
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = m.Call(context.Background(), "pty_session", map[string]any{
				"action":     "write",
				"session_id": info.ID,
				"signal":     "SIGINT",
			})
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = m.Call(context.Background(), "pty_session", map[string]any{
			"action":     "close",
			"session_id": info.ID,
		})
	}()
	wg.Wait()
}
