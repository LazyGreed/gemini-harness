package hub_test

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

	"github.com/LazyGreed/gemini-harness/internal/hub"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func registerHubClient(t *testing.T, srv *hub.Server, name, authMethod string, redirects []string) (string, string) {
	t.Helper()
	payload := map[string]any{
		"client_name":   name,
		"redirect_uris": redirects,
	}
	if authMethod != "" {
		payload["token_endpoint_auth_method"] = authMethod
	}
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register(%s) failed: %d %s", authMethod, rec.Code, rec.Body.String())
	}
	var out struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.ClientID, out.ClientSecret
}

func issueAuthCodeViaConsent(t *testing.T, srv *hub.Server, clientID, redirectURI, verifier, username, userSecret string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(clientID) +
		"&redirect_uri=" + url.QueryEscape(redirectURI) +
		"&code_challenge=" + url.QueryEscape(challenge) +
		"&code_challenge_method=S256&state=xyz"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize returned %d: %s", rec.Code, rec.Body.String())
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == hub.CSRFCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatalf("missing CSRF cookie on authorize response")
	}
	form := url.Values{
		"csrf_token":     {csrfCookie.Value},
		"client_id":      {clientID},
		"redirect_uri":   {redirectURI},
		"code_challenge": {challenge},
		"state":          {"xyz"},
		"username":       {username},
		"token":          {userSecret},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/oauth/consent", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("consent returned %d: %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("missing authorization code in redirect: %s", loc)
	}
	return code
}

func TestHubRoutesAndIsolatesPerUser(t *testing.T) {
	sockDir := t.TempDir()
	aliceDir := filepath.Join(sockDir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	aliceSock := filepath.Join(aliceDir, hub.SocketFilename)
	ln, err := net.Listen("unix", aliceSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotPrincipal string
	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPrincipal = r.Header.Get(hub.PrincipalHeader)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"worker":"alice"}`))
	})}
	go func() { _ = worker.Serve(ln) }()
	defer worker.Close()

	cfg := hub.DefaultConfig()
	cfg.SocketDir = sockDir
	cfg.AllowUsers = []string{"alice", "bob"}
	cfg.Tokens = map[string]string{
		"tok-alice": "alice",
		"tok-bob":   "bob",
	}
	cfg.LookupUID = func(username string) (int, error) {
		if username == "alice" {
			return 1001, nil
		}
		if username == "bob" {
			return 500, nil // below min_uid
		}
		return 0, nil
	}
	cfg.DisableWake = true
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Health check
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d", rec.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || health["ok"] != true {
		t.Fatalf("unexpected healthz: %s", rec.Body.String())
	}

	// 2. Unauthenticated rejected
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 3. Alice routed cleanly with hub:alice principal
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set(hub.PrincipalHeader, "spoofed:root")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"worker":"alice"`) {
		t.Fatalf("unexpected alice response: %d %s", rec.Code, rec.Body.String())
	}
	if gotPrincipal != "hub:alice" {
		t.Fatalf("expected hub:alice principal, got %q", gotPrincipal)
	}

	// 4. Bob below min_uid rejected
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-bob")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for uid<1000, got %d", rec.Code)
	}
}

func TestHubRejectsRootInConfig(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.AllowUsers = []string{"root"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected root in allow_users to be rejected")
	}
}

