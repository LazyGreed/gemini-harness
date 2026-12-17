package hub_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hub"
)

func TestHubClaudeOAuthCORSAndMetadataAlias(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.PublicURL = "https://hub.example.ts.net"
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 1. /.well-known/oauth-authorization-server/mcp alias returns same metadata as base endpoint.
	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		var meta map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if meta["issuer"] != "https://hub.example.ts.net" {
			t.Fatalf("%s issuer = %v, want https://hub.example.ts.net", path, meta["issuer"])
		}
	}

	// 2. Claude origins allowed with Streamable HTTP CORS headers (DELETE, Mcp-Session-Id, Last-Event-ID).
	for _, orig := range []string{"https://claude.ai", "https://claude.com"} {
		optReq := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1/mcp", nil)
		optReq.Header.Set("Origin", orig)
		optRec := httptest.NewRecorder()
		srv.ServeHTTP(optRec, optReq)
		if optRec.Code != http.StatusNoContent {
			t.Fatalf("OPTIONS for %q status = %d, want 204", orig, optRec.Code)
		}
		if got := optRec.Header().Get("Access-Control-Allow-Origin"); got != orig {
			t.Fatalf("ACAO for %q = %q", orig, got)
		}
		if got := optRec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "DELETE") {
			t.Fatalf("ACAM for %q = %q, missing DELETE", orig, got)
		}
		acah := optRec.Header().Get("Access-Control-Allow-Headers")
		if !strings.Contains(acah, "Mcp-Session-Id") || !strings.Contains(acah, "Last-Event-ID") {
			t.Fatalf("ACAH for %q = %q, missing Mcp-Session-Id or Last-Event-ID", orig, acah)
		}
		if got := optRec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "Mcp-Session-Id") {
			t.Fatalf("ACEH for %q = %q, missing Mcp-Session-Id", orig, got)
		}
	}

	// 3. Claude redirect URIs register via DCR and authorize with claudeai scope.
	for _, cb := range []string{
		"https://claude.ai/api/mcp/auth_callback",
		"https://claude.com/api/mcp/auth_callback",
	} {
		regBody := `{"client_name":"Claude","redirect_uris":["` + cb + `"],"token_endpoint_auth_method":"none"}`
		regReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
		regReq.Header.Set("Content-Type", "application/json")
		regRec := httptest.NewRecorder()
		srv.ServeHTTP(regRec, regReq)
		if regRec.Code != http.StatusCreated {
			t.Fatalf("register %q status = %d, body = %s", cb, regRec.Code, regRec.Body.String())
		}
		var regResp struct {
			ClientID string `json:"client_id"`
		}
		if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
			t.Fatalf("invalid register response: %s", regRec.Body.String())
		}

		sum := sha256.Sum256([]byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {regResp.ClientID},
			"redirect_uri":          {cb},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"scope":                 {"claudeai"},
			"state":                 {"st1"},
		}
		authReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/authorize?"+q.Encode(), nil)
		authRec := httptest.NewRecorder()
		srv.ServeHTTP(authRec, authReq)
		if authRec.Code != http.StatusOK {
			t.Fatalf("authorize %q with claudeai scope status = %d, body = %s", cb, authRec.Code, authRec.Body.String())
		}
	}
}
