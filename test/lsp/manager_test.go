package lsp_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func fileURI(abs string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	return u.String()
}

func TestLSPManagerDiscoveryAndConfinement(t *testing.T) {
	root := t.TempDir()
	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	res, err := m.Call(context.Background(), "lsp_query", map[string]any{"action": "servers"})
	if err != nil {
		t.Fatal(err)
	}
	rm := res.(map[string]any)
	servers := rm["servers"].([]lsp.ServerStatus)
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
	testutil.WriteFile(t, src, "def greet():\n    return 42\n")

	mockBin := filepath.Join(t.TempDir(), "mock-lsp.py")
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
	testutil.WriteFileMode(t, mockBin, []byte(mockScript), 0o755)

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetAllowedServerCmds([]string{mockBin})

	hoverRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "hover", "path": "demo.py", "line": 1, "character": 5,
		"server_cmd": mockBin, "language": "python",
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
		"server_cmd": mockBin, "language": "python",
	})
	if err != nil {
		t.Fatal(err)
	}
	diags := diagRes.(map[string]any)["diagnostics"].([]any)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic, got %v", diags)
	}
}

func TestLSPApplyFileTextEditsUTF16AndFileMode(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "khmer_emoji.py")
	initial := "msg = \"សួស្តី\" + old_var\nrocket = \"🚀\" + old_var\n"
	testutil.WriteFileMode(t, path, []byte(initial), 0o755)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}

	mockBin := filepath.Join(t.TempDir(), "mock-format-lsp.py")
	// Line 0: `msg = "` (7) + `សួស្តី` (6 BMP runes = 6 UTF-16 units) + `" + ` (4) = 17.
	// Line 1: `rocket = "` (10) + `🚀` (1 supplementary rune = 2 UTF-16 units) + `" + ` (4) = 16.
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
    elif method == "textDocument/formatting":
        send({"jsonrpc": "2.0", "id": mid, "result": [
            {"range": {"start": {"line": 0, "character": 17}, "end": {"line": 0, "character": 24}}, "newText": "new_var"},
            {"range": {"start": {"line": 1, "character": 16}, "end": {"line": 1, "character": 23}}, "newText": "new_var"},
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

	if _, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "format", "path": "khmer_emoji.py",
		"server_cmd": mockBin, "language": "python",
	}); err != nil {
		t.Fatal(err)
	}

	got := testutil.ReadFile(t, path)
	want := "msg = \"សួស្តី\" + new_var\nrocket = \"🚀\" + new_var\n"
	if got != want {
		t.Fatalf("UTF-16 edit mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("expected file mode 0755 preserved, got %o", st.Mode().Perm())
	}
}

func TestLSPApplyWorkspaceEditHostModeAndHarnessBlock(t *testing.T) {
	root := t.TempDir()
	harnessDir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(harnessDir, "secret.py")
	testutil.WriteFileMode(t, secretFile, []byte("x = 1\n"), 0o600)
	symlinkToSecret := filepath.Join(root, "link_secret.py")
	if err := os.Symlink(secretFile, symlinkToSecret); err != nil {
		t.Fatal(err)
	}
	anchorFile := filepath.Join(root, "anchor.py")
	testutil.WriteFile(t, anchorFile, "x = 1\n")

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "ext.py")
	testutil.WriteFile(t, outsideFile, "old = 1\n")

	mockBin := filepath.Join(t.TempDir(), "mock-rename-lsp.py")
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
    elif method == "textDocument/rename":
        target_uri = msg["params"]["newName"]
        send({"jsonrpc": "2.0", "id": mid, "result": {
            "changes": {
                target_uri: [{"range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 3}}, "newText": "new"}]
            }
        }})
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

	ctx := context.Background()
	renameTarget := func(uri string) (any, error) {
		return m.Call(ctx, "lsp_query", map[string]any{
			"action":     "rename",
			"path":       "anchor.py",
			"new_name":   uri,
			"server_cmd": mockBin,
			"language":   "python",
		})
	}

	// Confined mode rejects outside file.
	if _, err := renameTarget(fileURI(outsideFile)); err == nil {
		t.Fatal("expected confined mode to reject workspace edit outside root")
	}

	// Host mode allows outside file.
	m.SetHostMode(func() bool { return true })
	res, err := renameTarget(fileURI(outsideFile))
	if err != nil {
		t.Fatalf("expected host mode workspace edit to succeed, got %v", err)
	}
	changed := res.(map[string]any)["files_changed"].([]string)
	if len(changed) != 1 {
		t.Fatalf("expected 1 changed file, got %v", changed)
	}
	if gotExt := testutil.ReadFile(t, outsideFile); gotExt != "new = 1\n" {
		t.Fatalf("unexpected outside file content: %q", gotExt)
	}

	// Host mode still blocks .harness directly and via symlink.
	for _, blocked := range []string{secretFile, symlinkToSecret} {
		if _, err := renameTarget(fileURI(blocked)); err == nil {
			t.Fatalf("expected .harness edit %q to be blocked in host mode", blocked)
		}
	}
}

func TestLSPCrashedClientRespawnAndSnapshot(t *testing.T) {
	binDir := t.TempDir()
	mockRuff := filepath.Join(binDir, "ruff")
	mockScript := `#!/usr/bin/env python3
import sys, json, os

def send(obj):
    raw = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii") + raw)
    sys.stdout.buffer.flush()

pid = os.getpid()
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
        send({"jsonrpc": "2.0", "id": mid, "result": {"contents": f"pid:{pid}"}})
    elif mid is not None:
        send({"jsonrpc": "2.0", "id": mid, "result": []})
`
	testutil.WriteFileMode(t, mockRuff, []byte(mockScript), 0o755)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	root := t.TempDir()
	src := filepath.Join(root, "app.py")
	testutil.WriteFile(t, src, "def hello():\n    return 1\n")

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	res1, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "hover", "path": "app.py", "line": 1, "character": 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	pid1 := res1.(map[string]any)["result"].(map[string]any)["contents"].(string)
	if !strings.HasPrefix(pid1, "pid:") {
		t.Fatalf("unexpected hover contents: %q", pid1)
	}
	pidNum, err := strconv.Atoi(strings.TrimPrefix(pid1, "pid:"))
	if err != nil {
		t.Fatalf("parse pid %q: %v", pid1, err)
	}

	foundRunning := false
	for _, st := range m.Snapshot() {
		if st.Language == "python" && st.Running {
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Fatal("expected Snapshot to report python server as running")
	}

	proc, err := os.FindProcess(pidNum)
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}

	// Wait for readLoop to reap and evict the crashed client.
	testutil.WaitUntil(t, 3*time.Second, "crashed LSP client evicted from Snapshot", func() bool {
		for _, st := range m.Snapshot() {
			if st.Language == "python" && st.Running {
				return false
			}
		}
		return true
	})

	// Subsequent query must respawn cleanly with a new process PID.
	res2, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action": "hover", "path": "app.py", "line": 1, "character": 5,
	})
	if err != nil {
		t.Fatalf("expected crashed LSP server to respawn cleanly, got err: %v", err)
	}
	pid2 := res2.(map[string]any)["result"].(map[string]any)["contents"].(string)
	if pid2 == pid1 {
		t.Fatalf("expected respawned LSP server with new PID, got same %q", pid2)
	}
}