func TestInstallSystemWritesHardenedUnits(t *testing.T) {
	prefix := t.TempDir()
	res, err := hub.InstallSystem(hub.SystemInstallOptions{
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
}

func TestHubOAuth21PKCEFlowAndPersistence(t *testing.T) {
	sockDir := t.TempDir()
	aliceDir := filepath.Join(sockDir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	aliceSock := filepath.Join(aliceDir, hub.SocketFilename)
	ln, err := net.Listen("unix", aliceSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"principal":"` + r.Header.Get(hub.PrincipalHeader) + `"}`))
	})}
	go func() { _ = worker.Serve(ln) }()
	defer worker.Close()

	statePath := filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg := hub.DefaultConfig()
	cfg.PublicURL = "https://hub.example.ts.net"
	cfg.SocketDir = sockDir
	cfg.StatePath = statePath
	cfg.AllowUsers = []string{"alice"}
	cfg.Tokens = map[string]string{"alice-pass": "alice"}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	cfg.DisableWake = true
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Discovery endpoints return 200 without auth
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", p, rec.Code, rec.Body.String())
		}
	}

	// 2. Dynamic client registration (client_secret is hashed on disk)
	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	clientID, clientSecret := registerHubClient(t, srv, "Gemini", "", []string{redir})
	if clientID == "" || clientSecret == "" {
		t.Fatalf("missing client credentials")
	}
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawState), clientSecret) || !strings.Contains(string(rawState), oauth.SHA256Hex(clientSecret)) {
		t.Fatalf("client_secret must be stored hashed on disk, not plaintext")
	}

	// 3. PKCE authorize + consent (including CSRF rejection)
	verifier := "super-secret-pkce-verifier-0123456789abcdef"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(clientID) +
		"&redirect_uri=" + url.QueryEscape(redir) +
		"&code_challenge=" + url.QueryEscape(challenge) +
		"&code_challenge_method=S256&state=xyz"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Approve Access") {
		t.Fatalf("authorize returned %d", rec.Code)
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == hub.CSRFCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatalf("missing CSRF cookie on authorize response")
	}

	// Missing CSRF token should re-render form (200) instead of redirecting
	badForm := url.Values{
		"client_id":      {clientID},
		"redirect_uri":   {redir},
		"code_challenge": {challenge},
		"state":          {"xyz"},
		"username":       {"alice"},
		"token":          {"alice-pass"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/oauth/consent", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusOK || !strings.Contains(badRec.Body.String(), "CSRF") {
		t.Fatalf("expected CSRF rejection, got %d", badRec.Code)
	}

	form := url.Values{
		"csrf_token":     {csrfCookie.Value},
		"client_id":      {clientID},
		"redirect_uri":   {redir},
		"code_challenge": {challenge},
		"state":          {"xyz"},
		"username":       {"alice"},
		"token":          {"alice-pass"},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/oauth/consent", strings.NewReader(form.Encode()))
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
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(tokForm.Encode()))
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
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"principal":"hub:alice"`) {
		t.Fatalf("mcp with oauth token failed: %d %s", rec.Code, rec.Body.String())
	}

	// 6. /revoke rejects unauthenticated callers, authenticates client, and persists revocation
	revForm := url.Values{"token": {tokResp.AccessToken}}
	revReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec := httptest.NewRecorder()
	srv.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /revoke returned %d, want 401", revRec.Code)
	}

	otherID, otherSecret := registerHubClient(t, srv, "Other", "", []string{redir})
	revForm = url.Values{"client_id": {otherID}, "client_secret": {otherSecret}, "token": {tokResp.AccessToken}}
	revReq = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec = httptest.NewRecorder()
	srv.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("wrong-client /revoke status=%d", revRec.Code)
	}
	// Token must still work after wrong-client revoke attempt
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("wrong-client /revoke invalidated token: %d", rec.Code)
	}

	revForm = url.Values{"client_id": {clientID}, "client_secret": {clientSecret}, "token": {tokResp.AccessToken}}
	revReq = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec = httptest.NewRecorder()
	srv.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("authenticated /revoke failed: %d", revRec.Code)
	}
	reloaded, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	reloaded.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still accepted after reload: %d", rec.Code)
	}
}

