package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	testIssuer   = "https://harness.example"
	testCallback = "https://oauth-redirect.googleusercontent.com/r/gemini-test?existing=1"
)

func testServer(t *testing.T, cfg gateway.Config) *gateway.Server {
	t.Helper()
	if cfg.Root == "" {
		cfg.Root = t.TempDir()
	}
	if cfg.PublicURL == "" {
		cfg.PublicURL = testIssuer
	}
	s, err := gateway.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func request(s *gateway.Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, s.PublicURL()+path, strings.NewReader(body))
	for name, value := range headers {
		if name == "Host" {
			r.Host = value
		} else if name == "RemoteAddr" {
			r.RemoteAddr = value
		} else {
			r.Header.Set(name, value)
		}
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func form(s *gateway.Server, path string, data url.Values, headers map[string]string) *httptest.ResponseRecorder {
	h := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	for name, value := range headers {
		h[name] = value
	}
	return request(s, http.MethodPost, path, data.Encode(), h)
}

func expectStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d (%s)", w.Code, status, w.Body.String())
	}
}

func expectReferrerPolicy(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := w.Header().Get("Referrer-Policy"); got != want {
		t.Errorf("Referrer-Policy = %q, want %q", got, want)
	}
}

func expectConsentPolicy(t *testing.T, w *httptest.ResponseRecorder, rendered bool, callbackOrigin string) {
	t.Helper()
	want := "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	if callbackOrigin != "" {
		want += " " + callbackOrigin
	}
	if rendered {
		body := w.Body.String()
		_, styleAndRest, found := strings.Cut(body, "<style>")
		style, _, closed := strings.Cut(styleAndRest, "</style>")
		if !found || !closed || style == "" || strings.Count(body, "<style>") != 1 {
			t.Fatal("consent page must contain a single inline stylesheet")
		}
		digest := sha256.Sum256([]byte(style))
		want += "; style-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
		if got := w.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("consent Content-Type = %q", got)
		}
	}
	if got := w.Header().Values("Content-Security-Policy"); len(got) != 1 || got[0] != want {
		t.Errorf("consent Content-Security-Policy = %q, want %q", got, want)
	}
}

func response[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	expectStatus(t, w, status)
	var parsed T
	if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed
}

func oauthError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if got := response[oauth.Problem](t, w, status).Code; got != code {
		t.Fatalf("error = %q, want %q", got, code)
	}
}

func registrationBody(callback, method string) string {
	body, _ := json.Marshal(gateway.Registration{Name: "<Gemini>", Redirects: []string{callback}, AuthMethod: method})
	return string(body)
}

func registerTestClient(t *testing.T, s *gateway.Server, callback, method string) gateway.RegisteredClient {
	t.Helper()
	return response[gateway.RegisteredClient](t, request(s, http.MethodPost, "/register", registrationBody(callback, method),
		map[string]string{"Content-Type": "application/json"}), http.StatusCreated)
}

var hiddenCSRF = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func authorizationParams(clientID, verifier, callback string) url.Values {
	digest := sha256.Sum256([]byte(verifier))
	return url.Values{
		"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {callback},
		"scope": {"mcp"}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "state": {"opaque state + %"},
	}
}

func startConsent(t *testing.T, s *gateway.Server, params url.Values) (url.Values, map[string]string) {
	t.Helper()
	started := request(s, http.MethodGet, "/authorize?"+params.Encode(), "", nil)
	expectStatus(t, started, http.StatusFound)
	expectReferrerPolicy(t, started, "no-referrer")
	loc, err := url.Parse(started.Header().Get("Location"))
	if err != nil || loc.Host != "harness.example" || loc.Path != "/oauth/consent" {
		t.Fatal("authorization did not redirect to gateway consent")
	}
	page := request(s, http.MethodGet, loc.RequestURI(), "", nil)
	expectStatus(t, page, http.StatusOK)
	expectReferrerPolicy(t, page, "strict-origin")
	callback, err := url.Parse(params.Get("redirect_uri"))
	if err != nil {
		t.Fatal(err)
	}
	expectConsentPolicy(t, page, true, callback.Scheme+"://"+strings.ToLower(callback.Host))
	if page.Header().Get("Cache-Control") != "no-store" || page.Header().Get("X-Frame-Options") != "DENY" {
		t.Error("consent response omitted no-store or framing protection")
	}
	body := page.Body.String()
	for _, want := range []string{
		`<code dir="ltr">` + html.EscapeString(params.Get("redirect_uri")) + `</code>`,
		`>` + html.EscapeString(params.Get("client_id")) + `</bdi>`,
		`<code>mcp</code>`,
		`<form method="post" action="/oauth/consent">`,
		`<label for="passphrase">Operator passphrase</label>`,
		`id="passphrase" type="password" name="passphrase" autocomplete="current-password" required`,
		`aria-invalid="false" aria-describedby="passphrase-help"`,
		`name="decision" value="approve"`,
		`name="decision" value="deny" formnovalidate`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("consent page missing %q", want)
		}
	}
	if strings.Contains(body, "<Gemini>") || strings.Contains(body, `id="passphrase-error"`) {
		t.Fatal("initial consent rendered an unescaped app name or a passphrase error")
	}
	cookies := page.Result().Cookies()
	match := hiddenCSRF.FindStringSubmatch(body)
	if len(cookies) != 1 || len(match) != 2 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatal("missing consent CSRF protections")
	}
	return url.Values{"req": {loc.Query().Get("req")}, "csrf": {match[1]}}, map[string]string{"Cookie": cookies[0].Name + "=" + cookies[0].Value}
}

