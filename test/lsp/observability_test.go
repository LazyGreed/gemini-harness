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
	m.SetAllowedServerCmds([]string{failBin})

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
	m.SetAllowedServerCmds([]string{failBin, crashBin})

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
	m.SetAllowedServerCmds([]string{silentBin})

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

func TestLSPNormalizedDefinitionReferencesAndSymbols(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "pkg", "sample.py")
	testutil.WriteFile(t, src, "class Greeter:\n    def greet(self):\n        return 42\n\ngreet_call = Greeter().greet()\n")

	mockBin := filepath.Join(t.TempDir(), "mock-norm-lsp.py")
	mockScript := `#!/usr/bin/env python3
import sys, json

def send(obj):
    raw = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii") + raw)
    sys.stdout.buffer.flush()

last_uri = ""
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
        last_uri = msg["params"]["textDocument"]["uri"]
    elif method == "textDocument/definition":
        send({"jsonrpc": "2.0", "id": mid, "result": {
            "targetUri": last_uri,
            "targetSelectionRange": {"start": {"line": 1, "character": 8}, "end": {"line": 1, "character": 13}},
            "targetRange": {"start": {"line": 1, "character": 4}, "end": {"line": 2, "character": 17}},
        }})
    elif method == "textDocument/references":
        refs = [
            {"uri": last_uri, "range": {"start": {"line": 1, "character": 8}, "end": {"line": 1, "character": 13}}},
            {"uri": last_uri, "range": {"start": {"line": 4, "character": 23}, "end": {"line": 4, "character": 28}}},
            {"uri": last_uri, "range": {"start": {"line": 0, "character": 6}, "end": {"line": 0, "character": 13}}},
        ]
        send({"jsonrpc": "2.0", "id": mid, "result": refs})
    elif method == "textDocument/documentSymbol":
        send({"jsonrpc": "2.0", "id": mid, "result": [
            {
                "name": "Greeter",
                "kind": 5,
                "range": {"start": {"line": 0, "character": 0}, "end": {"line": 2, "character": 17}},
                "selectionRange": {"start": {"line": 0, "character": 6}, "end": {"line": 0, "character": 13}},
                "children": [
                    {
                        "name": "greet",
                        "kind": 6,
                        "range": {"start": {"line": 1, "character": 4}, "end": {"line": 2, "character": 17}},
                        "selectionRange": {"start": {"line": 1, "character": 8}, "end": {"line": 1, "character": 13}},
                    }
                ],
            }
        ]})
    elif method == "workspace/symbol":
        send({"jsonrpc": "2.0", "id": mid, "result": [
            {"name": "alpha", "kind": 12, "location": {"uri": last_uri, "range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 5}}}},
            {"name": "beta", "kind": 12, "location": {"uri": last_uri, "range": {"start": {"line": 1, "character": 4}, "end": {"line": 1, "character": 8}}}},
            {"name": "gamma", "kind": 12, "location": {"uri": last_uri, "range": {"start": {"line": 2, "character": 8}, "end": {"line": 2, "character": 13}}}},
        ]})
    elif mid is not None:
        send({"jsonrpc": "2.0", "id": mid, "result": []})
`
	testutil.WriteFileMode(t, mockBin, []byte(mockScript), 0o755)

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetAllowedServerCmds([]string{mockBin})

	// Definition: 1-indexed line/col, workspace-relative path, snippet.
	defRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "definition", "path": "pkg/sample.py", "line": 5, "character": 25,
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatal(err)
	}
	defMap := defRes.(map[string]any)
	defs := defMap["result"].([]lsp.NormalizedLocation)
	if len(defs) != 1 || defs[0].Path != "pkg/sample.py" || defs[0].Line != 2 || defs[0].Col != 9 || !strings.Contains(defs[0].Snippet, "def greet") {
		t.Fatalf("unexpected normalized definition: %+v", defs)
	}

	// References: limit=2 truncates 3 results and reports total=3, truncated=true.
	refRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "references", "path": "pkg/sample.py", "line": 2, "character": 9, "limit": 2,
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatal(err)
	}
	refMap := refRes.(map[string]any)
	refs := refMap["result"].([]lsp.NormalizedLocation)
	if len(refs) != 2 || refMap["total"] != 3 || refMap["truncated"] != true {
		t.Fatalf("unexpected normalized references: %+v", refMap)
	}
	if refs[1].Line != 5 || refs[1].Col != 24 || !strings.Contains(refs[1].Snippet, "greet_call") {
		t.Fatalf("unexpected second reference: %+v", refs[1])
	}

	// Document symbols: flattened with human-readable kind and container.
	symRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "symbols", "path": "pkg/sample.py",
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatal(err)
	}
	syms := symRes.(map[string]any)["symbols"].([]lsp.NormalizedSymbol)
	if len(syms) != 2 {
		t.Fatalf("expected 2 flattened symbols, got %+v", syms)
	}
	if syms[0].Name != "Greeter" || syms[0].Kind != "class" || syms[0].Path != "pkg/sample.py" || syms[0].Line != 1 || syms[0].Col != 7 {
		t.Fatalf("unexpected class symbol: %+v", syms[0])
	}
	if syms[1].Name != "greet" || syms[1].Kind != "method" || syms[1].Container != "Greeter" || syms[1].Line != 2 || syms[1].Col != 9 {
		t.Fatalf("unexpected method symbol: %+v", syms[1])
	}

	// Workspace symbols: limit=2 truncates 3 results.
	wsRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "symbols", "query": "", "limit": 2,
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatal(err)
	}
	wsMap := wsRes.(map[string]any)
	wsSyms := wsMap["symbols"].([]lsp.NormalizedSymbol)
	if len(wsSyms) != 2 || wsMap["total"] != 3 || wsMap["truncated"] != true || wsSyms[0].Kind != "function" {
		t.Fatalf("unexpected workspace symbols: %+v", wsMap)
	}
}

