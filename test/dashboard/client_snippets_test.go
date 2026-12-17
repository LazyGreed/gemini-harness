package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/clientcfg"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
)

func TestConnectionsClientSnippetsEndpointsAndShell(t *testing.T) {
	const host = "127.0.0.1:8765"
	ctrl := newFakeController()
	dash, err := dashboard.NewWithActions(host, ctrl, func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test", WorkspaceRoot: "/tmp/ws"}
	}, &dashboard.Actions{})
	if err != nil {
		t.Fatalf("NewWithActions: %v", err)
	}

	// Verify Connections page includes the snippet panel without adding new nav tabs.
	pageReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/connections", nil)
	pageReq.RemoteAddr = "127.0.0.1:54321"
	pageW := httptest.NewRecorder()
	dash.ServeHTTP(pageW, pageReq)
	if pageW.Code != http.StatusOK {
		t.Fatalf("GET /connections = %d, want 200", pageW.Code)
	}
	html := pageW.Body.String()
	for _, needle := range []string{`id="client-snippets-panel"`, `id="client-snippet-target"`, `id="btn-client-copy"`} {
		if !strings.Contains(html, needle) {
			t.Fatalf("GET /connections missing %s", needle)
		}
	}
	if count := strings.Count(html, `class="nav-btn"`); count != 7 {
		t.Fatalf("RFC-0003/RFC-0007 nav tab count = %d, want 7 (6 core + optional teamboard)", count)
	}

	// GET /api/connections/clients lists all 11 targets.
	listReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/connections/clients", nil)
	listReq.RemoteAddr = "127.0.0.1:54321"
	listW := httptest.NewRecorder()
	dash.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK {
		t.Fatalf("GET /api/connections/clients = %d, want 200", listW.Code)
	}
	var listResp struct {
		OK      bool                   `json:"ok"`
		Clients []clientcfg.TargetInfo `json:"clients"`
	}
	if err := json.Unmarshal(listW.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal clients response: %v", err)
	}
	if !listResp.OK || len(listResp.Clients) != 11 {
		t.Fatalf("unexpected clients response: ok=%t len=%d", listResp.OK, len(listResp.Clients))
	}

	// GET /api/connections/client-snippet renders target snippets accurately.
	for _, tc := range []struct {
		query   string
		contain string
	}{
		{"target=pi&transport=stdio&scope=project", `"directTools"`},
		{"target=codex&transport=http&scope=user", `bearer_token_env_var = "GEMINI_HARNESS_BEARER_TOKEN"`},
		{"target=antigravity&transport=http&url=http://127.0.0.1:8765/mcp", `"serverUrl"`},
		{"target=claude-web", "OAuth 2.1"},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/connections/client-snippet?"+tc.query, nil)
		req.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/connections/client-snippet?%s = %d, want 200 (body=%s)", tc.query, w.Code, w.Body.String())
		}
		var resp struct {
			OK      bool                   `json:"ok"`
			Snippet clientcfg.RenderResult `json:"snippet"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal snippet for %s: %v", tc.query, err)
		}
		if !resp.OK || !strings.Contains(resp.Snippet.Snippet, tc.contain) {
			t.Fatalf("snippet for %s missing %q: %+v", tc.query, tc.contain, resp)
		}
	}

	// Invalid target returns 400.
	badReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/connections/client-snippet?target=invalid", nil)
	badReq.RemoteAddr = "127.0.0.1:54321"
	badW := httptest.NewRecorder()
	dash.ServeHTTP(badW, badReq)
	if badW.Code != http.StatusBadRequest {
		t.Fatalf("invalid target status = %d, want 400", badW.Code)
	}

	// POST returns 405.
	postReq := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/connections/client-snippet", nil)
	postReq.RemoteAddr = "127.0.0.1:54321"
	postW := httptest.NewRecorder()
	dash.ServeHTTP(postW, postReq)
	if postW.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST client-snippet status = %d, want 405", postW.Code)
	}
}