const fakeDiagnosticsServer = `#!/usr/bin/env python3
import sys, json, os

def send(obj):
    raw = json.dumps(obj).encode("utf-8")
    sys.stdout.buffer.write(f"Content-Length: {len(raw)}\r\n\r\n".encode("ascii") + raw)
    sys.stdout.buffer.flush()

cwd = os.getcwd()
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
    elif method in ("textDocument/didOpen", "textDocument/didChange"):
        td = msg["params"]["textDocument"]
        uri = td["uri"]
        if method == "textDocument/didOpen":
            text = td.get("text", "")
        else:
            text = msg["params"]["contentChanges"][0]["text"]
        state = "bad" if "bad" in text else "clean"
        send({"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": {"uri": uri, "diagnostics": [{"message": state + ":" + os.path.basename(cwd)}]}})
    elif mid is not None:
        send({"jsonrpc": "2.0", "id": mid, "result": []})
`

func installFakeDiagnosticsServer(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	testutil.WriteFileMode(t, filepath.Join(binDir, "ruff"), []byte(fakeDiagnosticsServer), 0o755)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
}

func TestLSPDiagnosticsForFileFreshAfterEdit(t *testing.T) {
	installFakeDiagnosticsServer(t)
	root := t.TempDir()
	src := filepath.Join(root, "app.py")
	testutil.WriteFile(t, src, "good = 1\n")

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := context.Background()

	diag, err := m.DiagnosticsForFile(ctx, "app.py")
	if err != nil {
		t.Fatal(err)
	}
	if diag.Language != "python" || !strings.HasPrefix(diag.URI, "file://") || len(diag.Diagnostics) != 1 {
		t.Fatalf("unexpected diagnostics result: %+v", diag)
	}
	if msg := diag.Diagnostics[0].(map[string]any)["message"]; msg != "clean:"+filepath.Base(root) {
		t.Fatalf("unexpected initial diagnostic: %v", msg)
	}

	// A post-edit fetch must wait for the new publish, not the cached result.
	testutil.WriteFile(t, src, "bad = 1\n")
	diag, err = m.DiagnosticsForFile(ctx, "app.py")
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.Diagnostics) != 1 {
		t.Fatalf("expected one fresh diagnostic, got %+v", diag.Diagnostics)
	}
	if msg := diag.Diagnostics[0].(map[string]any)["message"]; msg != "bad:"+filepath.Base(root) {
		t.Fatalf("expected fresh post-edit diagnostic, got %v", msg)
	}

	if _, err := m.DiagnosticsForFile(ctx, "../secret.py"); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
}