func TestLSPServerRPCRequestsAndProgressIndexing(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "idx.py")
	testutil.WriteFile(t, src, "x = 1\n")

	mockBin := filepath.Join(t.TempDir(), "mock-rpc-progress-lsp.py")
	mockScript := `#!/usr/bin/env python3
import sys, json

def send(obj):
    raw = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii") + raw)
    sys.stdout.buffer.flush()

def read_msg():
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
    return json.loads(body.decode("utf-8"))

pending_server_replies = {}
saved_uri = ""

while True:
    msg = read_msg()
    method = msg.get("method", "")
    mid = msg.get("id")
    if method == "" and mid is not None:
        pending_server_replies[str(mid)] = msg.get("result", "MISSING")
        continue
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"capabilities": {}}})
    elif method == "textDocument/didOpen":
        saved_uri = msg["params"]["textDocument"]["uri"]
        # Send server-to-client RPC requests and wait for client responses.
        send({"jsonrpc": "2.0", "id": "prog-req", "method": "window/workDoneProgress/create", "params": {"token": "tok-idx"}})
        send({"jsonrpc": "2.0", "id": 99, "method": "workspace/configuration", "params": {"items": [{"section": "a"}, {"section": "b"}]}})
        while "prog-req" not in pending_server_replies or "99" not in pending_server_replies:
            reply = read_msg()
            if reply.get("method", "") == "" and reply.get("id") is not None:
                pending_server_replies[str(reply["id"])] = reply.get("result", "MISSING")
        if pending_server_replies["prog-req"] is not None:
            sys.stderr.write(f"BAD_PROGRESS_REPLY:{pending_server_replies['prog-req']}\n")
            sys.exit(3)
        if not isinstance(pending_server_replies["99"], list) or len(pending_server_replies["99"]) != 2:
            sys.stderr.write(f"BAD_CONFIG_REPLY:{pending_server_replies['99']}\n")
            sys.exit(4)
        send({"jsonrpc": "2.0", "method": "$/progress", "params": {"token": "tok-idx", "value": {"kind": "begin", "title": "Indexing"}}})
        send({"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": {"uri": saved_uri, "diagnostics": []}})
    elif method == "textDocument/hover":
        send({"jsonrpc": "2.0", "method": "$/progress", "params": {"token": "tok-idx", "value": {"kind": "end"}}})
        send({"jsonrpc": "2.0", "id": mid, "result": {"contents": "done"}})
    elif mid is not None:
        send({"jsonrpc": "2.0", "id": mid, "result": []})
`
	testutil.WriteFileMode(t, mockBin, []byte(mockScript), 0o755)

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetAllowedServerCmds([]string{mockBin})

	// Diagnostics during active $/progress begin token must report indexing=true.
	diagRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "diagnostics", "path": "idx.py",
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatalf("diagnostics during indexing failed: %v", err)
	}
	dm := diagRes.(map[string]any)
	if dm["indexing"] != true {
		t.Fatalf("expected indexing=true while $/progress token active, got: %+v", dm)
	}

	// Hover triggers $/progress end; subsequent diagnostics must no longer report indexing=true.
	if _, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "hover", "path": "idx.py", "line": 1, "character": 1,
		"server_cmd": mockBin, "language": "python",
	}); err != nil {
		t.Fatalf("hover failed: %v", err)
	}
	diagAfter, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "diagnostics", "path": "idx.py",
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatalf("diagnostics after indexing failed: %v", err)
	}
	if diagAfter.(map[string]any)["indexing"] == true {
		t.Fatalf("expected indexing cleared after $/progress end, got: %+v", diagAfter)
	}
}