func TestHubLifecycleManageReloadAndReap(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(cfgPath, []byte("listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \""+dir+"\"\nmin_uid = 1000\nidle_timeout_min = 1\nallow_users = []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// add-user -> rotate-token -> reload -> revoke-user
	added, err := hub.ManageUser(cfgPath, "add-user", "alice")
	if err != nil || added.Token == "" {
		t.Fatalf("add-user failed: %v %+v", err, added)
	}
	rotated, err := hub.ManageUser(cfgPath, "rotate-token", "alice")
	if err != nil || rotated.Token == "" || rotated.Token == added.Token {
		t.Fatalf("rotate-token failed: %v %+v", err, rotated)
	}

	// Prepare worker socket before LoadConfig/New so we can drive activity and reaping via public API.
	aliceDir := filepath.Join(dir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(aliceDir, hub.SocketFilename)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"ok":true,"pty_active":0}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go func() { _ = wSrv.Serve(ln) }()
	defer wSrv.Close()

	now := time.Now()
	cfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	cfg.DisableWake = true
	stopped := []string{}
	cfg.StopUser = func(_ context.Context, username string) error {
		stopped = append(stopped, username)
		return nil
	}
	cfg.Now = func() time.Time { return now }

	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Verify rotated token resolves alice via ServeHTTP
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+rotated.Token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected rotated token to route alice, got %d %s", rec.Code, rec.Body.String())
	}

	// Advance clock past idle_timeout_min and reap
	now = now.Add(5 * time.Minute)
	reaped := srv.ReapIdle(context.Background())
	if len(reaped) != 1 || reaped[0] != "alice" || len(stopped) != 1 {
		t.Fatalf("expected alice to be reaped, got reaped=%v stopped=%v", reaped, stopped)
	}

	// revoke-user + ReloadConfig
	if _, err := hub.ManageUser(cfgPath, "revoke-user", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+rotated.Token)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still resolved after ReloadConfig: %d", rec.Code)
	}

	// Hub Admin Dashboard HTML + JSON status (loopback Host and RemoteAddr required)
	dash := srv.DashboardHandler()
	apiReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
	apiReq.RemoteAddr = "127.0.0.1:49439"
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, apiReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("dashboard /api/status failed: %d %s", rec.Code, rec.Body.String())
	}
	rootReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
	rootReq.RemoteAddr = "127.0.0.1:49439"
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, rootReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Gemini Harness Hub") {
		t.Fatalf("dashboard / failed: %d", rec.Code)
	}
	if err := oauth.ValidateLoopbackListen("0.0.0.0:8766"); err == nil {
		t.Fatal("expected non-loopback dashboard_listen to fail")
	}
}

func TestHubOAuthCORSOriginAllowlist(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.PublicURL = "https://hub.example.ts.net"
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		"https://hub.example.ts.net",
		"https://gemini.google.com",
		"https://aistudio.google.com",
		"https://oauth-redirect.googleusercontent.com",
		"https://chatgpt.com",
	}
	for _, orig := range allowed {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/.well-known/oauth-authorization-server", nil)
		req.Header.Set("Origin", orig)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET with allowed origin %q returned %d", orig, rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != orig {
			t.Fatalf("allowed origin %q: got ACAO=%q", orig, got)
		}

		optReq := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1/.well-known/oauth-authorization-server", nil)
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
		"https://arbitrary.googleusercontent.com",
		"https://googleusercontent.com",
		"http://gemini.google.com",
		"http://chatgpt.com",
		"https://evil-chatgpt.com",
		"https://hub.example.ts.net.evil.com",
	}
	for _, orig := range blocked {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/.well-known/oauth-authorization-server", nil)
		req.Header.Set("Origin", orig)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("disallowed origin %q reflected into ACAO=%q", orig, got)
		}

		optReq := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1/.well-known/oauth-authorization-server", nil)
		optReq.Header.Set("Origin", orig)
		optRec := httptest.NewRecorder()
		srv.ServeHTTP(optRec, optReq)
		if optRec.Code != http.StatusForbidden || optRec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("OPTIONS with disallowed origin %q: expected 403 without ACAO, got status=%d acao=%q", orig, optRec.Code, optRec.Header().Get("Access-Control-Allow-Origin"))
		}
	}
}

