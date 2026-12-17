package lsp_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestResolveCustomSpecRejectsArbitraryCommands(t *testing.T) {
	root := t.TempDir()
	mainGo := filepath.Join(root, "main.go")
	if err := os.WriteFile(mainGo, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	marker := filepath.Join(root, "lsp_ran.marker")

	// 1. Absolute path to arbitrary host binary (e.g. /usr/bin/touch) must be rejected and never executed.
	_, err = m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "symbols",
		"path":       "main.go",
		"server_cmd": "/usr/bin/touch " + marker,
	})
	if err == nil {
		t.Fatal("expected /usr/bin/touch server_cmd to be rejected")
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("arbitrary binary executed; marker exists: %v", statErr)
	}

	// 2. Bare non-LSP binaries on PATH must be rejected.
	for _, cmd := range []string{
		"touch " + marker,
		"sh -c true",
		"python3 -c pass",
		"ruff check --fix",
		"gopls\n--version",
	} {
		if _, err := m.Call(context.Background(), "lsp_query", map[string]any{
			"action":     "symbols",
			"path":       "main.go",
			"server_cmd": cmd,
		}); err == nil {
			t.Fatalf("expected server_cmd %q to be rejected", cmd)
		}
	}

	// 3. Path-based executable with an allowlisted basename (/tmp/.../gopls) must be rejected without override.
	fakeGoplsDir := t.TempDir()
	fakeGopls := filepath.Join(fakeGoplsDir, "gopls")
	if err := os.WriteFile(fakeGopls, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "symbols",
		"path":       "main.go",
		"server_cmd": fakeGopls,
	}); err == nil {
		t.Fatalf("expected path-based %q to be rejected without configured override", fakeGopls)
	}

	// 4. Workspace-local hijacked allowlisted binary on PATH must be rejected without override.
	wsGopls := filepath.Join(root, "gopls")
	if err := os.WriteFile(wsGopls, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "symbols",
		"path":       "main.go",
		"server_cmd": "gopls",
	}); err == nil || !strings.Contains(err.Error(), "resolved inside workspace") {
		t.Fatalf("expected workspace-local gopls on PATH to be rejected, got: %v", err)
	}
}

