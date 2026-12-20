package oauth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func TestAntigravityRedirectAndOriginAllowlist(t *testing.T) {
	validRedirects := []string{
		"https://antigravity.google/oauth-callback",
		"https://ANTIGRAVITY.GOOGLE/oauth-callback",
		"https://antigravity.google/oauth-callback?x=1",
		"https://antigravity.google.com/oauth/callback",
		"https://ANTIGRAVITY.GOOGLE.COM/oauth/callback?x=1",
	}
	for _, raw := range validRedirects {
		if _, ok := oauth.AntigravityRedirect(raw); !ok {
			t.Fatalf("AntigravityRedirect rejected valid URI %q", raw)
		}
		if _, ok := oauth.TrustedRedirect(raw); !ok {
			t.Fatalf("TrustedRedirect rejected valid Antigravity URI %q", raw)
		}
		if !oauth.IsTrustedRedirectURI(raw, false, false) {
			t.Fatalf("IsTrustedRedirectURI rejected valid Antigravity URI %q", raw)
		}
	}

	invalidRedirects := []string{
		"",
		"http://antigravity.google/oauth-callback",
		"http://antigravity.google.com/oauth/callback",
		"https://antigravity.google:443/oauth-callback",
		"https://antigravity.google.com:8443/oauth/callback",
		"https://antigravity.google/oauth/callback",
		"https://antigravity.google.com/oauth-callback",
		"https://antigravity.google/oauth-callback/extra",
		"https://antigravity.google.com/oauth/callback/extra",
		"https://antigravity.google/oauth-callback#frag",
		"https://evil-antigravity.google/oauth-callback",
		"https://sub.antigravity.google/oauth-callback",
		"https://antigravity.google@evil.example/oauth-callback",
		"https://antigravity.google/%2e%2e/oauth-callback",
	}
	for _, raw := range invalidRedirects {
		if _, ok := oauth.AntigravityRedirect(raw); ok {
			t.Fatalf("AntigravityRedirect accepted invalid URI %q", raw)
		}
		if _, ok := oauth.TrustedRedirect(raw); ok {
			t.Fatalf("TrustedRedirect accepted invalid URI %q", raw)
		}
	}

	validOrigins := []string{
		"https://antigravity.google",
		"https://antigravity.google.com",
		"https://ANTIGRAVITY.GOOGLE",
		"https://ANTIGRAVITY.GOOGLE.COM",
	}
	for _, origin := range validOrigins {
		if !oauth.IsAntigravityOrigin(origin) {
			t.Fatalf("IsAntigravityOrigin rejected valid origin %q", origin)
		}
		if !oauth.IsTrustedOrigin(origin) {
			t.Fatalf("IsTrustedOrigin rejected valid Antigravity origin %q", origin)
		}
	}

	invalidOrigins := []string{
		"http://antigravity.google",
		"http://antigravity.google.com",
		"https://antigravity.google:443",
		"https://antigravity.google/path",
		"https://sub.antigravity.google",
		"https://evil-antigravity.google.com",
	}
	for _, origin := range invalidOrigins {
		if oauth.IsAntigravityOrigin(origin) {
			t.Fatalf("IsAntigravityOrigin accepted invalid origin %q", origin)
		}
		if oauth.IsTrustedOrigin(origin) {
			t.Fatalf("IsTrustedOrigin accepted invalid origin %q", origin)
		}
	}

	req := httptest.NewRequest(http.MethodOptions, "https://mcp.example/mcp", nil)
	req.Header.Set("Origin", "https://antigravity.google")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	if !oauth.ApplyCORS(rec, req, "GET, POST, DELETE", oauth.IsTrustedOrigin) {
		t.Fatal("ApplyCORS did not handle Antigravity OPTIONS preflight")
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://antigravity.google" {
		t.Fatalf("ACAO = %q, want https://antigravity.google", got)
	}
}