func TestHubOAuthRegisterAndRedirectAllowlist(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rejected := []string{
		"https://evil.example.com/callback",
		"https://evil-googleusercontent.com/callback",
		"https://arbitrary.googleusercontent.com/r/test",
		"https://googleusercontent.com/callback",
		"http://gemini.google.com/callback",
		"http://oauth-redirect.googleusercontent.com/r/test",
		"https://user:pass@gemini.google.com/callback",
		"https://gemini.google.com/callback#frag",
		"https://chatgpt.com/other",
		"https://chatgpt.com/connector/oauth/",
		"https://chatgpt.com/connector/oauth/a/b",
		"http://chatgpt.com/connector_platform_oauth_redirect",
		"javascript:alert(1)",
	}
	for _, uri := range rejected {
		body, _ := json.Marshal(map[string]any{
			"client_name":   "Evil",
			"redirect_uris": []string{uri},
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected /register to reject %q with 400, got %d: %s", uri, rec.Code, rec.Body.String())
		}
	}

	accepted := []string{
		"https://oauth-redirect.googleusercontent.com/r/test",
		"https://chatgpt.com/connector_platform_oauth_redirect",
		"https://chatgpt.com/connector/oauth/cb_test_123",
		"https://gemini.google.com/oauth/callback",
		"http://127.0.0.1:9999/cb",
		"https://127.0.0.1:9999/cb",
		"http://localhost:8080/cb",
	}
	for _, uri := range accepted {
		registerHubClient(t, srv, "Trusted", "", []string{uri})
	}

	// Unregistered clients and empty code_challenge_method must be rejected on /authorize.
	validChallenge := oauth.RandomToken(32)
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"unregistered googleusercontent", "/authorize?response_type=code&client_id=unregistered&redirect_uri=" + url.QueryEscape("https://oauth-redirect.googleusercontent.com/r/static") + "&code_challenge=" + validChallenge + "&code_challenge_method=S256"},
		{"unregistered gemini", "/authorize?response_type=code&client_id=unregistered&redirect_uri=" + url.QueryEscape("https://gemini.google.com/cb") + "&code_challenge=" + validChallenge + "&code_challenge_method=S256"},
		{"unregistered local", "/authorize?response_type=code&client_id=unregistered&redirect_uri=" + url.QueryEscape("http://127.0.0.1:9999/cb") + "&code_challenge=" + validChallenge + "&code_challenge_method=S256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+tc.query, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for %s, got %d", tc.name, rec.Code)
			}
		})
	}

	regID, _ := registerHubClient(t, srv, "Registered", "", []string{"https://oauth-redirect.googleusercontent.com/r/test"})
	for _, badMethod := range []string{"", "plain"} {
		q := "/authorize?response_type=code&client_id=" + url.QueryEscape(regID) +
			"&redirect_uri=" + url.QueryEscape("https://oauth-redirect.googleusercontent.com/r/test") +
			"&code_challenge=" + validChallenge + "&code_challenge_method=" + badMethod
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for code_challenge_method=%q, got %d", badMethod, rec.Code)
		}
	}
}

func TestHubOAuthConsentHeadersAndMetadata(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	clientID, _ := registerHubClient(t, srv, "Gemini <Test>", "", []string{redir})
	challenge := oauth.RandomToken(32)
	authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(clientID) +
		"&redirect_uri=" + url.QueryEscape(redir) +
		"&code_challenge=" + url.QueryEscape(challenge) + "&code_challenge_method=S256"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize returned %d", rec.Code)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("expected X-Frame-Options=DENY, got %q", got)
	}
	wantCSP := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self' https://oauth-redirect.googleusercontent.com"
	if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("expected CSP=%q, got %q", wantCSP, got)
	}

	// Verify ChatGPT redirect URI gets https://chatgpt.com in form-action CSP and enforces resource audience.
	cgRedir := "https://chatgpt.com/connector/oauth/cb_hub_1"
	cgClientID, _ := registerHubClient(t, srv, "ChatGPT", "", []string{cgRedir})
	cgAuthURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(cgClientID) +
		"&redirect_uri=" + url.QueryEscape(cgRedir) +
		"&code_challenge=" + url.QueryEscape(challenge) + "&code_challenge_method=S256"
	cgRec := httptest.NewRecorder()
	srv.ServeHTTP(cgRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+cgAuthURL, nil))
	if cgRec.Code != http.StatusOK {
		t.Fatalf("ChatGPT authorize returned %d: %s", cgRec.Code, cgRec.Body.String())
	}
	wantCGCSP := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self' https://chatgpt.com"
	if got := cgRec.Header().Get("Content-Security-Policy"); got != wantCGCSP {
		t.Fatalf("expected ChatGPT CSP=%q, got %q", wantCGCSP, got)
	}
	badResRec := httptest.NewRecorder()
	srv.ServeHTTP(badResRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+cgAuthURL+"&resource="+url.QueryEscape("https://wrong.example/mcp"), nil))
	if badResRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched resource on hub /authorize, got %d", badResRec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Gemini &lt;Test&gt;", clientID, "oauth-redirect.googleusercontent.com"} {
		if !strings.Contains(body, want) {
			t.Fatalf("consent HTML missing %q", want)
		}
	}
}

