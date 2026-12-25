package gateway_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestInitializeInstructions(t *testing.T) {
	srv, err := gateway.New(gateway.Config{
		Root:         t.TempDir(),
		PublicURL:    "http://127.0.0.1:8080",
		TrustedProxy: true,
		UnixSocket:   "/tmp/test-mcp.sock",
	})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer srv.Close()

	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", body)
	req = req.WithContext(gateway.WithUnixSocketConn(req.Context()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal initialize response: %v", err)
	}

	got := resp.Result.Instructions
	if got == "" {
		t.Fatal("expected non-empty initialize instructions")
	}
	if len(got) >= 1200 {
		t.Errorf("initialize instructions too large: %d bytes (want < 1200)", len(got))
	}
	if strings.Contains(got, "team_board") {
		t.Errorf("initialize instructions must omit team_board, got:\n%s", got)
	}

	requiredSnippets := []string{
		"file_read(path, start_line?, end_line?, max_lines=400)",
		"file_edit(path, old_text, new_text | edits[])",
		"file_write(path, content, expected_sha256?)",
		"file_search(pattern|query, path?, regex=false)",
		"file_tree(path?, max_depth=3)",
		"repo_map(path?, max_depth=3)",
		"git_ops(action=status|diff|log|show|blame|branch|commit|push|pull, repo_path?)",
		"shell_exec(command, cwd?, timeout_sec?)",
		"test_run(repo_path?, command?, target?, filter?)",
		"job_start(command, cwd?, dedupe_key?)",
		"job_inspect(job_id?, mode=full|progress)",
		"job_control(action=stop|kill|wait, job_id)",
		"context_mode(action=query|read_range|list|get, entry_id?, query?)",
		"lsp_query(action=definition|references|hover|symbols|diagnostics|format|rename, path)",
		"workspace_bootstrap(path?)",
		"session_handoff(repo_path?)",
		"Execution: code_run=scripts/bg, shell_exec=short shell, job_start=managed bg.",
		"Code intel: file_search=text/regex, repo_map=tree+sigs, lsp_query=type-checked symbols/diagnostics.",
		"Discovery: describe(compact=true) includes args_hint; describe(names=[...]) fetches multiple schemas in 1 call.",
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(got, want) {
			t.Errorf("initialize instructions missing %q", want)
		}
	}
}
