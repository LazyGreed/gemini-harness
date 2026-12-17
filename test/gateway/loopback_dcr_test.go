package gateway_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func TestLoopbackDCRAndPublicPKCERefreshFlow(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	jsonHeaders := map[string]string{"Content-Type": "application/json"}

	// Loopback callbacks per RFC 8252 (IPv4, localhost, IPv6) must be accepted for DCR.
	loopbackURIs := []string{
		"http://127.0.0.1:49123/callback",
		"http://localhost:54321/oauth/callback",
		"http://[::1]:61234/cb",
	}
	for _, cb := range loopbackURIs {
		// Omit grant_types with auth_method="none" to verify refresh_token is defaulted for public PKCE clients.
		regBody := `{"client_name":"Local CLI","redirect_uris":["` + cb + `"],"token_endpoint_auth_method":"none"}`
		c := response[gateway.RegisteredClient](t, request(s, http.MethodPost, "/register", regBody, jsonHeaders), http.StatusCreated)
		if c.Secret != "" {
			t.Fatalf("public loopback client unexpectedly received secret for %q", cb)
		}
		if len(c.Grants) != 2 || c.Grants[0] != gateway.GrantCode || c.Grants[1] != gateway.GrantRefresh {
			t.Fatalf("public loopback client grants = %v, want [authorization_code refresh_token]", c.Grants)
		}

		// Complete full PKCE S256 authorize -> consent -> token -> rotating refresh flow.
		verifier := oauth.RandomToken(48)
		p := authorizationParams(c.ID, verifier, cb)
		fields, cookie := startConsent(t, s, p)
		fields.Set("passphrase", creds["operator_passphrase"])
		fields.Set("decision", "approve")
		w := form(s, "/oauth/consent", fields, cookie)
		expectStatus(t, w, http.StatusFound)

		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || loc.Query().Get("code") == "" || loc.Query().Get("state") != p.Get("state") {
			t.Fatalf("unexpected redirect location %q for loopback callback %q", w.Header().Get("Location"), cb)
		}
		code := loc.Query().Get("code")

		tokParams := url.Values{
			"grant_type":    {gateway.GrantCode},
			"client_id":     {c.ID},
			"code":          {code},
			"redirect_uri":  {cb},
			"code_verifier": {verifier},
		}
		tok := response[gateway.TokenResponse](t, form(s, "/token", tokParams, nil), http.StatusOK)
		if tok.Access == "" || tok.Refresh == "" {
			t.Fatalf("missing access or refresh token for public loopback client %q", cb)
		}

		// Access token works on /mcp.
		expectStatus(t, mcpTestRequest(s, tok.Access, `{"jsonrpc":"2.0","method":"ping","id":1}`, nil), http.StatusOK)

		// Refresh token rotates and works for public client.
		refParams := url.Values{
			"grant_type":    {gateway.GrantRefresh},
			"client_id":     {c.ID},
			"refresh_token": {tok.Refresh},
		}
		tok2 := response[gateway.TokenResponse](t, form(s, "/token", refParams, nil), http.StatusOK)
		if tok2.Access == "" || tok2.Refresh == "" || tok2.Refresh == tok.Refresh {
			t.Fatalf("public loopback client refresh did not rotate token for %q", cb)
		}
	}

	// Non-primary loopback or spoofed hosts must still be rejected.
	for _, bad := range []string{
		"http://127.0.0.2:49123/callback",
		"http://127.0.0.1.evil.example/callback",
		"http://localhost.evil.example:8080/callback",
		"http://0.0.0.0:8080/callback",
		"http://127.0.0.1:49123/callback#frag",
	} {
		oauthError(t, request(s, http.MethodPost, "/register", registrationBody(bad, gateway.AuthNone), jsonHeaders),
			http.StatusBadRequest, "invalid_redirect_uri")
	}
}

func TestClaudeWebDCRScopeAndOAuthFlow(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	jsonHeaders := map[string]string{"Content-Type": "application/json"}

	for _, cb := range []string{
		"https://claude.ai/api/mcp/auth_callback",
		"https://claude.com/api/mcp/auth_callback",
	} {
		regBody := `{"client_name":"Claude","redirect_uris":["` + cb + `"],"token_endpoint_auth_method":"none","scope":"claudeai"}`
		c := response[gateway.RegisteredClient](t, request(s, http.MethodPost, "/register", regBody, jsonHeaders), http.StatusCreated)
		if c.Secret != "" || c.Scope != oauth.ScopeMCP {
			t.Fatalf("Claude DCR unexpected secret=%q or scope=%q", c.Secret, c.Scope)
		}
		if len(c.Grants) != 2 || c.Grants[1] != gateway.GrantRefresh {
			t.Fatalf("Claude DCR grants = %v, want refresh_token default", c.Grants)
		}

		verifier := oauth.RandomToken(48)
		p := authorizationParams(c.ID, verifier, cb)
		p.Set("scope", "mcp claudeai")
		p.Set("resource", s.Resource())

		fields, cookie := startConsent(t, s, p)
		fields.Set("passphrase", creds["operator_passphrase"])
		fields.Set("decision", "approve")
		w := form(s, "/oauth/consent", fields, cookie)
		expectStatus(t, w, http.StatusFound)

		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || loc.Query().Get("code") == "" {
			t.Fatalf("unexpected Claude consent redirect: %q", w.Header().Get("Location"))
		}

		tokParams := url.Values{
			"grant_type":    {gateway.GrantCode},
			"client_id":     {c.ID},
			"code":          {loc.Query().Get("code")},
			"redirect_uri":  {cb},
			"code_verifier": {verifier},
			"resource":      {s.Resource()},
			"scope":         {"claudeai"},
		}
		tok := response[gateway.TokenResponse](t, form(s, "/token", tokParams, nil), http.StatusOK)
		if tok.Access == "" || tok.Refresh == "" || tok.Scope != oauth.ScopeMCP {
			t.Fatalf("unexpected Claude token response: %+v", tok)
		}
		expectStatus(t, mcpTestRequest(s, tok.Access, `{"jsonrpc":"2.0","method":"ping","id":1}`, nil), http.StatusOK)
	}
}