func TestHubOAuthConsentCSPFormActionOrigins(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	challenge := oauth.RandomToken(32)
	cases := []struct {
		name       string
		redirect   string
		wantOrigin string
	}{
		{
			name:       "gemini.google.com",
			redirect:   "https://gemini.google.com/oauth/callback",
			wantOrigin: "https://gemini.google.com",
		},
		{
			name:       "http 127.0.0.1 loopback",
			redirect:   "http://127.0.0.1:9999/cb",
			wantOrigin: "http://127.0.0.1:9999",
		},
		{
			name:       "https 127.0.0.1 loopback",
			redirect:   "https://127.0.0.1:9999/cb",
			wantOrigin: "https://127.0.0.1:9999",
		},
		{
			name:       "http localhost loopback",
			redirect:   "http://localhost:8080/callback",
			wantOrigin: "http://localhost:8080",
		},
		{
			name:       "https localhost loopback",
			redirect:   "https://localhost:8443/callback",
			wantOrigin: "https://localhost:8443",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cid, _ := registerHubClient(t, srv, tc.name, "none", []string{tc.redirect})
			authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(cid) +
				"&redirect_uri=" + url.QueryEscape(tc.redirect) +
				"&code_challenge=" + url.QueryEscape(challenge) + "&code_challenge_method=S256"
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("authorize for %s returned %d: %s", tc.redirect, rec.Code, rec.Body.String())
			}
			wantCSP := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self' " + tc.wantOrigin
			if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
				t.Fatalf("CSP = %q, want %q", got, wantCSP)
			}
		})
	}

	// Untrusted redirect origins must be rejected and never reflected into CSP.
	validID, _ := registerHubClient(t, srv, "valid", "none", []string{"https://gemini.google.com/oauth/callback"})
	untrusted := []string{
		"https://evil.example/callback",
		"http://gemini.google.com/oauth/callback",
		"https://127.0.0.1.evil.example/cb",
	}
	for _, bad := range untrusted {
		regBody := `{"client_name":"bad","redirect_uris":["` + bad + `"]}`
		regReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
		regReq.Header.Set("Content-Type", "application/json")
		regRec := httptest.NewRecorder()
		srv.ServeHTTP(regRec, regReq)
		if regRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 registering untrusted %s, got %d", bad, regRec.Code)
		}

		authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(validID) +
			"&redirect_uri=" + url.QueryEscape(bad) +
			"&code_challenge=" + url.QueryEscape(challenge) + "&code_challenge_method=S256"
		authRec := httptest.NewRecorder()
		srv.ServeHTTP(authRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil))
		if authRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 authorizing untrusted %s, got %d", bad, authRec.Code)
		}
		if csp := authRec.Header().Get("Content-Security-Policy"); strings.Contains(csp, "evil.example") || strings.Contains(csp, "http://gemini.google.com") {
			t.Fatalf("untrusted origin leaked into CSP: %q", csp)
		}
	}
}

