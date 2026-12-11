package gateway_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestMCPToolsListChangedCapabilityAndLoggingSetLevel(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	initResp := response[struct {
		Result struct {
			Capabilities map[string]any `json:"capabilities"`
		} `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, localHeaders), http.StatusOK)

	toolsCap, ok := initResp.Result.Capabilities["tools"].(map[string]any)
	if !ok || toolsCap["listChanged"] != true {
		t.Fatalf("expected capabilities.tools.listChanged=true, got %#v", initResp.Result.Capabilities["tools"])
	}

	// logging/setLevel returns {} cleanly.
	logResp := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":2,"method":"logging/setLevel","params":{"level":"info"}}`, localHeaders)
	expectStatus(t, logResp, http.StatusOK)
	if got := logResp.Body.String(); got != `{"jsonrpc":"2.0","id":2,"result":{}}` {
		t.Fatalf("unexpected logging/setLevel response: %s", got)
	}

	// NotifyToolsListChanged increments counter and is nil-safe.
	var nilSrv *gateway.Server
	nilSrv.NotifyToolsListChanged()
	if nilSrv.ToolsListChangedCount() != 0 {
		t.Fatal("expected 0 count on nil server")
	}

	if got := s.ToolsListChangedCount(); got != 0 {
		t.Fatalf("initial ToolsListChangedCount = %d, want 0", got)
	}
	s.NotifyToolsListChanged()
	if got := s.ToolsListChangedCount(); got != 1 {
		t.Fatalf("ToolsListChangedCount after notify = %d, want 1", got)
	}
}

func TestMCPNotifyToolsListChangedEmitsOverSSE(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	var s *gateway.Server
	s = testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "reload_ext", ReadOnly: false}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return map[string]any{"ok": true}, nil
		},
	})
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)

	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	body := `{"jsonrpc":"2.0","id":"r1","method":"tools/call","params":{"name":"reload_ext","arguments":{},"_meta":{"progressToken":"tok-reload"}}}`
	doneReq := make(chan *http.Response, 1)
	go func() {
		resp, err := postMCP(context.Background(), srv.Client(), srv.URL, bearer, body)
		if err != nil {
			doneReq <- nil
			return
		}
		doneReq <- resp
	}()

	<-started
	s.NotifyToolsListChanged()
	close(release)

	resp := <-doneReq
	if resp == nil {
		t.Fatal("SSE request failed")
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	var sawListChanged, sawResult bool
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			if strings.Contains(line, `"method":"notifications/tools/list_changed"`) {
				sawListChanged = true
			}
			if strings.Contains(line, `"id":"r1"`) && strings.Contains(line, `"result"`) {
				sawResult = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading SSE stream: %v", err)
	}
	if !sawListChanged {
		t.Fatal("expected notifications/tools/list_changed over active SSE stream")
	}
	if !sawResult {
		t.Fatal("expected final JSON-RPC result over SSE stream")
	}
	if got := s.ToolsListChangedCount(); got != 1 {
		t.Fatalf("ToolsListChangedCount = %d, want 1", got)
	}
}
