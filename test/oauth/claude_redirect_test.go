package oauth_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func TestClaudeRedirectAndOriginAllowlist(t *testing.T) {
	validRedirects := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"https://claude.com/api/mcp/auth_callback",
		"https://CLAUDE.AI/api/mcp/auth_callback",
		"https://CLAUDE.COM/api/mcp/auth_callback?x=1",
	}
	for _, raw := range validRedirects {
		if _, ok := oauth.ClaudeRedirect(raw); !ok {
			t.Fatalf("ClaudeRedirect rejected valid URI %q", raw)
		}
		if _, ok := oauth.TrustedRedirect(raw); !ok {
			t.Fatalf("TrustedRedirect rejected valid Claude URI %q", raw)
		}
		if !oauth.IsTrustedRedirectURI(raw, false, false) {
			t.Fatalf("IsTrustedRedirectURI rejected valid Claude URI %q", raw)
		}
	}

	invalidRedirects := []string{
		"",
		"http://claude.ai/api/mcp/auth_callback",
		"http://claude.com/api/mcp/auth_callback",
		"https://claude.ai:443/api/mcp/auth_callback",
		"https://claude.com:8443/api/mcp/auth_callback",
		"https://claude.ai/api/mcp/auth_callback/extra",
		"https://claude.ai/api/mcp/other",
		"https://claude.ai/api/mcp/auth_callback#frag",
		"https://evil-claude.ai/api/mcp/auth_callback",
		"https://sub.claude.ai/api/mcp/auth_callback",
		"https://claude.ai@evil.example/api/mcp/auth_callback",
		"https://claude.ai/api/mcp/%2e%2e/auth_callback",
	}
	for _, raw := range invalidRedirects {
		if _, ok := oauth.ClaudeRedirect(raw); ok {
			t.Fatalf("ClaudeRedirect accepted invalid URI %q", raw)
		}
		if _, ok := oauth.TrustedRedirect(raw); ok {
			t.Fatalf("TrustedRedirect accepted invalid URI %q", raw)
		}
	}

	validOrigins := []string{
		"https://claude.ai",
		"https://claude.com",
		"https://CLAUDE.AI",
		"https://CLAUDE.COM",
	}
	for _, origin := range validOrigins {
		if !oauth.IsClaudeOrigin(origin) {
			t.Fatalf("IsClaudeOrigin rejected valid origin %q", origin)
		}
		if !oauth.IsTrustedOrigin(origin) {
			t.Fatalf("IsTrustedOrigin rejected valid Claude origin %q", origin)
		}
	}

	invalidOrigins := []string{
		"http://claude.ai",
		"http://claude.com",
		"https://claude.ai:443",
		"https://claude.ai/path",
		"https://sub.claude.ai",
		"https://evil-claude.com",
	}
	for _, origin := range invalidOrigins {
		if oauth.IsClaudeOrigin(origin) {
			t.Fatalf("IsClaudeOrigin accepted invalid origin %q", origin)
		}
		if oauth.IsTrustedOrigin(origin) {
			t.Fatalf("IsTrustedOrigin accepted invalid origin %q", origin)
		}
	}
}

func TestRequestedScopeCompatibility(t *testing.T) {
	for _, allowed := range []string{"", "mcp", "claudeai", "mcp claudeai", "claudeai mcp", "  mcp  "} {
		if !oauth.RequestedScope(allowed) {
			t.Fatalf("RequestedScope(%q) = false, want true", allowed)
		}
	}
	for _, denied := range []string{"other", "mcp other", "claudeai other", "mcp mcp", "claudeai claudeai"} {
		if oauth.RequestedScope(denied) {
			t.Fatalf("RequestedScope(%q) = true, want false", denied)
		}
	}
}

func TestApplyCORSStreamableHTTPHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodOptions, "https://mcp.example/mcp", nil)
	req.Header.Set("Origin", "https://claude.ai")
	req.Header.Set("Access-Control-Request-Method", http.MethodDelete)
	rec := httptest.NewRecorder()

	handled := oauth.ApplyCORS(rec, req, "GET, POST, DELETE", oauth.IsTrustedOrigin)
	if !handled {
		t.Fatal("ApplyCORS did not handle valid OPTIONS preflight")
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://claude.ai" {
		t.Fatalf("ACAO = %q, want https://claude.ai", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "DELETE") {
		t.Fatalf("ACAM = %q, want DELETE included", got)
	}
	allowHeaders := rec.Header().Get("Access-Control-Allow-Headers")
	for _, want := range []string{"Authorization", "Content-Type", "MCP-Protocol-Version", "Mcp-Session-Id", "Last-Event-ID"} {
		if !strings.Contains(allowHeaders, want) {
			t.Fatalf("ACAH = %q, missing %q", allowHeaders, want)
		}
	}
	exposeHeaders := rec.Header().Get("Access-Control-Expose-Headers")
	for _, want := range []string{"WWW-Authenticate", "Mcp-Session-Id"} {
		if !strings.Contains(exposeHeaders, want) {
			t.Fatalf("ACEH = %q, missing %q", exposeHeaders, want)
		}
	}
}