func TestHubOAuthTokenClientAuth(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.Tokens = map[string]string{"alice-pass": "alice"}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	confID, confSecret := registerHubClient(t, srv, "Client-post", "client_secret_post", []string{redir})
	pubID, pubSecret := registerHubClient(t, srv, "Client-none", "none", []string{redir})
	if confSecret == "" || pubSecret != "" {
		t.Fatalf("unexpected secrets: conf=%q pub=%q", confSecret, pubSecret)
	}

	verifier := "pkce-verifier-0123456789abcdef-0123456789abcdef"

	// 1. Missing client_id rejected on authorization_code
	code := issueAuthCodeViaConsent(t, srv, confID, redir, verifier, "alice", "alice-pass")
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing client_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Public client sending client_secret is rejected with 401; mismatched client_id without secret gets 400
	code = issueAuthCodeViaConsent(t, srv, confID, redir, verifier, "alice", "alice-pass")
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {pubID},
		"client_secret": {confSecret},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for public client presenting secret, got %d: %s", rec.Code, rec.Body.String())
	}

	form.Del("client_secret")
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched client_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Confidential client missing/wrong client_secret rejected with 401
	code = issueAuthCodeViaConsent(t, srv, confID, redir, verifier, "alice", "alice-pass")
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {confID},
		"client_secret": {"wrong-secret"},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong client_secret, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Mixing BasicAuth and form client_secret rejected with 401
	code = issueAuthCodeViaConsent(t, srv, confID, redir, verifier, "alice", "alice-pass")
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_secret": {confSecret},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(confID, confSecret)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when mixing BasicAuth and form client_secret, got %d", rec.Code)
	}

	// 5. Confidential client succeeds via BasicAuth
	code = issueAuthCodeViaConsent(t, srv, confID, redir, verifier, "alice", "alice-pass")
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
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

	// 6. Refresh token rejects missing/wrong client_secret (401) without consuming token
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {confID},
		"client_secret": {"bad-secret"},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for refresh with wrong secret, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Refresh token succeeds with valid client_secret via form
	refForm.Set("client_secret", confSecret)
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for refresh with valid secret, got %d: %s", rec.Code, rec.Body.String())
	}

	// 8. Public client (token_endpoint_auth_method=none) succeeds without secret
	code = issueAuthCodeViaConsent(t, srv, pubID, redir, verifier, "alice", "alice-pass")
	form = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {pubID},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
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
	if err := os.WriteFile(cfgPath, []byte("listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \""+dir+"\"\nmin_uid = 1000\nallow_users = [\"alice\"]\ndashboard_token = \"test-dashboard-token\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.LookupUID = func(username string) (int, error) { return 1001, nil }
	var stopped []string
	cfg.StopUser = func(_ context.Context, username string) error {
		stopped = append(stopped, username)
		return nil
	}
	cfg.DashboardToken = "test-dashboard-token"
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetConfigPath(cfgPath)

	dash := srv.DashboardHandler()

	// 1. Non-loopback Host, non-loopback RemoteAddr, and forwarding headers rejected (DNS rebinding / proxy spoofing protection)
	for _, host := range []string{"evil.com", "evil.com:8766", "192.168.1.10:8766", ""} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
		req.Host = host
		req.RemoteAddr = "127.0.0.1:49439"
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-loopback Host %q, got %d", host, rec.Code)
		}
	}
	nonLoopbackRemote := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
	nonLoopbackRemote.RemoteAddr = "192.0.2.1:49439"
	rec := httptest.NewRecorder()
	dash.ServeHTTP(rec, nonLoopbackRemote)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback RemoteAddr, got %d", rec.Code)
	}
	forwardedReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
	forwardedReq.RemoteAddr = "127.0.0.1:49439"
	forwardedReq.Header.Set("X-Forwarded-For", "192.0.2.50")
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, forwardedReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for forwarded dashboard request, got %d", rec.Code)
	}

	// 2. Loopback Host + RemoteAddr variants accepted with security headers
	wantCSP := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'"
	for _, tc := range []struct{ host, remote string }{
		{"127.0.0.1:8766", "127.0.0.1:49439"},
		{"localhost:8766", "127.0.0.1:49439"},
		{"[::1]:8766", "[::1]:49439"},
		{"localhost", "127.0.0.1:49439"},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
		req.Host = tc.host
		req.RemoteAddr = tc.remote
		req.Header.Set("Authorization", "Bearer test-dashboard-token")
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for loopback Host %q, got %d", tc.host, rec.Code)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing X-Frame-Options=DENY for Host %q", tc.host)
		}
		if rec.Header().Get("Content-Security-Policy") != wantCSP {
			t.Fatalf("unexpected CSP for Host %q: %q", tc.host, rec.Header().Get("Content-Security-Policy"))
		}
	}

	getDashboardCSRF := func() *http.Cookie {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
		req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Authorization", "Bearer test-dashboard-token")
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / failed: %d", rec.Code)
		}
		var csrfCookie *http.Cookie
		for _, c := range rec.Result().Cookies() {
			if c.Name == hub.DashboardCSRFCookieName {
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
	rec = httptest.NewRecorder()
	reloadNoCSRF := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/reload", nil)
	reloadNoCSRF.RemoteAddr = "127.0.0.1:49439"
	reloadNoCSRF.Header.Set("Authorization", "Bearer test-dashboard-token")
	dash.ServeHTTP(rec, reloadNoCSRF)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /action/reload without CSRF, got %d", rec.Code)
	}

	// 4. POST /action/reload with valid CSRF succeeds (303)
	csrf := getDashboardCSRF()
	form := url.Values{"csrf_token": {csrf.Value}}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/reload", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Authorization", "Bearer test-dashboard-token")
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
	req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Authorization", "Bearer test-dashboard-token")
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
	req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Authorization", "Bearer test-dashboard-token")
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
	req.RemoteAddr = "127.0.0.1:49439"
		req.Header.Set("Authorization", "Bearer test-dashboard-token")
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
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = nil
	cfg.Tokens = map[string]string{"tok-alice": "alice"}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := srv.AuthorizeUser("alice"); err == nil {
		t.Fatal("expected AuthorizeUser to fail closed when allow_users is empty")
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_users is empty, got %d", rec.Code)
	}
}

