package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func parseSSEEvents(t *testing.T, body string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		if !strings.HasPrefix(block, "data: ") {
			t.Fatalf("unexpected SSE block without data prefix: %q", block)
		}
		raw := strings.TrimPrefix(block, "data: ")
		var msg map[string]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&msg); err != nil {
			t.Fatalf("decode SSE JSON event %q: %v", raw, err)
		}
		events = append(events, msg)
	}
	return events
}

func TestMCPInitializeInstructions(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	w := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, localHeaders)
	initResp := response[struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}](t, w, http.StatusOK)

	instr := initResp.Result.Instructions
	if len(instr) == 0 {
		t.Fatal("initialize instructions must not be empty")
	}
	if len(instr) > 1200 {
		t.Fatalf("initialize instructions too large: %d bytes (limit 1200)", len(instr))
	}
	for _, want := range []string{
		"file_read(path, start_line?, end_line?, max_lines=400)",
		"file_edit(path, old_text, new_text | edits[])",
		"file_search(pattern|query, path?, regex=false)",
		"file_tree(path?, max_depth=3)",
		"git_ops(action=status|diff|log|show|blame|branch|commit|push|pull, repo_path?)",
		"shell_exec(command, cwd?, timeout_sec?)",
		"test_run(repo_path?, command?, target?, filter?)",
		"workspace_bootstrap(path?)",
		"batch_read",
		"describe(names=[...])",
		"code_run(code, language?, background?)",
	} {
		if !strings.Contains(instr, want) {
			t.Errorf("initialize instructions missing %q\ngot:\n%s", want, instr)
		}
	}
}

func TestMCPProgressNotificationSSEStreaming(t *testing.T) {
	total := 2.0
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "long_op", ReadOnly: true}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			if !gateway.HasProgressReporter(ctx) {
				t.Error("expected active progress reporter in context")
			}
			gateway.ReportProgress(ctx, gateway.ProgressUpdate{Progress: 1, Total: &total, Message: "step one"})
			gateway.ReportProgress(ctx, gateway.ProgressUpdate{Progress: 2, Total: &total, Message: "step two"})
			return map[string]any{"ok": true, "done": true}, nil
		},
	})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	cases := []struct {
		name      string
		tokenJSON string
		wantToken string
	}{
		{name: "string token", tokenJSON: `"tok-abc"`, wantToken: "tok-abc"},
		{name: "numeric token", tokenJSON: `42`, wantToken: "42"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":"req-1","method":"tools/call","params":{"name":"long_op","arguments":{},"_meta":{"progressToken":` + tc.tokenJSON + `}}}`
			w := mcpTestRequest(s, bearer, body, localHeaders)
			expectStatus(t, w, http.StatusOK)
			if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
				t.Fatalf("Content-Type = %q, want text/event-stream", ct)
			}
			if cc := w.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Fatalf("Cache-Control = %q, want no-cache", cc)
			}
			events := parseSSEEvents(t, w.Body.String())
			if len(events) != 3 {
				t.Fatalf("got %d SSE events, want 3:\n%s", len(events), w.Body.String())
			}
			for i := range 2 {
				if events[i]["method"] != "notifications/progress" {
					t.Fatalf("event[%d] method = %v, want notifications/progress", i, events[i]["method"])
				}
				params := events[i]["params"].(map[string]any)
				var gotToken string
				switch v := params["progressToken"].(type) {
				case string:
					gotToken = v
				case json.Number:
					gotToken = v.String()
				}
				if gotToken != tc.wantToken {
					t.Fatalf("event[%d] progressToken = %q, want %q", i, gotToken, tc.wantToken)
				}
			}
			final := events[2]
			if final["id"] != "req-1" {
				t.Fatalf("final event id = %v, want req-1", final["id"])
			}
			if _, ok := final["result"].(map[string]any); !ok {
				t.Fatalf("final event missing result: %v", final)
			}
		})
	}
}

func TestMCPProgressStreamsBeforeCompletion(t *testing.T) {
	release := make(chan struct{})
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "heartbeat_op", ReadOnly: true}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			stop := gateway.StartProgressHeartbeat(ctx, 20*time.Millisecond, "heartbeat_op")
			defer stop("")
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			stop("done")
			return map[string]any{"ok": true}, nil
		},
	})
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	body := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"heartbeat_op","arguments":{},"_meta":{"progressToken":"live-1"}}}`
	resp, err := postMCP(context.Background(), srv.Client(), srv.URL, bearer, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	var gotFirstProgress bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"notifications/progress"`) {
			gotFirstProgress = true
			close(release)
			break
		}
	}
	if !gotFirstProgress {
		t.Fatal("did not receive live progress notification before releasing tool")
	}

	var gotFinalResult bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"result"`) {
			gotFinalResult = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading SSE stream: %v", err)
	}
	if !gotFinalResult {
		t.Fatal("did not receive final JSON-RPC result over SSE")
	}
}

type nonFlusherWriter struct {
	header http.Header
	code   int
	body   strings.Builder
}

func (n *nonFlusherWriter) Header() http.Header         { return n.header }
func (n *nonFlusherWriter) WriteHeader(statusCode int)  { n.code = statusCode }
func (n *nonFlusherWriter) Write(p []byte) (int, error) { return n.body.Write(p) }

func TestMCPProgressFallbackToJSON(t *testing.T) {
	var sawReporter bool
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "quick", ReadOnly: true}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			sawReporter = gateway.HasProgressReporter(ctx)
			gateway.ReportProgress(ctx, gateway.ProgressUpdate{Progress: 1, Message: "ignored"})
			return map[string]any{"ok": true}, nil
		},
	})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	t.Run("without progressToken", func(t *testing.T) {
		sawReporter = true
		w := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quick"}}`, localHeaders)
		expectStatus(t, w, http.StatusOK)
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if sawReporter {
			t.Fatal("progress reporter unexpectedly attached without progressToken")
		}
		var msg gateway.RPCMessage
		if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil || len(msg.Result) == 0 {
			t.Fatalf("expected JSON-RPC result, got: %s", w.Body.String())
		}
	})

	t.Run("without Accept text/event-stream", func(t *testing.T) {
		sawReporter = true
		req := httptest.NewRequest(http.MethodPost, "http://localhost:8765/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"quick","_meta":{"progressToken":"tok-no-sse"}}}`,
		))
		req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		// Omit Accept header so acceptsMCP passes but text/event-stream is not requested.
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		expectStatus(t, w, http.StatusOK)
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if sawReporter {
			t.Fatal("progress reporter unexpectedly attached without Accept: text/event-stream")
		}
	})

	t.Run("without http.Flusher", func(t *testing.T) {
		sawReporter = true
		req := httptest.NewRequest(http.MethodPost, "http://localhost:8765/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"quick","_meta":{"progressToken":"tok-no-flush"}}}`,
		))
		req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+bearer)
		nf := &nonFlusherWriter{header: make(http.Header)}
		s.ServeHTTP(nf, req)
		if nf.code != http.StatusOK {
			t.Fatalf("status = %d, want 200", nf.code)
		}
		if ct := nf.header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if sawReporter {
			t.Fatal("progress reporter unexpectedly attached without http.Flusher")
		}
	})
}