func approve(t *testing.T, s *gateway.Server, fields url.Values, cookie map[string]string) string {
	t.Helper()
	creds, _ := s.Credentials()
	fields.Set("passphrase", creds["operator_passphrase"])
	fields.Set("decision", "approve")
	w := form(s, "/oauth/consent", fields, cookie)
	expectStatus(t, w, http.StatusFound)
	expectReferrerPolicy(t, w, "no-referrer")
	expectConsentPolicy(t, w, false, "")
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil || loc.Host != "oauth-redirect.googleusercontent.com" || loc.Query().Get("state") != "opaque state + %" || loc.Query().Get("existing") != "1" {
		t.Fatal("approval did not preserve callback and state")
	}
	return loc.Query().Get("code")
}

func TestConsentPolicyUsesValidatedCallbackOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, callback, origin string
	}{
		{"sandbox", "https://OAUTH-REDIRECT-SANDBOX.googleusercontent.com/r/app?existing=1", "https://oauth-redirect-sandbox.googleusercontent.com"},
		{"test", "https://oauth-redirect-test.googleusercontent.com/a/app", "https://oauth-redirect-test.googleusercontent.com"},
		{"chatgpt platform", "https://chatgpt.com/connector_platform_oauth_redirect", "https://chatgpt.com"},
		{"chatgpt callback id", "https://CHATGPT.COM/connector/oauth/cb_123?foo=1", "https://chatgpt.com"},
		{"chatgpt disallowed path", "https://chatgpt.com/other/callback", ""},
		{"arbitrary host", "https://oauth-redirect.googleusercontent.com.example.net/r/app", ""},
		{"CSP delimiter", "https://oauth-redirect.googleusercontent.com;script-src https://example.net/r/app", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			pending := gateway.ConsentGrantRecord{CodeGrantRecord: gateway.CodeGrantRecord{GrantRecord: gateway.GrantRecord{Redirect: tc.callback}}}
			gateway.RenderConsent(w, http.StatusOK, "request", "csrf", pending, gateway.ClientRecord{}, "")
			expectStatus(t, w, http.StatusOK)
			expectConsentPolicy(t, w, true, tc.origin)
		})
	}
}

