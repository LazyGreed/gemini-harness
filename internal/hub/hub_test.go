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
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regResp)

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

	// Hub Admin Dashboard HTML + JSON status
	dash := srv.DashboardHandler()
	rec := httptest.NewRecorder()
	dash.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("dashboard /api/status failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	dash.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Gemini Harness Hub") {
		t.Fatalf("dashboard / failed: %d", rec.Code)
	}
	if err := validateLoopbackListen("0.0.0.0:8766"); err == nil {
		t.Fatal("expected non-loopback dashboard_listen to fail")
	}
}
