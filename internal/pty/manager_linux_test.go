//go:build linux

package pty

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