func TestOAuthDiscoveryAndPersistentLinking(t *testing.T) {
	var caller = gateway.Config{Tools: []gateway.Tool{{Name: "whoami", ReadOnly: true}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			return map[string]string{"principal": gateway.Principal(ctx)}, nil
		}}
	s := testServer(t, caller)
	caller.Root = s.Root()
	creds, _ := s.Credentials()
	privateDir := filepath.Dir(filepath.Dir(creds["credentials_path"]))

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		meta := response[map[string]any](t, request(s, http.MethodGet, path, "", nil), http.StatusOK)
		if meta["resource"] != testIssuer+"/mcp" {
			t.Fatalf("incorrect protected resource metadata: %#v", meta)
		}
	}
	metadata := response[map[string]any](t, request(s, http.MethodGet, "/.well-known/oauth-authorization-server", "", nil), http.StatusOK)
	if metadata["issuer"] != testIssuer || metadata["registration_endpoint"] != testIssuer+"/register" ||
		metadata["revocation_endpoint"] != testIssuer+"/revoke" || metadata["code_challenge_methods_supported"].([]any)[0] != "S256" {
		t.Fatalf("incorrect issuer metadata: %#v", metadata)
	}
	const googlePath = "/.well-known/google-connected-apps"
	oauthError(t, request(s, http.MethodGet, googlePath, "", nil), http.StatusNotFound, "not_configured")
	verifyPath := filepath.Join(privateDir, "google-verification.json")
	if err := os.WriteFile(verifyPath, []byte(`{"verified":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if !response[map[string]bool](t, request(s, http.MethodGet, googlePath, "", nil), http.StatusOK)["verified"] {
		t.Fatal("verification metadata missing")
	}
	if err := os.WriteFile(verifyPath, []byte(`{} {}`), 0600); err != nil {
		t.Fatal(err)
	}
	oauthError(t, request(s, http.MethodGet, googlePath, "", nil), http.StatusInternalServerError, "invalid_verification_file")

	c := registerTestClient(t, s, testCallback, gateway.AuthPost)
	other := registerTestClient(t, s, testCallback, gateway.AuthPost)
	verifier := oauth.RandomToken(48)
	p := authorizationParams(c.ID, verifier, testCallback)
	p.Set("resource", s.Resource())
	fields, cookie := startConsent(t, s, p)
	expectStatus(t, form(s, "/oauth/consent", fields, nil), http.StatusForbidden)
	csrf := fields.Get("csrf")
	fields.Set("csrf", "invalid")
	expectStatus(t, form(s, "/oauth/consent", fields, cookie), http.StatusForbidden)
	fields.Set("csrf", csrf)
	for _, origin := range []string{"null", "https://gemini.google.com"} {
		cookie["Origin"] = origin
		blocked := form(s, "/oauth/consent", fields, cookie)
		expectStatus(t, blocked, http.StatusForbidden)
		if got := strings.TrimSpace(blocked.Body.String()); got != "Invalid Origin" {
			t.Fatalf("rejection for Origin %q = %q, want Invalid Origin", origin, got)
		}
	}
	cookie["Origin"] = testIssuer
	fields.Set("passphrase", "unexpected")
	retry := form(s, "/oauth/consent", fields, cookie)
	expectStatus(t, retry, http.StatusUnauthorized)
	expectReferrerPolicy(t, retry, "strict-origin")
	expectConsentPolicy(t, retry, true, "https://oauth-redirect.googleusercontent.com")
	body := retry.Body.String()
	if !strings.Contains(body, `aria-invalid="true" aria-describedby="passphrase-error passphrase-help" autofocus`) ||
		!strings.Contains(body, `id="passphrase-error" class="error">Invalid operator passphrase.</p>`) ||
		!strings.Contains(body, `&lt;Gemini&gt;`) || strings.Contains(body, "<Gemini>") ||
		strings.Contains(body, fields.Get("passphrase")) {
		t.Fatal("consent retry must link the error, escape the app name, and omit the submitted passphrase")
	}

	code := approve(t, s, fields, cookie)
	replay := form(s, "/oauth/consent", fields, cookie)
	oauthError(t, replay, http.StatusBadRequest, "invalid_request")
	expectReferrerPolicy(t, replay, "no-referrer")
	expectConsentPolicy(t, replay, false, "")
	grant := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {gateway.GrantCode},
		"code": {code}, "code_verifier": {oauth.RandomToken(48)}, "redirect_uri": {testCallback}}
	oauthError(t, form(s, "/token", grant, nil), http.StatusBadRequest, "invalid_grant")
	grant.Set("code_verifier", verifier)
	grant.Set("resource", "https://else.example/mcp")
	oauthError(t, form(s, "/token", grant, nil), http.StatusBadRequest, "invalid_target")
	grant.Set("resource", s.Resource())
	grant.Set("redirect_uri", strings.TrimSuffix(testCallback, "?existing=1"))
	oauthError(t, form(s, "/token", grant, nil), http.StatusBadRequest, "invalid_grant")
	grant.Set("redirect_uri", testCallback)
	first := response[gateway.TokenResponse](t, form(s, "/token", grant, nil), http.StatusOK)
	if !oauth.ValidRandomToken(first.Access, 32) || !oauth.ValidRandomToken(first.Refresh, 48) || first.Type != "Bearer" ||
		first.Expires != 3600 || first.Scope != "mcp" {
		t.Fatal("initial tokens are invalid")
	}
	oauthError(t, form(s, "/token", grant, nil), http.StatusBadRequest, "invalid_grant")

	key := oauth.SHA256Hex(first.Refresh)
	shortExpiry := time.Now().Unix() + 30
	if err := s.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		g := data.Refresh[key]
		g.Expires = shortExpiry
		data.Refresh[key] = g
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	secondServer := testServer(t, caller)
	refresh := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {gateway.GrantRefresh}, "refresh_token": {first.Refresh}}
	wrongClient := url.Values{"client_id": {other.ID}, "client_secret": {other.Secret}, "grant_type": {gateway.GrantRefresh}, "refresh_token": {first.Refresh}}
	oauthError(t, form(secondServer, "/token", wrongClient, nil), http.StatusBadRequest, "invalid_grant")
	refresh.Set("scope", "mcp other")
	oauthError(t, form(secondServer, "/token", refresh, nil), http.StatusBadRequest, "invalid_scope")
	refresh.Del("scope")

	ready, answers := make(chan struct{}), make(chan *httptest.ResponseRecorder, 8)
	for i := range 8 {
		endpoint := []*gateway.Server{s, secondServer}[i%2]
		go func() {
			<-ready
			answers <- form(endpoint, "/token", refresh, nil)
		}()
	}
	close(ready)
	access := map[string]bool{first.Access: true}
	for range 8 {
		result := response[gateway.TokenResponse](t, <-answers, http.StatusOK)
		if result.Refresh != first.Refresh || access[result.Access] || result.Access == "" {
			t.Fatal("refresh changed the linking token or repeated an access token")
		}
		access[result.Access] = true
	}
	data, err := s.LoadOAuthState()
	if err != nil || data.Refresh[key].Expires < time.Now().Unix()+gateway.RefreshTTL-5 {
		t.Fatal("persistent refresh expiry did not slide")
	}
	stored, err := os.ReadFile(creds["oauth_state_path"])
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{code, first.Refresh, first.Access, c.Secret, fields.Get("req"), fields.Get("csrf")} {
		if strings.Contains(string(stored), raw) {
			t.Fatal("plaintext credential in grant store")
		}
	}
	var linkedPrincipal string
	for token := range access {
		res := response[struct {
			Result struct{ Content []gateway.TextContent } `json:"result"`
		}](t, mcpTestRequest(secondServer, token, `{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"whoami"}}`, nil), 200)
		if len(res.Result.Content) != 1 || !strings.Contains(res.Result.Content[0].Text, `"principal":"link:`) {
			t.Fatal("missing linking identity")
		}
		text := res.Result.Content[0].Text
		if linkedPrincipal != "" && linkedPrincipal != text {
			t.Fatal("refresh changed the linking identity")
		}
		linkedPrincipal = text
	}
	wrongRevoke := url.Values{"client_id": {other.ID}, "client_secret": {other.Secret}, "token": {first.Refresh}}
	expectStatus(t, form(s, "/revoke", wrongRevoke, nil), http.StatusOK)
	expectStatus(t, mcpTestRequest(s, first.Access, `{"jsonrpc":"2.0","method":"ping","id":1}`, nil), 200)
	revoke := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "token": {first.Access}}
	expectStatus(t, form(s, "/revoke", revoke, nil), http.StatusOK)
	restarted := testServer(t, gateway.Config{Root: s.Root()})
	for token := range access {
		expectStatus(t, mcpTestRequest(restarted, token, `{"jsonrpc":"2.0","method":"ping","id":1}`, nil), 401)
	}
	oauthError(t, form(restarted, "/token", refresh, nil), http.StatusBadRequest, "invalid_grant")
}