func TestHubCorruptStatePathReturnsError(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "hub-oauth.json")
	if err := os.WriteFile(statePath, []byte(`{corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "hub.toml")
	cfgText := "listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \"" + dir + "\"\nstate_path = \"" + statePath + "\"\nmin_uid = 1000\nallow_users = [\"alice\"]\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.New(cfg); err == nil {
		t.Fatal("expected hub.New to return error for corrupt OAuth state JSON")
	}
	if _, err := hub.ManageUser(cfgPath, "revoke-user", "alice"); err == nil {
		t.Fatal("expected ManageUser(revoke-user) to return error for corrupt OAuth state JSON")
	}
}

func TestHubReloadConfigInvalidatesRevokedOAuthTokens(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	statePath := filepath.Join(dir, "hub-oauth.json")
	cfgText := "listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \"" + dir + "\"\nstate_path = \"" + statePath + "\"\nmin_uid = 1000\nallow_users = [\"alice\", \"bob\"]\n[tokens]\n\"alice-pass\" = \"alice\"\n\"bob-pass\" = \"bob\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	cfg.DisableWake = true
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Prepare a worker socket for bob so we can verify bob's token still resolves after alice is revoked.
	bobDir := filepath.Join(dir, "bob")
	if err := os.MkdirAll(bobDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(bobDir, hub.SocketFilename))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"principal":"` + r.Header.Get(hub.PrincipalHeader) + `"}`))
	})}
	go func() { _ = wSrv.Serve(ln) }()
	defer wSrv.Close()

	redir := "https://oauth-redirect.googleusercontent.com/r/test"
	clientID, clientSecret := registerHubClient(t, srv, "Test", "client_secret_post", []string{redir})
	issueUserTokens := func(user, pass string) (string, string) {
		verifier := "verifier-" + user + "-0123456789abcdef0123456789abcdef"
		code := issueAuthCodeViaConsent(t, srv, clientID, redir, verifier, user, pass)
		tokForm := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {clientID},
			"client_secret": {clientSecret},
			"redirect_uri":  {redir},
			"code_verifier": {verifier},
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(tokForm.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("token(%s) failed: %d %s", user, rec.Code, rec.Body.String())
		}
		var out struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.AccessToken, out.RefreshToken
	}

	aliceAccess, aliceRefresh := issueUserTokens("alice", "alice-pass")
	bobAccess, _ := issueUserTokens("bob", "bob-pass")

	// Revoke alice via ManageUser (updates hub.toml and purges state_path) + ReloadConfig (SIGHUP)
	if _, err := hub.ManageUser(cfgPath, "revoke-user", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+aliceAccess)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected alice OAuth access token to be invalidated immediately after ReloadConfig, got %d", rec.Code)
	}

	// Refresh token for alice must also fail
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {aliceRefresh},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for revoked user's refresh token, got %d: %s", rec.Code, rec.Body.String())
	}

	// Bob's token must still resolve
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+bobAccess)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"principal":"hub:bob"`) {
		t.Fatalf("expected bob oauth token to remain valid, got %d %s", rec.Code, rec.Body.String())
	}

	// Manual edit removing bob from allow_users (without modifying state_path on disk) + ReloadConfig must also purge in-memory tokens
	cfgTextNoBob := "listen = \"127.0.0.1:8765\"\npublic_url = \"https://mcp.example.com\"\nsocket_dir = \"" + dir + "\"\nstate_path = \"" + statePath + "\"\nmin_uid = 1000\nallow_users = []\n"
	if err := os.WriteFile(cfgPath, []byte(cfgTextNoBob), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+bobAccess)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected bob OAuth token to be purged from memory after allow_users removal + ReloadConfig, got %d", rec.Code)
	}
}
