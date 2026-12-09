package hub

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHubRoutesAndIsolatesPerUser(t *testing.T) {
	sockDir := t.TempDir()
	aliceDir := filepath.Join(sockDir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	aliceSock := filepath.Join(aliceDir, socketFilename)
	ln, err := net.Listen("unix", aliceSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotPrincipal string
	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPrincipal = r.Header.Get(principalHeader)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"worker":"alice"}`))
	})}
	go func() { _ = worker.Serve(ln) }()
	defer worker.Close()

	cfg := DefaultConfig()
	cfg.SocketDir = sockDir
	cfg.AllowUsers = []string{"alice", "bob"}
	cfg.Tokens = map[string]string{
		"tok-alice": "alice",
		"tok-bob":   "bob",
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.lookupUID = func(username string) (int, error) {
		if username == "alice" {
			return 1001, nil
		}
		if username == "bob" {
			return 500, nil // below min_uid
		}
		return 0, nil
	}
	srv.wakeUser = nil

	// 1. Health check
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d", rec.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || health["ok"] != true {
		t.Fatalf("unexpected healthz: %s", rec.Body.String())
	}

	// 2. Unauthenticated rejected
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 3. Alice routed cleanly with hub:alice principal
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set(principalHeader, "spoofed:root")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"worker":"alice"`) {
		t.Fatalf("unexpected alice response: %d %s", rec.Code, rec.Body.String())
	}
	if gotPrincipal != "hub:alice" {
		t.Fatalf("expected hub:alice principal, got %q", gotPrincipal)
	}

	// 4. Bob below min_uid rejected
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-bob")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for uid<1000, got %d", rec.Code)
	}
}

func TestHubRejectsRootInConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AllowUsers = []string{"root"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected root in allow_users to be rejected")
	}
}

func TestInstallSystemWritesHardenedUnits(t *testing.T) {
	prefix := t.TempDir()
	res, err := InstallSystem(SystemInstallOptions{
		Prefix:     prefix,
		AllowUsers: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	workerBytes, err := os.ReadFile(res.WorkerUnit)
	if err != nil {
		t.Fatal(err)
	}
	worker := string(workerBytes)
	for _, want := range []string{"User=%i", "ProtectHome=tmpfs", "BindPaths=/home/%i", "--workspace-root /home/%i/gemini-workspace", "--unix-socket", "--trusted-proxy"} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker unit missing %q:\n%s", want, worker)
		}
	}
	_ = context.Background()
}

