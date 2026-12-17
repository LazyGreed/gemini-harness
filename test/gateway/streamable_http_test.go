package gateway_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestStreamableHTTPGetDeleteAcceptAndProtocolVersion(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]
	localHeaders := map[string]string{
		"Host":       "localhost:8765",
		"RemoteAddr": "127.0.0.1:49439",
	}

	// 1. Unauthenticated GET and DELETE must return 401 with WWW-Authenticate challenge.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		w := request(s, method, "/mcp", "", map[string]string{
			"Host":       "localhost:8765",
			"RemoteAddr": "127.0.0.1:49439",
			"Accept":     "text/event-stream",
		})
		expectStatus(t, w, http.StatusUnauthorized)
		if !strings.Contains(w.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Fatalf("%s /mcp without auth missing WWW-Authenticate Bearer challenge", method)
		}
	}

	// 2. Authenticated DELETE /mcp returns 204 No Content.
	delW := request(s, http.MethodDelete, "/mcp", "", map[string]string{
		"Authorization":        "Bearer " + bearer,
		"Host":                 "localhost:8765",
		"RemoteAddr":           "127.0.0.1:49439",
		"MCP-Protocol-Version": "2024-11-05",
	})
	expectStatus(t, delW, http.StatusNoContent)

	// 3. Authenticated GET /mcp without Accept: text/event-stream returns 405.
	getNoSSE := request(s, http.MethodGet, "/mcp", "", map[string]string{
		"Authorization": "Bearer " + bearer,
		"Host":          "localhost:8765",
		"RemoteAddr":    "127.0.0.1:49439",
		"Accept":        "application/json",
	})
	expectStatus(t, getNoSSE, http.StatusMethodNotAllowed)

	// 4. Authenticated GET /mcp with Accept: text/event-stream opens keepalive SSE stream
	// and receives notifications/tools/list_changed until context cancellation.
	ts := httptest.NewServer(s)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2024-11-05")

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /mcp SSE failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp SSE status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("GET /mcp SSE Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading initial keepalive line: %v", err)
	}
	if !strings.HasPrefix(firstLine, ": keepalive") {
		t.Fatalf("initial SSE line = %q, want : keepalive", firstLine)
	}

	// Trigger a tools/list_changed notification and verify it arrives on the GET SSE stream.
	s.NotifyToolsListChanged()
	var gotNotify bool
	for range 10 {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading notification line: %v", err)
		}
		if strings.Contains(line, `"notifications/tools/list_changed"`) {
			gotNotify = true
			break
		}
	}
	if !gotNotify {
		t.Fatal("did not receive notifications/tools/list_changed on GET /mcp SSE stream")
	}
	cancel()

	// 5. POST /mcp accepts application/json only, text/event-stream only, and 2024-11-05 header.
	pingBody := `{"jsonrpc":"2.0","method":"ping","id":1}`
	for _, accept := range []string{"application/json", "text/event-stream", "application/json, text/event-stream"} {
		h := map[string]string{
			"Host":                 localHeaders["Host"],
			"RemoteAddr":           localHeaders["RemoteAddr"],
			"Accept":               accept,
			"MCP-Protocol-Version": "2024-11-05",
		}
		expectStatus(t, mcpTestRequest(s, bearer, pingBody, h), http.StatusOK)
	}

	// initialize with 2024-11-05 echoes 2024-11-05.
	initW := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2024-11-05"}}`, localHeaders)
	expectStatus(t, initW, http.StatusOK)
	if !strings.Contains(initW.Body.String(), `"protocolVersion":"2024-11-05"`) {
		t.Fatalf("initialize did not negotiate 2024-11-05: %s", initW.Body.String())
	}

	// 6. CORS preflight for Claude origins includes DELETE, Mcp-Session-Id, Last-Event-ID.
	for _, origin := range []string{"https://claude.ai", "https://claude.com"} {
		preflight := request(s, http.MethodOptions, "/mcp", "", map[string]string{
			"Origin":                        origin,
			"Access-Control-Request-Method": http.MethodDelete,
		})
		expectStatus(t, preflight, http.StatusNoContent)
		if got := preflight.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Fatalf("ACAO = %q, want %q", got, origin)
		}
		if got := preflight.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "DELETE") || !strings.Contains(got, "GET") {
			t.Fatalf("ACAM = %q, want GET and DELETE", got)
		}
		acah := preflight.Header().Get("Access-Control-Allow-Headers")
		if !strings.Contains(acah, "Mcp-Session-Id") || !strings.Contains(acah, "Last-Event-ID") {
			t.Fatalf("ACAH = %q, want Mcp-Session-Id and Last-Event-ID", acah)
		}
		if got := preflight.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "Mcp-Session-Id") {
			t.Fatalf("ACEH = %q, want Mcp-Session-Id", got)
		}
	}

	// 7. /.well-known/oauth-authorization-server/mcp alias returns identical metadata.
	baseMeta := response[map[string]any](t, request(s, http.MethodGet, "/.well-known/oauth-authorization-server", "", nil), http.StatusOK)
	aliasMeta := response[map[string]any](t, request(s, http.MethodGet, "/.well-known/oauth-authorization-server/mcp", "", nil), http.StatusOK)
	if baseMeta["issuer"] != aliasMeta["issuer"] || baseMeta["token_endpoint"] != aliasMeta["token_endpoint"] {
		t.Fatalf("authorization-server/mcp metadata mismatch: base=%v alias=%v", baseMeta, aliasMeta)
	}
}
