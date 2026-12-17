//go:build linux

package lsp_test

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestLSPDiagnosticsReturnsPromptlyOnServerCrash(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "crash.py")
	testutil.WriteFile(t, src, "x = 1\n")

	mockBin := filepath.Join(t.TempDir(), "crash-lsp.py")
	mockScript := `#!/usr/bin/env python3
import sys, json

def send(obj):
    raw = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii") + raw)
    sys.stdout.buffer.flush()

while True:
    length = 0
    while True:
        line = sys.stdin.buffer.readline()
        if not line:
            sys.exit(0)
        s = line.decode("ascii", "ignore").strip()
        if s == "":
            break
        if s.lower().startswith("content-length:"):
            length = int(s.split(":", 1)[1].strip())
    body = sys.stdin.buffer.read(length)
    msg = json.loads(body.decode("utf-8"))
    method = msg.get("method", "")
    mid = msg.get("id")
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"capabilities": {}}})
    elif method == "textDocument/didOpen":
        # Crash immediately without publishing diagnostics.
        sys.exit(1)
`
	testutil.WriteFileMode(t, mockBin, []byte(mockScript), 0o755)

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetAllowedServerCmds([]string{mockBin})

	start := time.Now()
	res, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "diagnostics",
		"path":       "crash.py",
		"server_cmd": mockBin,
		"language":   "python",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("diagnostics call returned unexpected error: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("diagnostics stalled for %v after server crash (expected prompt return)", elapsed)
	}
	rm := res.(map[string]any)
	if timedOut, _ := rm["timed_out"].(bool); !timedOut {
		t.Fatalf("expected timed_out=true after crash, got %+v", rm)
	}
}

func TestLSPTeardownKillsProcessGroup(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "pgid.py")
	testutil.WriteFile(t, src, "y = 2\n")

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	mockBin := filepath.Join(t.TempDir(), "pgid-lsp.py")
	mockScript := `#!/usr/bin/env python3
import sys, json, subprocess

def send(obj):
    raw = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii") + raw)
    sys.stdout.buffer.flush()

child = subprocess.Popen(["sleep", "60"])
with open(` + strconv.Quote(pidFile) + `, "w") as f:
    f.write(str(child.pid))

while True:
    length = 0
    while True:
        line = sys.stdin.buffer.readline()
        if not line:
            sys.exit(0)
        s = line.decode("ascii", "ignore").strip()
        if s == "":
            break
        if s.lower().startswith("content-length:"):
            length = int(s.split(":", 1)[1].strip())
    body = sys.stdin.buffer.read(length)
    msg = json.loads(body.decode("utf-8"))
    method = msg.get("method", "")
    mid = msg.get("id")
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"capabilities": {}}})
    elif method == "textDocument/hover":
        send({"jsonrpc": "2.0", "id": mid, "result": {"contents": "ok"}})
`
	testutil.WriteFileMode(t, mockBin, []byte(mockScript), 0o755)

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.SetAllowedServerCmds([]string{mockBin})

	if _, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "hover",
		"path":       "pgid.py",
		"line":       1,
		"character":  1,
		"server_cmd": mockBin,
		"language":   "python",
	}); err != nil {
		t.Fatalf("hover failed: %v", err)
	}

	testutil.WaitForFile(t, pidFile, 2*time.Second)
	pidStr := strings.TrimSpace(testutil.ReadFile(t, pidFile))
	childPID, err := strconv.Atoi(pidStr)
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", pidStr, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	testutil.WaitUntil(t, 2*time.Second, "child process group terminated", func() bool {
		err := syscall.Kill(childPID, 0)
		return errors.Is(err, syscall.ESRCH)
	})
}