func TestOAuthRedirectAndClientRejection(t *testing.T) {
	s := testServer(t, gateway.Config{StaticRedirectURIs: []string{testCallback}})
	for _, host := range []string{"oauth-redirect.googleusercontent.com", "oauth-redirect-sandbox.googleusercontent.com", "oauth-redirect-test.googleusercontent.com"} {
		for _, prefix := range []string{"r", "a"} {
			if _, ok := oauth.GoogleRedirect("https://" + host + "/" + prefix + "/app-id"); !ok {
				t.Fatalf("Google callback pattern rejected: %s/%s", host, prefix)
			}
		}
	}
	for _, uri := range []string{"http://127.0.0.2:49123/callback", "http://127.0.0.1.evil.example/callback", "https://evil.example/r/a",
		"https://oauth-redirect.googleusercontent.com:443/r/a", "https://oauth-redirect.googleusercontent.com/r/%2e%2e/a",
		"https://oauth-redirect.googleusercontent.com/r/", "https://oauth-redirect.googleusercontent.com@evil.example/r/a",
		"https://oauth-redirect.googleusercontent.com/r/a#fragment"} {
		oauthError(t, request(s, http.MethodPost, "/register", registrationBody(uri, gateway.AuthPost),
			map[string]string{"Content-Type": "application/json"}), http.StatusBadRequest, "invalid_redirect_uri")
	}
	header := map[string]string{"Content-Type": "application/json"}
	register := `{"redirect_uris":["` + testCallback + `"],"grant_types":["client_credentials"]}`
	oauthError(t, request(s, http.MethodPost, "/register", register, header), http.StatusBadRequest, "invalid_client_metadata")
	register = `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`
	publicRefresh := response[gateway.RegisteredClient](t, request(s, http.MethodPost, "/register", register, header), http.StatusCreated)
	if publicRefresh.Secret != "" || len(publicRefresh.Grants) != 2 {
		t.Fatal("public PKCE DCR with refresh_token failed or unexpectedly received a client secret")
	}
	c := registerTestClient(t, s, testCallback, gateway.AuthNone)
	if c.Secret != "" || len(c.Grants) != 2 || c.Grants[0] != gateway.GrantCode || c.Grants[1] != gateway.GrantRefresh {
		t.Fatalf("public DCR default grants = %v, secret=%q; want [authorization_code refresh_token] with no secret", c.Grants, c.Secret)
	}
	creds, _ := s.Credentials()
	for _, id := range []string{c.ID, creds["client_id"]} {
		p := authorizationParams(id, oauth.RandomToken(48), testCallback+"&changed=1")
		oauthError(t, request(s, http.MethodGet, "/authorize?"+p.Encode(), "", nil), http.StatusBadRequest, "invalid_request")
	}
	p := authorizationParams(creds["client_id"], oauth.RandomToken(48), testCallback)
	p.Set("code_challenge_method", "plain")
	oauthError(t, request(s, http.MethodGet, "/authorize?"+p.Encode(), "", nil), http.StatusBadRequest, "invalid_request")
	p.Set("code_challenge_method", "S256")
	p.Set("scope", "other")
	oauthError(t, request(s, http.MethodGet, "/authorize?"+p.Encode(), "", nil), http.StatusBadRequest, "invalid_scope")
	p.Set("scope", "mcp")
	fields, cookie := startConsent(t, s, p)
	fields.Set("decision", "deny")
	w := form(s, "/oauth/consent", fields, cookie)
	expectStatus(t, w, http.StatusFound)
	expectReferrerPolicy(t, w, "no-referrer")
	expectConsentPolicy(t, w, false, "")
	redirect, err := url.Parse(w.Header().Get("Location"))
	if err != nil || redirect.Query().Get("error") != "access_denied" || redirect.Query().Get("state") != p.Get("state") {
		t.Fatal("consent denial did not return the correct OAuth redirect")
	}

	cc := url.Values{"client_id": {creds["client_id"]}, "client_secret": {"wrong"}, "grant_type": {gateway.GrantClient}}
	oauthError(t, form(s, "/token", cc, nil), http.StatusUnauthorized, "invalid_client")
	cc.Set("client_secret", creds["client_secret"])
	plain := response[gateway.TokenResponse](t, form(s, "/token", cc, nil), http.StatusOK)
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(creds["client_id"]+":"+creds["client_secret"]))
	viaBasic := response[gateway.TokenResponse](t, form(s, "/token", url.Values{"grant_type": {gateway.GrantClient}},
		map[string]string{"Authorization": basic}), http.StatusOK)
	if plain.Refresh != "" || viaBasic.Refresh != "" || plain.Access == viaBasic.Access {
		t.Fatal("incorrect static client credentials response")
	}

	verifier := oauth.RandomToken(48)
	fields, cookie = startConsent(t, s, authorizationParams(creds["client_id"], verifier, testCallback))
	code := approve(t, s, fields, cookie)
	staticGrant := url.Values{"client_id": {creds["client_id"]}, "client_secret": {creds["client_secret"]},
		"grant_type": {gateway.GrantCode}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {testCallback}}
	linked := response[gateway.TokenResponse](t, form(s, "/token", staticGrant, nil), 200)
	changed := testServer(t, gateway.Config{Root: s.Root()})
	staticGrant.Set("grant_type", gateway.GrantRefresh)
	staticGrant.Set("refresh_token", linked.Refresh)
	oauthError(t, form(changed, "/token", staticGrant, nil), http.StatusBadRequest, "invalid_grant")
	expectStatus(t, mcpTestRequest(changed, linked.Access, `{"jsonrpc":"2.0","method":"ping","id":1}`, nil), 401)
}