func TestServerCmdConfiguredOverrideAndExecGuard(t *testing.T) {
	root := t.TempDir()
	mainPy := filepath.Join(root, "demo.py")
	if err := os.WriteFile(mainPy, []byte("x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mockBin := filepath.Join(t.TempDir(), "mock-lsp.sh")
	marker := filepath.Join(root, "should_not_run.marker")
	script := "#!/bin/sh\ntouch " + marker + "\nexit 1\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := lsp.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Explicitly allow mockBin, then block via execGuard (e.g. emergency stop / execution policy).
	m.SetAllowedServerCmds([]string{mockBin})

	m.SetExecGuard(func(binary string, args []string) error {
		return errors.New("emergency stop active")
	})
	_, err = m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "symbols",
		"path":       "demo.py",
		"server_cmd": mockBin,
	})
	if err == nil || !strings.Contains(err.Error(), "emergency stop active") {
		t.Fatalf("expected execGuard to block spawning, got: %v", err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("execGuard failed to prevent binary launch; marker exists: %v", statErr)
	}
}

func TestSnippetReaderConfinesWorkspaceAndBlocksProtectedPaths(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()

	// Legitimate workspace file.
	allowedFile := filepath.Join(root, "pkg", "ok.go")
	if err := os.MkdirAll(filepath.Dir(allowedFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allowedFile, []byte("package pkg\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Protected files inside workspace (.harness, .git, .wt).
	harnessFile := filepath.Join(root, ".harness", "private", "secret.txt")
	gitFile := filepath.Join(root, ".git", "config")
	wtFile := filepath.Join(root, ".wt", "work1", "secret.go")
	for _, item := range []struct {
		path string
		body string
	}{
		{harnessFile, "HARNESS_SECRET_LINE\n"},
		{gitFile, "GIT_SECRET_LINE\n"},
		{wtFile, "WT_SECRET_LINE\n"},
	} {
		if err := os.MkdirAll(filepath.Dir(item.path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(item.path, []byte(item.body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Outside-workspace file.
	outsideFile := filepath.Join(outsideDir, "outside_secret.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_SECRET_LINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlinks inside workspace pointing outside and into .harness.
	escapeLink := filepath.Join(root, "escape_link.go")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}
	harnessLink := filepath.Join(root, "harness_link.go")
	if err := os.Symlink(harnessFile, harnessLink); err != nil {
		t.Fatal(err)
	}

	makeLoc := func(p string, line0 int) map[string]any {
		return map[string]any{
			"uri": fileURI(p),
			"range": map[string]any{
				"start": map[string]any{"line": line0, "character": 0},
				"end":   map[string]any{"line": line0, "character": 5},
			},
		}
	}

	locsPayload, err := json.Marshal([]map[string]any{
		makeLoc(allowedFile, 1),
		makeLoc(harnessFile, 0),
		makeLoc(gitFile, 0),
		makeLoc(wtFile, 0),
		makeLoc(outsideFile, 0),
		makeLoc(escapeLink, 0),
		makeLoc(harnessLink, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	symsPayload, err := json.Marshal([]map[string]any{
		{"name": "ok", "kind": 12, "location": makeLoc(allowedFile, 1)},
		{"name": "harness", "kind": 12, "location": makeLoc(harnessFile, 0)},
		{"name": "outside", "kind": 12, "location": makeLoc(outsideFile, 0)},
		{"name": "escape", "kind": 12, "location": makeLoc(escapeLink, 0)},
	})
	if err != nil {
		t.Fatal(err)
	}

	mockBin := filepath.Join(t.TempDir(), "mock-lsp-security.py")
	mockScript := `#!/usr/bin/env python3
import sys, json

LOCS = ` + string(locsPayload) + `
SYMS = ` + string(symsPayload) + `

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
    elif method == "textDocument/definition":
        send({"jsonrpc": "2.0", "id": mid, "result": LOCS})
    elif method == "workspace/symbol":
        send({"jsonrpc": "2.0", "id": mid, "result": SYMS})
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

	defRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "definition",
		"path":       "pkg/ok.go",
		"line":       2,
		"character":  5,
		"server_cmd": mockBin,
		"language":   "go",
	})
	if err != nil {
		t.Fatalf("definition call failed: %v", err)
	}
	defMap := defRes.(map[string]any)
	locs := defMap["result"].([]lsp.NormalizedLocation)
	if len(locs) != 7 {
		t.Fatalf("expected 7 locations, got %d", len(locs))
	}
	if locs[0].Snippet != "func Hello() {}" {
		t.Fatalf("expected valid workspace snippet, got %q", locs[0].Snippet)
	}
	for i := 1; i < len(locs); i++ {
		if locs[i].Snippet != "" {
			t.Fatalf("location[%d] (%s) leaked snippet %q", i, locs[i].Path, locs[i].Snippet)
		}
	}

	symRes, err := m.Call(context.Background(), "lsp_query", map[string]any{
		"action":     "symbols",
		"query":      "ok",
		"server_cmd": mockBin,
		"language":   "go",
	})
	if err != nil {
		t.Fatalf("workspace_symbols call failed: %v", err)
	}
	symMap := symRes.(map[string]any)
	syms := symMap["symbols"].([]lsp.NormalizedSymbol)
	if len(syms) != 4 {
		t.Fatalf("expected 4 symbols, got %d", len(syms))
	}
	if syms[0].Snippet != "func Hello() {}" {
		t.Fatalf("expected valid symbol snippet, got %q", syms[0].Snippet)
	}
	for i := 1; i < len(syms); i++ {
		if syms[i].Snippet != "" {
			t.Fatalf("symbol[%d] (%s) leaked snippet %q", i, syms[i].Name, syms[i].Snippet)
		}
	}
}
