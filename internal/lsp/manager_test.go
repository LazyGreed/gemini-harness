package lsp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLSPManagerDiscoveryAndConfinement(t *testing.T) {
	root := t.TempDir()
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	res, err := m.Call(context.Background(), "lsp_query", map[string]any{"action": "servers"})
	if err != nil {
		t.Fatal(err)
	}
	rm := res.(map[string]any)
	servers := rm["servers"].([]ServerStatus)
	if len(servers) == 0 {
		t.Fatal("expected non-empty language server catalog")
	}

	// Reject path traversal.
	for _, bad := range []string{"../etc/passwd", "/etc/passwd"} {
		if _, err := m.Call(context.Background(), "lsp_query", map[string]any{"action": "definition", "path": bad}); err == nil {
			t.Fatalf("expected path %q to be rejected", bad)
		}
	}

	// Stop on empty manager returns 0 cleanly.
	stopRes, err := m.Call(context.Background(), "lsp_query", map[string]any{"action": "stop"})
	if err != nil || stopRes.(map[string]any)["stopped"].(int) != 0 {
		t.Fatalf("unexpected stop result: %v %v", stopRes, err)
	}
}

func TestLSPMockServerRoundTrip(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "demo.py")
	if err := os.WriteFile(src, []byte("def greet():\n    return 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Minimal mock JSON-RPC LSP server written in python3.
	mockBin := filepath.Join(root, "mock-lsp.py")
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
        uri = msg["params"]["textDocument"]["uri"]
        send({"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": {"uri": uri, "diagnostics": [{"message": "ok-diag"}]}})
    elif method == "textDocument/hover":
        send({"jsonrpc": "2.0", "id": mid, "result": {"contents": "def greet() -> int"}})
    elif method == "textDocument/documentSymbol":
        send({"jsonrpc": "2.0", "id": mid, "result": [{"name": "greet", "kind": 12}]})
    elif mid is not None:
        send({"jsonrpc": "2.0", "id": mid, "result": []})
`
	if err := os.WriteFile(mockBin, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}

	c, err := startClient(context.Background(), serverSpec{Language: "python", Binary: mockBin}, mockBin, root, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()

	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.clients["python:"+m.root] = c

	hoverRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "hover", "path": "demo.py", "line": 1, "character": 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	hm := hoverRes.(map[string]any)["result"].(map[string]any)
	if hm["contents"] != "def greet() -> int" {
		t.Fatalf("unexpected hover result: %v", hm)
	}

	diagRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "diagnostics", "path": "demo.py",
	})
	if err != nil {
		t.Fatal(err)
	}
	diags := diagRes.(map[string]any)["diagnostics"].([]any)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic, got %v", diags)
	}
}
