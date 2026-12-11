package lsp_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestLSPStderrCapturedOnStartupFailureAndCrash(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "demo.py")
	testutil.WriteFile(t, src, "x = 1\n")

	// 1. Server crashes during initialize after writing to stderr.
	failBin := filepath.Join(t.TempDir(), "fail-lsp.sh")
	failScript := "#!/bin/sh\necho 'FATAL_STARTUP_BOOM' >&2\nexit 1\n"
	if err := os.WriteFile(failBin, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	_, err = m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "hover",
		"path":       "demo.py",
		"server_cmd": failBin,
	})
	if err == nil || !strings.Contains(err.Error(), "FATAL_STARTUP_BOOM") {
		t.Fatalf("expected startup error to include stderr tail, got: %v", err)
	}

	// 2. Server initializes, then crashes with stderr on hover request.
	crashBin := filepath.Join(t.TempDir(), "crash-lsp.py")
	crashScript := `#!/usr/bin/env python3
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
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": msg["id"], "result": {"capabilities": {"hoverProvider": True}}})
    elif method == "textDocument/hover":
        sys.stderr.write("CRASH_HOVER_DETAIL\n")
        sys.stderr.flush()
        sys.exit(2)
`
	if err := os.WriteFile(crashBin, []byte(crashScript), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err = m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "hover",
		"path":       "demo.py",
		"server_cmd": crashBin,
	})
	if err == nil || !strings.Contains(err.Error(), "CRASH_HOVER_DETAIL") {
		t.Fatalf("expected crash error to include stderr tail, got: %v", err)
	}
}

func TestLSPDiagnosticsTimeoutIndicator(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "silent.py")
	testutil.WriteFile(t, src, "x = 1\n")

	// Mock server initializes and accepts didOpen, but never publishes diagnostics.
	silentBin := filepath.Join(t.TempDir(), "silent-lsp.py")
	silentScript := `#!/usr/bin/env python3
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
    if msg.get("method") == "initialize":
        send({"jsonrpc": "2.0", "id": msg["id"], "result": {"capabilities": {}}})
`
	if err := os.WriteFile(silentBin, []byte(silentScript), 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Prime the client first so initialize finishes before the short diagnostics deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res, err := m.Call(ctx, "lsp_query", map[string]any{
		"action":     "diagnostics",
		"path":       "silent.py",
		"server_cmd": silentBin,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rm := res.(map[string]any)
	if rm["timed_out"] != true {
		t.Fatalf("expected timed_out=true when diagnostics never arrive, got: %+v", rm)
	}
}