func TestLSPDiagnosticsForFileMultiRoot(t *testing.T) {
	installFakeDiagnosticsServer(t)
	root := t.TempDir()
	for _, sub := range []string{"subA", "subB"} {
		dir := filepath.Join(root, sub)
		testutil.WriteFile(t, filepath.Join(dir, "pyproject.toml"), "[project]\nname = \""+sub+"\"\n")
		testutil.WriteFile(t, filepath.Join(dir, "app.py"), "value = 1\n")
	}
	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := context.Background()

	for _, sub := range []string{"subA", "subB"} {
		diag, err := m.DiagnosticsForFile(ctx, filepath.Join(sub, "app.py"))
		if err != nil {
			t.Fatalf("%s diagnostics failed: %v", sub, err)
		}
		if len(diag.Diagnostics) != 1 {
			t.Fatalf("%s expected one diagnostic, got %+v", sub, diag.Diagnostics)
		}
		if msg := diag.Diagnostics[0].(map[string]any)["message"]; msg != "clean:"+sub {
			t.Fatalf("%s used the wrong project root: %v", sub, msg)
		}
	}

	roots := map[string]bool{}
	for _, st := range m.Snapshot() {
		if st.Language == "python" && st.Running {
			roots[st.Root] = true
		}
	}
	for _, sub := range []string{"subA", "subB"} {
		if !roots[sub] {
			t.Fatalf("expected a running python client for %s, got %+v", sub, roots)
		}
	}
}

func TestServerStatusOmitsZeroStartedAt(t *testing.T) {
	installFakeDiagnosticsServer(t)
	root := t.TempDir()
	testutil.WriteFile(t, filepath.Join(root, "app.py"), "ok = 1\n")
	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	snaps := m.Snapshot()
	raw, err := json.Marshal(snaps)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "0001-01-01T00:00:00Z") {
		t.Fatalf("unavailable/stopped server serialized zero timestamp: %s", string(raw))
	}
	if strings.Contains(string(raw), `"started_at"`) {
		t.Fatalf("expected started_at to be omitted when not running: %s", string(raw))
	}

	// Start a real mock server and verify running status serializes started_at.
	if _, err := m.DiagnosticsForFile(context.Background(), "app.py"); err != nil {
		t.Fatal(err)
	}
	var runningStatus *lsp.ServerStatus
	for _, st := range m.Snapshot() {
		if st.Language == "python" && st.Running {
			stCopy := st
			runningStatus = &stCopy
		}
	}
	if runningStatus == nil || runningStatus.StartedAt == nil || runningStatus.StartedAt.IsZero() {
		t.Fatalf("expected running server to have non-zero StartedAt, got %+v", runningStatus)
	}
	runningRaw, err := json.Marshal(runningStatus)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"started_at"`) && !strings.Contains(string(runningRaw), `"started_at"`) {
		t.Fatalf("expected running server JSON to include started_at: %s", string(runningRaw))
	}
}