func TestHubOAuth21PKCEFlow(t *testing.T) {
	sockDir := t.TempDir()
	aliceDir := filepath.Join(sockDir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	aliceSock := filepath.Join(aliceDir, socketFilename)
	ln, err := net.Listen("unix", aliceSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"principal":"` + r.Header.Get(principalHeader) + `"}`))
	})}
	go func() { _ = worker.Serve(ln) }()
	defer worker.Close()

	cfg := DefaultConfig()
	cfg.PublicURL = "https://hub.example.ts.net"
	cfg.SocketDir = sockDir
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.Tokens = map[string]string{"alice-pass": "alice"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.lookupUID = func(string) (int, error) { return 1001, nil }
	srv.wakeUser = nil

	// 1. Discovery endpoints return 200 without auth
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", p, rec.Code, rec.Body.String())
		}
	}

	// 2. Dynamic client registration
	regBody := `{"client_name":"Gemini","redirect_uris":["https://oauth-redirect.googleusercontent.com/r/test"]}`
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(regBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register returned %d: %s", rec.Code, rec.Body.String())
	}
	var regResp struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regResp)
	if regResp.ClientID == "" || regResp.ClientSecret == "" {
		t.Fatalf("missing client credentials: %s", rec.Body.String())
	}

	// 3. PKCE authorize + consent
	verifier := "super-secret-pkce-verifier-0123456789abcdef"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(regResp.ClientID) +
		"&redirect_uri=" + url.QueryEscape(redir) +
		"&code_challenge=" + url.QueryEscape(challenge) +
		"&code_challenge_method=S256&state=xyz"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authURL, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Approve Access") {
		t.Fatalf("authorize returned %d", rec.Code)
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatalf("missing CSRF cookie on authorize response")
	}

	// Missing CSRF token should re-render form (200) instead of redirecting
	badForm := url.Values{
		"client_id":      {regResp.ClientID},
		"redirect_uri":   {redir},
		"code_challenge": {challenge},
		"state":          {"xyz"},
		"username":       {"alice"},
		"token":          {"alice-pass"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusOK || !strings.Contains(badRec.Body.String(), "CSRF") {
		t.Fatalf("expected CSRF rejection, got %d", badRec.Code)
	}

	form := url.Values{
		"csrf_token":     {csrfCookie.Value},
		"client_id":      {regResp.ClientID},
		"redirect_uri":   {redir},
		"code_challenge": {challenge},
		"state":          {"xyz"},
		"username":       {"alice"},
		"token":          {"alice-pass"},
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("consent returned %d: %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected redirect location: %s", loc)
	}

	// 4. Token exchange
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {regResp.ClientID},
		"client_secret": {regResp.ClientSecret},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token exchange returned %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tokResp)
	if tokResp.AccessToken == "" || tokResp.RefreshToken == "" {
		t.Fatalf("missing tokens: %s", rec.Body.String())
	}

	// 5. Access /mcp using OAuth access_token
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"principal":"hub:alice"`) {
		t.Fatalf("mcp with oauth token failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHubLifecycleManageReloadAndReap(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(cfgPath, []byte("listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \""+dir+"\"\nmin_uid = 1000\nidle_timeout_min = 1\nallow_users = []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// add-user -> rotate-token -> reload -> revoke-user
	added, err := ManageUser(cfgPath, "add-user", "alice")
	if err != nil || added.Token == "" {
		t.Fatalf("add-user failed: %v %+v", err, added)
	}
	rotated, err := ManageUser(cfgPath, "rotate-token", "alice")
	if err != nil || rotated.Token == "" || rotated.Token == added.Token {
		t.Fatalf("rotate-token failed: %v %+v", err, rotated)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := srv.resolveToken(rotated.Token); !ok || u != "alice" {
		t.Fatalf("expected rotated token to resolve alice, got %q %v", u, ok)
	}

	// Idle reaper test with live Unix healthz socket (pty_active=0)
	aliceDir := filepath.Join(dir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(aliceDir, socketFilename)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"pty_active":0}`))
	})}
	go func() { _ = wSrv.Serve(ln) }()
	defer wSrv.Close()

	stopped := []string{}
	srv.stopUser = func(_ context.Context, username string) error {
		stopped = append(stopped, username)
		return nil
	}
	srv.mu.Lock()
	srv.lastActive["alice"] = time.Now().Add(-5 * time.Minute)
	srv.mu.Unlock()
	reaped := srv.ReapIdle(context.Background())
	if len(reaped) != 1 || reaped[0] != "alice" || len(stopped) != 1 {
		t.Fatalf("expected alice to be reaped, got reaped=%v stopped=%v", reaped, stopped)
	}

	// revoke-user + ReloadConfig
	if _, err := ManageUser(cfgPath, "revoke-user", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.resolveToken(rotated.Token); ok {
		t.Fatal("revoked token still resolved after ReloadConfig")
	}

	// Hub Admin Dashboard HTML + JSON status (loopback Host required)
	dash := srv.DashboardHandler()
	rec := httptest.NewRecorder()
	dash.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("dashboard /api/status failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Gemini Harness Hub") {
		t.Fatalf("dashboard / failed: %d", rec.Code)
	}
	if err := validateLoopbackListen("0.0.0.0:8766"); err == nil {
		t.Fatal("expected non-loopback dashboard_listen to fail")
	}
}

func TestHubOAuthCORSOriginAllowlist(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PublicURL = "https://hub.example.ts.net"
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		"https://hub.example.ts.net",
		"https://gemini.google.com",
		"https://aistudio.google.com",
		"https://oauth-redirect.googleusercontent.com",
	}
	for _, orig := range allowed {
		req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
		req.Header.Set("Origin", orig)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET with allowed origin %q returned %d", orig, rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != orig {
			t.Fatalf("allowed origin %q: got ACAO=%q", orig, got)
		}

		optReq := httptest.NewRequest(http.MethodOptions, "/.well-known/oauth-authorization-server", nil)
		optReq.Header.Set("Origin", orig)
		optRec := httptest.NewRecorder()
		srv.ServeHTTP(optRec, optReq)
		if optRec.Code != http.StatusNoContent || optRec.Header().Get("Access-Control-Allow-Origin") != orig {
			t.Fatalf("OPTIONS with allowed origin %q: status=%d acao=%q", orig, optRec.Code, optRec.Header().Get("Access-Control-Allow-Origin"))
		}
	}

	blocked := []string{
		"https://evil.example.com",
		"https://evil-googleusercontent.com",
		"https://googleusercontent.com",
		"http://gemini.google.com",
		"https://hub.example.ts.net.evil.com",
	}
	for _, orig := range blocked {
		req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
		req.Header.Set("Origin", orig)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("disallowed origin %q reflected into ACAO=%q", orig, got)
		}

		optReq := httptest.NewRequest(http.MethodOptions, "/.well-known/oauth-authorization-server", nil)
		optReq.Header.Set("Origin", orig)
		optRec := httptest.NewRecorder()
		srv.ServeHTTP(optRec, optReq)
		if optRec.Code != http.StatusForbidden || optRec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("OPTIONS with disallowed origin %q: expected 403 without ACAO, got status=%d acao=%q", orig, optRec.Code, optRec.Header().Get("Access-Control-Allow-Origin"))
		}
	}
}

func TestHubOAuthRegisterAndRedirectAllowlist(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rejected := []string{
		"https://evil.example.com/callback",
		"https://evil-googleusercontent.com/callback",
		"https://googleusercontent.com/callback",
		"http://gemini.google.com/callback",
		"http://oauth-redirect.googleusercontent.com/r/test",
		"https://user:pass@gemini.google.com/callback",
		"https://gemini.google.com/callback#frag",
		"javascript:alert(1)",
	}
	for _, uri := range rejected {
		body, _ := json.Marshal(map[string]any{
			"client_name":   "Evil",
			"redirect_uris": []string{uri},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(string(body))))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected /register to reject %q with 400, got %d: %s", uri, rec.Code, rec.Body.String())
		}
		if srv.validClientRedirect("unregistered-client", uri) {
			t.Fatalf("expected validClientRedirect to reject %q", uri)
		}
	}

	accepted := []string{
		"https://oauth-redirect.googleusercontent.com/r/test",
		"https://gemini.google.com/oauth/callback",
		"http://127.0.0.1:9999/cb",
		"https://127.0.0.1:9999/cb",
		"http://localhost:8080/cb",
	}
	for _, uri := range accepted {
		body, _ := json.Marshal(map[string]any{
			"client_name":   "Trusted",
			"redirect_uris": []string{uri},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(string(body))))
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected /register to accept %q with 201, got %d: %s", uri, rec.Code, rec.Body.String())
		}
	}
	if !srv.validClientRedirect("static-google", "https://oauth-redirect.googleusercontent.com/r/static") {
		t.Fatal("expected static googleusercontent callback to be allowed")
	}
	if !srv.validClientRedirect("static-google", "https://gemini.google.com/cb") {
		t.Fatal("expected static gemini.google.com callback to be allowed")
	}
	if srv.validClientRedirect("unregistered-local", "http://127.0.0.1:9999/cb") {
		t.Fatal("expected unregistered loopback redirect to be rejected")
	}
}

func TestHubOAuthConsentHeadersAndMetadata(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	regBody := `{"client_name":"Gemini <Test>","redirect_uris":["https://oauth-redirect.googleusercontent.com/r/test"]}`
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(regBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register failed: %d", rec.Code)
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regResp)

	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(regResp.ClientID) +
		"&redirect_uri=" + url.QueryEscape(redir) +
		"&code_challenge=abc123&code_challenge_method=S256"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize returned %d", rec.Code)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("expected X-Frame-Options=DENY, got %q", got)
	}
	wantCSP := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'"
	if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("expected CSP=%q, got %q", wantCSP, got)
	}
	body := rec.Body.String()
	for _, want := range []string{"Gemini &lt;Test&gt;", regResp.ClientID, "oauth-redirect.googleusercontent.com"} {
		if !strings.Contains(body, want) {
			t.Fatalf("consent HTML missing %q", want)
		}
	}
}

func TestHubOAuthTokenClientAuth(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.Tokens = map[string]string{"alice-pass": "alice"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.lookupUID = func(string) (int, error) { return 1001, nil }

	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	registerClient := func(authMethod string) (string, string) {
		t.Helper()
		payload := map[string]any{
			"client_name":                "Client-" + authMethod,
			"redirect_uris":              []string{redir},
			"token_endpoint_auth_method": authMethod,
		}
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(string(b))))
		if rec.Code != http.StatusCreated {
			t.Fatalf("register(%s) failed: %d %s", authMethod, rec.Code, rec.Body.String())
		}
		var out struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ClientID, out.ClientSecret
	}

	issueAuthCode := func(clientID, verifier string) string {
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		code := randomSecret(16)
		srv.oauthMu.Lock()
		srv.codes[code] = authCodeRecord{
			Code:          code,
			ClientID:      clientID,
			RedirectURI:   redir,
			CodeChallenge: challenge,
			Username:      "alice",
			ExpiresAt:     time.Now().Add(time.Minute),
		}
		srv.oauthMu.Unlock()
		return code
	}

	confID, confSecret := registerClient("client_secret_post")
	pubID, pubSecret := registerClient("none")
	if confSecret == "" || pubSecret != "" {
		t.Fatalf("unexpected secrets: conf=%q pub=%q", confSecret, pubSecret)
	}

	// 1. Missing client_id rejected on authorization_code
	verifier := "pkce-verifier-0123456789abcdef"
	code := issueAuthCode(confID, verifier)
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing client_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Mismatched client_id rejected
	code = issueAuthCode(confID, verifier)
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {pubID},
		"client_secret": {confSecret},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched client_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Confidential client missing/wrong client_secret rejected with 401
	code = issueAuthCode(confID, verifier)
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {confID},
		"client_secret": {"wrong-secret"},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong client_secret, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Confidential client succeeds via BasicAuth
	code = issueAuthCode(confID, verifier)
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(confID, confSecret)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for BasicAuth token exchange, got %d: %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tokResp)
	if tokResp.RefreshToken == "" {
		t.Fatalf("expected refresh_token, got %s", rec.Body.String())
	}

	// 5. Refresh token rejects missing/wrong client_secret (401) without consuming token
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {confID},
		"client_secret": {"bad-secret"},
	}
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for refresh with wrong secret, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Refresh token succeeds with valid client_secret via form
	refForm.Set("client_secret", confSecret)
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for refresh with valid secret, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Public client (token_endpoint_auth_method=none) succeeds without secret
	code = issueAuthCode(pubID, verifier)
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {pubID},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for public client exchange, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHubDashboardSecurity(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(cfgPath, []byte("listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \""+dir+"\"\nmin_uid = 1000\nallow_users = [\"alice\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetConfigPath(cfgPath)
	srv.lookupUID = func(username string) (int, error) { return 1001, nil }
	var stopped []string
	srv.stopUser = func(_ context.Context, username string) error {
		stopped = append(stopped, username)
		return nil
	}

	dash := srv.DashboardHandler()

	// 1. Non-loopback Host rejected (DNS rebinding protection)
	for _, host := range []string{"evil.com", "evil.com:8766", "192.168.1.10:8766", ""} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-loopback Host %q, got %d", host, rec.Code)
		}
	}

	// 2. Loopback Host variants accepted with security headers
	wantCSP := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'"
	for _, host := range []string{"127.0.0.1:8766", "localhost:8766", "[::1]:8766", "localhost"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for loopback Host %q, got %d", host, rec.Code)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing X-Frame-Options=DENY for Host %q", host)
		}
		if rec.Header().Get("Content-Security-Policy") != wantCSP {
			t.Fatalf("unexpected CSP for Host %q: %q", host, rec.Header().Get("Content-Security-Policy"))
		}
	}

	getDashboardCSRF := func() *http.Cookie {
		t.Helper()
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / failed: %d", rec.Code)
		}
		var csrfCookie *http.Cookie
		for _, c := range rec.Result().Cookies() {
			if c.Name == dashboardCSRFCookieName {
				csrfCookie = c
			}
		}
		if csrfCookie == nil || csrfCookie.Value == "" || csrfCookie.SameSite != http.SameSiteStrictMode {
			t.Fatalf("missing or non-Strict dashboard CSRF cookie: %+v", csrfCookie)
		}
		if !strings.Contains(rec.Body.String(), `name="csrf_token" value="`+csrfCookie.Value+`"`) {
			t.Fatal("dashboard HTML missing hidden csrf_token input")
		}
		return csrfCookie
	}

	// 3. POST /action/reload without CSRF rejected (403)
	rec := httptest.NewRecorder()
	dash.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/reload", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /action/reload without CSRF, got %d", rec.Code)
	}

	// 4. POST /action/reload with valid CSRF succeeds (303)
	csrf := getDashboardCSRF()
	form := url.Values{"csrf_token": {csrf.Value}}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/reload", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for /action/reload with CSRF, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. POST /action/stop without CSRF rejected (403)
	form = url.Values{"username": {"alice"}}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/stop", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /action/stop without CSRF, got %d", rec.Code)
	}

	// 6. POST /action/stop for unauthorized user (not in allow_users) rejected (403)
	csrf = getDashboardCSRF()
	form = url.Values{"csrf_token": {csrf.Value}, "username": {"bob"}}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/stop", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /action/stop on unauthorized user bob, got %d", rec.Code)
	}
	if len(stopped) != 0 {
		t.Fatalf("expected stopUser not to be called for unauthorized user, got %v", stopped)
	}

	// 7. POST /action/stop for authorized user with valid CSRF succeeds (303)
	csrf = getDashboardCSRF()
	form = url.Values{"csrf_token": {csrf.Value}, "username": {"alice"}}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/stop", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for /action/stop on authorized user alice, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(stopped) != 1 || stopped[0] != "alice" {
		t.Fatalf("expected stopUser([alice]), got %v", stopped)
	}
}

func TestHubAuthorizeUserFailsClosedWhenAllowUsersEmpty(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = nil
	cfg.Tokens = map[string]string{"tok-alice": "alice"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.lookupUID = func(string) (int, error) { return 1001, nil }

	if err := srv.authorizeUser("alice"); err == nil {
		t.Fatal("expected authorizeUser to fail closed when allow_users is empty")
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_users is empty, got %d", rec.Code)
	}
}

func TestHubReloadConfigInvalidatesRevokedOAuthTokens(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	statePath := filepath.Join(dir, "hub-oauth.json")
	cfgText := "listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \"" + dir + "\"\nstate_path = \"" + statePath + "\"\nmin_uid = 1000\nallow_users = [\"alice\", \"bob\"]\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.lookupUID = func(string) (int, error) { return 1001, nil }

	// Issue live OAuth access + refresh tokens for alice and bob
	recAlice := httptest.NewRecorder()
	srv.issueTokenPair(recAlice, "alice", "client-a")
	var aliceToks struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(recAlice.Body.Bytes(), &aliceToks)

	recBob := httptest.NewRecorder()
	srv.issueTokenPair(recBob, "bob", "client-b")
	var bobToks struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(recBob.Body.Bytes(), &bobToks)

	if u, ok := srv.resolveOAuthToken(aliceToks.AccessToken); !ok || u != "alice" {
		t.Fatalf("expected alice oauth token to resolve before revoke")
	}

	// Revoke alice via ManageUser (updates hub.toml and purges state_path) + ReloadConfig (SIGHUP)
	if _, err := ManageUser(cfgPath, "revoke-user", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}

	if _, ok := srv.resolveOAuthToken(aliceToks.AccessToken); ok {
		t.Fatal("expected alice OAuth access token to be invalidated immediately after ReloadConfig")
	}
	// Refresh token for alice must also fail
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {aliceToks.RefreshToken},
	}
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for revoked user's refresh token, got %d: %s", rec.Code, rec.Body.String())
	}

	// Bob's token must still resolve
	if u, ok := srv.resolveOAuthToken(bobToks.AccessToken); !ok || u != "bob" {
		t.Fatalf("expected bob oauth token to remain valid, got %q %v", u, ok)
	}

	// Manual edit removing bob from allow_users (without modifying state_path on disk) + ReloadConfig must also purge in-memory tokens
	cfgTextNoBob := "listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \"" + dir + "\"\nstate_path = \"" + statePath + "\"\nmin_uid = 1000\nallow_users = []\n"
	if err := os.WriteFile(cfgPath, []byte(cfgTextNoBob), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.resolveOAuthToken(bobToks.AccessToken); ok {
		t.Fatal("expected bob OAuth token to be purged from memory after allow_users removal + ReloadConfig")
	}
}