func TestConsentRateLimitUsesPeerAddress(t *testing.T) {
	s := testServer(t, gateway.Config{})
	callback := testCallback + "&next=%3Cexample%3E"
	c := registerTestClient(t, s, callback, gateway.AuthPost)
	fields, cookie := startConsent(t, s, authorizationParams(c.ID, oauth.RandomToken(48), callback))
	fields.Set("passphrase", "incorrect")
	for range gateway.MaxConsentFailures {
		expectStatus(t, form(s, "/oauth/consent", fields, cookie), http.StatusUnauthorized)
	}
	cookie["CF-Connecting-IP"] = "192.0.2.3"
	limited := form(s, "/oauth/consent", fields, cookie)
	expectStatus(t, limited, http.StatusTooManyRequests)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	cookie["RemoteAddr"] = "192.0.2.3:443"
	approve(t, s, fields, cookie)
}

func TestLegacyCredentialReuse(t *testing.T) {
	seed := testServer(t, gateway.Config{})
	seedCreds, err := seed.Credentials()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile(seedCreds["credentials_path"])
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	private := filepath.Join(root, ".harness", "private")
	if err := os.MkdirAll(private, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(private, "auth-credentials.json")
	if err := os.WriteFile(legacy, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(private, "oauth.sqlite3")
	if err := os.WriteFile(db, []byte("legacy sqlite fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, gateway.Config{Root: root})
	actual, _ := s.Credentials()
	if actual["operator_passphrase"] != seedCreds["operator_passphrase"] ||
		actual["client_secret"] != seedCreds["client_secret"] ||
		actual["client_id"] != seedCreds["client_id"] ||
		actual["operator_bearer_token"] == seedCreds["operator_bearer_token"] ||
		!strings.HasPrefix(actual["operator_bearer_token"], "gmcp_") ||
		!oauth.ValidRandomToken(strings.TrimPrefix(actual["operator_bearer_token"], "gmcp_"), 32) {
		t.Fatal("legacy credentials were incorrectly reused or replaced")
	}
	for path, want := range map[string]string{legacy: string(encoded), db: "legacy sqlite fixture"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("legacy file changed: %s", path)
		}
	}
	for key, name := range map[string]string{"credentials_path": "go-oauth/credentials.json", "oauth_state_path": "go-oauth/grants.json"} {
		if want := filepath.Join(private, name); actual[key] != want {
			t.Fatalf("%s = %q, want %q", key, actual[key], want)
		}
		info, err := os.Stat(actual[key])
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("non-private or missing %s", key)
		}
	}
	fresh := testServer(t, gateway.Config{Root: root})
	freshCreds, _ := fresh.Credentials()
	if freshCreds["operator_bearer_token"] != actual["operator_bearer_token"] {
		t.Fatal("Go loopback bearer changed on restart")
	}
}

func TestChatGPTOAuthCompatibilityAndSecurity(t *testing.T) {
	const (
		chatgptPlatform = "https://chatgpt.com/connector_platform_oauth_redirect"
		chatgptCallback = "https://chatgpt.com/connector/oauth/cb_abc-123"
	)

	// 1. Validate TrustedRedirect / ChatGPTRedirect allowlist and rejections.
	for _, valid := range []string{
		chatgptPlatform,
		chatgptCallback,
		chatgptPlatform + "?x=1",
		"https://CHATGPT.COM/connector/oauth/id-99",
	} {
		if _, ok := oauth.TrustedRedirect(valid); !ok {
			t.Fatalf("TrustedRedirect rejected valid ChatGPT URI %q", valid)
		}
	}
	for _, invalid := range []string{
		"http://chatgpt.com/connector_platform_oauth_redirect",
		"https://chatgpt.com:443/connector_platform_oauth_redirect",
		"https://chatgpt.com/connector/oauth/",
		"https://chatgpt.com/connector/oauth/%2e%2e",
		"https://chatgpt.com/connector/oauth/.",
		"https://chatgpt.com/connector/oauth/a/b",
		"https://chatgpt.com/connector/oauth/a%2fb",
		"https://chatgpt.com/other",
		"https://evil-chatgpt.com/connector_platform_oauth_redirect",
		"https://chatgpt.com@evil.example/connector_platform_oauth_redirect",
		"https://chatgpt.com/connector_platform_oauth_redirect#frag",
	} {
		if _, ok := oauth.TrustedRedirect(invalid); ok {
			t.Fatalf("TrustedRedirect accepted invalid URI %q", invalid)
		}
	}

	// 2. Server accepts ChatGPT static redirect URIs (both default and custom callback_id) and allows ChatGPT CORS.
	s := testServer(t, gateway.Config{
		StaticRedirectURIs: []string{chatgptPlatform, chatgptCallback},
	})
	preflight := request(s, http.MethodOptions, "/.well-known/oauth-authorization-server", "", map[string]string{
		"Origin":                        "https://chatgpt.com",
		"Access-Control-Request-Method": "GET",
	})
	expectStatus(t, preflight, http.StatusNoContent)
	if got := preflight.Header().Get("Access-Control-Allow-Origin"); got != "https://chatgpt.com" {
		t.Fatalf("CORS ACAO for chatgpt.com = %q, want https://chatgpt.com", got)
	}

	// 3. Full DCR + Authorize + Consent + PKCE + Resource audience + Token flow for both ChatGPT callback forms.
	for _, cb := range []string{chatgptPlatform, chatgptCallback} {
		c := registerTestClient(t, s, cb, gateway.AuthPost)
		verifier := oauth.RandomToken(48)
		p := authorizationParams(c.ID, verifier, cb)
		p.Set("resource", s.Resource())

		// Exact URI matching: unregistered sibling callback must be rejected.
		wrongURI := authorizationParams(c.ID, verifier, "https://chatgpt.com/connector/oauth/other_id")
		oauthError(t, request(s, http.MethodGet, "/authorize?"+wrongURI.Encode(), "", nil), http.StatusBadRequest, "invalid_request")

		// Consent page must set form-action CSP including https://chatgpt.com and block cross-origin POST from chatgpt.com.
		fields, cookie := startConsent(t, s, p)
		cookie["Origin"] = "https://chatgpt.com"
		expectStatus(t, form(s, "/oauth/consent", fields, cookie), http.StatusForbidden)
		cookie["Origin"] = testIssuer

		creds, _ := s.Credentials()
		fields.Set("passphrase", creds["operator_passphrase"])
		fields.Set("decision", "approve")
		w := form(s, "/oauth/consent", fields, cookie)
		expectStatus(t, w, http.StatusFound)
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || loc.Scheme != "https" || loc.Host != "chatgpt.com" || loc.Query().Get("state") != p.Get("state") {
			t.Fatalf("unexpected consent redirect location: %q", w.Header().Get("Location"))
		}
		code := loc.Query().Get("code")
		if code == "" {
			t.Fatal("missing authorization code on ChatGPT redirect")
		}

		// Token exchange enforces audience, exact redirect_uri, and PKCE.
		grant := url.Values{
			"client_id":     {c.ID},
			"client_secret": {c.Secret},
			"grant_type":    {gateway.GrantCode},
			"code":          {code},
			"code_verifier": {verifier},
			"redirect_uri":  {cb},
			"resource":      {"https://wrong.example/mcp"},
		}
		oauthError(t, form(s, "/token", grant, nil), http.StatusBadRequest, "invalid_target")
		grant.Set("resource", s.Resource())
		tok := response[gateway.TokenResponse](t, form(s, "/token", grant, nil), http.StatusOK)
		if tok.Access == "" || tok.Refresh == "" {
			t.Fatalf("expected access and refresh tokens, got %+v", tok)
		}
	}

	// 4. Default StaticRedirectURIs includes ChatGPT platform callback out of the box.
	defaultSrv := testServer(t, gateway.Config{})
	defaultCreds, _ := defaultSrv.Credentials()
	defaultAuth := authorizationParams(defaultCreds["client_id"], oauth.RandomToken(48), chatgptPlatform)
	expectStatus(t, request(defaultSrv, http.MethodGet, "/authorize?"+defaultAuth.Encode(), "", nil), http.StatusFound)
}

func TestPublicPKCERefreshRotationReuseAndLifetimeCap(t *testing.T) {
	s := testServer(t, gateway.Config{})
	cb := "https://chatgpt.com/connector_platform_oauth_redirect"
	header := map[string]string{"Content-Type": "application/json"}
	regBody := `{"redirect_uris":["` + cb + `"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`
	c := response[gateway.RegisteredClient](t, request(s, http.MethodPost, "/register", regBody, header), http.StatusCreated)
	if c.Secret != "" {
		t.Fatal("public client should not receive a client secret")
	}

	creds, _ := s.Credentials()
	issuePublicGrant := func() gateway.TokenResponse {
		verifier := oauth.RandomToken(48)
		fields, cookie := startConsent(t, s, authorizationParams(c.ID, verifier, cb))
		fields.Set("passphrase", creds["operator_passphrase"])
		fields.Set("decision", "approve")
		cookie["Origin"] = testIssuer
		w := form(s, "/oauth/consent", fields, cookie)
		expectStatus(t, w, http.StatusFound)
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || loc.Scheme != "https" || loc.Host != "chatgpt.com" {
			t.Fatalf("unexpected consent redirect location: %q", w.Header().Get("Location"))
		}
		code := loc.Query().Get("code")
		if code == "" {
			t.Fatal("missing authorization code on public client redirect")
		}
		grant := url.Values{
			"client_id":     {c.ID},
			"grant_type":    {gateway.GrantCode},
			"code":          {code},
			"code_verifier": {verifier},
			"redirect_uri":  {cb},
		}
		tok := response[gateway.TokenResponse](t, form(s, "/token", grant, nil), http.StatusOK)
		if !oauth.ValidRandomToken(tok.Access, 32) || !oauth.ValidRandomToken(tok.Refresh, 48) {
			t.Fatalf("invalid initial public tokens: %+v", tok)
		}
		return tok
	}

	// 1. Refresh rotation: each GrantRefresh rotates the refresh token and keeps the grant family.
	t1 := issuePublicGrant()
	expectStatus(t, mcpTestRequest(s, t1.Access, `{"jsonrpc":"2.0","method":"ping","id":1}`, nil), http.StatusOK)

	state1, err := s.LoadOAuthState()
	if err != nil {
		t.Fatal(err)
	}
	k1 := oauth.SHA256Hex(t1.Refresh)
	r1, ok := state1.Refresh[k1]
	if !ok {
		t.Fatal("initial public refresh token missing from store")
	}
	now := time.Now().Unix()
	if r1.MaxExpires <= now || r1.MaxExpires > now+gateway.PublicRefreshMaxLifetime+5 {
		t.Fatalf("unexpected initial MaxExpires=%d (now=%d)", r1.MaxExpires, now)
	}
	if r1.Expires > r1.MaxExpires {
		t.Fatalf("initial refresh Expires=%d exceeds MaxExpires=%d", r1.Expires, r1.MaxExpires)
	}

	t2 := response[gateway.TokenResponse](t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {t1.Refresh},
	}, nil), http.StatusOK)
	if t2.Refresh == "" || t2.Refresh == t1.Refresh || !oauth.ValidRandomToken(t2.Refresh, 48) {
		t.Fatalf("public refresh token did not rotate: t1=%q t2=%q", t1.Refresh, t2.Refresh)
	}
	if t2.Access == "" || t2.Access == t1.Access {
		t.Fatal("public refresh did not issue a fresh access token")
	}
	expectStatus(t, mcpTestRequest(s, t2.Access, `{"jsonrpc":"2.0","method":"ping","id":2}`, nil), http.StatusOK)

	state2, err := s.LoadOAuthState()
	if err != nil {
		t.Fatal(err)
	}
	k2 := oauth.SHA256Hex(t2.Refresh)
	if _, stillLive := state2.Refresh[k1]; stillLive {
		t.Fatal("consumed public refresh token remained active")
	}
	if rotated, tracked := state2.RotatedRefresh[k1]; !tracked || rotated.Family != r1.Family {
		t.Fatalf("consumed refresh token not tracked for reuse detection: tracked=%v rec=%+v", tracked, rotated)
	}
	r2, ok := state2.Refresh[k2]
	if !ok || r2.Family != r1.Family || r2.MaxExpires != r1.MaxExpires {
		t.Fatalf("rotated refresh record mismatch: got %+v, want family=%q maxExp=%d", r2, r1.Family, r1.MaxExpires)
	}

	// Second rotation produces a third distinct token.
	t3 := response[gateway.TokenResponse](t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {t2.Refresh},
	}, nil), http.StatusOK)
	if t3.Refresh == "" || t3.Refresh == t2.Refresh || t3.Refresh == t1.Refresh {
		t.Fatalf("second public refresh did not rotate cleanly")
	}

	// Ensure plaintext rotated tokens are never written to grants.json.
	stored, err := os.ReadFile(creds["oauth_state_path"])
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{t1.Refresh, t2.Refresh, t3.Refresh, t1.Access, t2.Access, t3.Access} {
		if strings.Contains(string(stored), raw) {
			t.Fatal("plaintext public token found in grant store")
		}
	}

	// 2. Reuse detection: replaying consumed t1.Refresh revokes the entire grant family (t3 + all access tokens) durably.
	oauthError(t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {t1.Refresh},
	}, nil), http.StatusBadRequest, "invalid_grant")

	restarted := testServer(t, gateway.Config{Root: s.Root()})
	oauthError(t, form(restarted, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {t3.Refresh},
	}, nil), http.StatusBadRequest, "invalid_grant")
	for _, tok := range []string{t1.Access, t2.Access, t3.Access} {
		expectStatus(t, mcpTestRequest(restarted, tok, `{"jsonrpc":"2.0","method":"ping","id":3}`, nil), http.StatusUnauthorized)
	}

	// 3. Absolute lifetime cap: Expires cannot slide past MaxExpires, and past MaxExpires fails with invalid_grant.
	u1 := issuePublicGrant()
	uk1 := oauth.SHA256Hex(u1.Refresh)
	shortMax := time.Now().Unix() + 120
	if err := s.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		g := data.Refresh[uk1]
		g.MaxExpires = shortMax
		g.Expires = shortMax - 60
		data.Refresh[uk1] = g
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	u2 := response[gateway.TokenResponse](t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {u1.Refresh},
	}, nil), http.StatusOK)
	uk2 := oauth.SHA256Hex(u2.Refresh)
	uState, err := s.LoadOAuthState()
	if err != nil {
		t.Fatal(err)
	}
	if got := uState.Refresh[uk2]; got.MaxExpires != shortMax || got.Expires > shortMax {
		t.Fatalf("public refresh exceeded absolute lifetime cap: expires=%d maxExpires=%d want<=%d", got.Expires, got.MaxExpires, shortMax)
	}
	if err := s.UpdateOAuthState(context.Background(), func(data *gateway.OAuthState) error {
		g := data.Refresh[uk2]
		g.MaxExpires = time.Now().Unix() - 1
		g.Expires = time.Now().Unix() + 3600
		data.Refresh[uk2] = g
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oauthError(t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {u2.Refresh},
	}, nil), http.StatusBadRequest, "invalid_grant")

	// 4. Revoking a rotated refresh token revokes the entire grant family (including prior access tokens).
	v1 := issuePublicGrant()
	v2 := response[gateway.TokenResponse](t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {v1.Refresh},
	}, nil), http.StatusOK)
	expectStatus(t, form(s, "/revoke", url.Values{
		"client_id": {c.ID},
		"token":     {v2.Refresh},
	}, nil), http.StatusOK)
	oauthError(t, form(s, "/token", url.Values{
		"client_id":     {c.ID},
		"grant_type":    {gateway.GrantRefresh},
		"refresh_token": {v2.Refresh},
	}, nil), http.StatusBadRequest, "invalid_grant")
	expectStatus(t, mcpTestRequest(s, v1.Access, `{"jsonrpc":"2.0","method":"ping","id":4}`, nil), http.StatusUnauthorized)
	expectStatus(t, mcpTestRequest(s, v2.Access, `{"jsonrpc":"2.0","method":"ping","id":5}`, nil), http.StatusUnauthorized)
}
