package hub_test

import (
	"context"
	"encoding/json"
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

func exchangeCodeForAccessToken(t *testing.T, srv *hub.Server, clientID, redirectURI, code, verifier string) string {
	t.Helper()
	form := url.Values{
		"grant_type":    {oauth.GrantCode},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code":          {code},
		"code_verifier": {verifier},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.RemoteAddr = "198.51.100.51:30002"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /token failed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.AccessToken
}

func TestRotateTokenRevokesPersistedAndInMemoryOAuthGrants(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	statePath := filepath.Join(dir, "hub-oauth.json")

	rawCfg := `listen = "127.0.0.1:8765"
public_url = "https://hub.example.ts.net"
socket_dir = "` + dir + `"
state_path = "` + statePath + `"
min_uid = 1000
allow_users = ["alice", "bob"]

[tokens]
"ghs_alice_initial_secret" = "alice"
"ghs_bob_initial_secret" = "bob"
`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	aliceAccess := "ghub_alice_access_token_value"
	aliceRefresh := "ghubr_alice_refresh_token_value"
	bobAccess := "ghub_bob_access_token_value"
	now := time.Now()
	st := persistedOAuthState{
		Clients: map[string]persistedOAuthClient{
			"client-1": {
				ID:           "client-1",
				AuthMethod:   oauth.AuthNone,
				Name:         "Test Client",
				RedirectURIs: []string{"http://127.0.0.1:8080/cb"},
				CreatedAt:    now,
				LastUsedAt:   now,
			},
		},
		Tokens: map[string]persistedOAuthToken{
			hub.HashToken(aliceAccess): {
				TokenHash: hub.HashToken(aliceAccess),
				Username:  "alice",
				ClientID:  "client-1",
				Kind:      "access",
				ExpiresAt: now.Add(time.Hour),
			},
			hub.HashToken(aliceRefresh): {
				TokenHash: hub.HashToken(aliceRefresh),
				Username:  "alice",
				ClientID:  "client-1",
				Kind:      "refresh",
				ExpiresAt: now.Add(24 * time.Hour),
			},
			hub.HashToken(bobAccess): {
				TokenHash: hub.HashToken(bobAccess),
				Username:  "bob",
				ClientID:  "client-1",
				Kind:      "access",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	if err := oauth.WriteJSONAtomic(statePath, st, testMaxOAuthStateSize, nil); err != nil {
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

	verifier := oauth.RandomToken(32)
	pendingCode := issueAuthCodeViaConsent(t, srv, "client-1", "http://127.0.0.1:8080/cb", verifier, "alice", "ghs_alice_initial_secret")

	rotated, err := hub.ManageUser(cfgPath, "rotate-token", "alice")
	if err != nil || rotated.Token == "" || rotated.Token == "ghs_alice_initial_secret" {
		t.Fatalf("rotate-token failed: %v %+v", err, rotated)
	}

	var persisted persistedOAuthState
	if err := oauth.ReadJSONFile(statePath, &persisted, true, testMaxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted.Tokens[hub.HashToken(aliceAccess)]; exists {
		t.Fatal("alice access token still persisted after rotate-token")
	}
	if _, exists := persisted.Tokens[hub.HashToken(aliceRefresh)]; exists {
		t.Fatal("alice refresh token still persisted after rotate-token")
	}
	if _, exists := persisted.Tokens[hub.HashToken(bobAccess)]; !exists {
		t.Fatal("bob access token unexpectedly purged by alice rotate-token")
	}

	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if bearerAccepted(srv, aliceAccess) {
		t.Fatal("alice OAuth access token still resolved after ReloadConfig")
	}
	if !bearerAccepted(srv, bobAccess) {
		t.Fatal("bob OAuth access token stopped resolving after alice rotate-token")
	}

	// Pending auth code for alice must be rejected after ReloadConfig.
	codeForm := url.Values{
		"grant_type":    {oauth.GrantCode},
		"client_id":     {"client-1"},
		"redirect_uri":  {"http://127.0.0.1:8080/cb"},
		"code":          {pendingCode},
		"code_verifier": {verifier},
	}
	codeReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(codeForm.Encode()))
	codeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	codeRec := httptest.NewRecorder()
	srv.ServeHTTP(codeRec, codeReq)
	if codeRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid_grant for rotated user's pending auth code, got %d: %s", codeRec.Code, codeRec.Body.String())
	}

	// Refresh token grant with alice's old refresh token must fail with 400.
	form := url.Values{
		"grant_type":    {oauth.GrantRefresh},
		"client_id":     {"client-1"},
		"refresh_token": {aliceRefresh},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid_grant for rotated user's refresh token, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardRequiresAdminAuthAndDisablesUnauthenticatedMutations(t *testing.T) {
	badCfg := hub.DefaultConfig()
	badCfg.DashboardListen = "127.0.0.1:8766"
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected Validate() to reject dashboard_listen without dashboard_token")
	}

	stopped := []string{}
	cfgNoTok := hub.DefaultConfig()
	cfgNoTok.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfgNoTok.AllowUsers = []string{"alice"}
	cfgNoTok.LookupUID = func(string) (int, error) { return 1001, nil }
	cfgNoTok.StopUser = func(_ context.Context, u string) error {
		stopped = append(stopped, u)
		return nil
	}
	srvNoTok, err := hub.New(cfgNoTok)
	if err != nil {
		t.Fatal(err)
	}
	dashNoTok := srvNoTok.DashboardHandler()

	getRoot := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
	getRoot.RemoteAddr = "127.0.0.1:49000"
	rec := httptest.NewRecorder()
	dashNoTok.ServeHTTP(rec, getRoot)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 read-only dashboard without token, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `action="/action/stop"`) || strings.Contains(rec.Body.String(), `action="/action/reload"`) {
		t.Fatal("unauthenticated dashboard HTML must not render mutation forms when dashboard_token is unset")
	}

	for _, path := range []string{"/action/stop", "/action/reload"} {
		form := url.Values{"username": {"alice"}}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766"+path, strings.NewReader(form.Encode()))
		req.RemoteAddr = "127.0.0.1:49001"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec = httptest.NewRecorder()
		dashNoTok.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on %s without dashboard_token, got %d", path, rec.Code)
		}
	}
	if len(stopped) != 0 {
		t.Fatalf("stopUser must not be invoked without admin auth, got %v", stopped)
	}

	cfgAuth := hub.DefaultConfig()
	cfgAuth.DashboardListen = "127.0.0.1:8766"
	cfgAuth.DashboardToken = "super-secret-admin-token"
	cfgAuth.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfgAuth.AllowUsers = []string{"alice"}
	cfgAuth.LookupUID = func(string) (int, error) { return 1001, nil }
	cfgAuth.StopUser = func(_ context.Context, u string) error {
		stopped = append(stopped, u)
		return nil
	}
	srvAuth, err := hub.New(cfgAuth)
	if err != nil {
		t.Fatal(err)
	}
	dashAuth := srvAuth.DashboardHandler()

	for _, target := range []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/api/status"},
		{http.MethodPost, "/action/stop"},
		{http.MethodPost, "/action/reload"},
	} {
		req := httptest.NewRequest(target.method, "http://127.0.0.1:8766"+target.path, nil)
		req.RemoteAddr = "127.0.0.1:49002"
		rec = httptest.NewRecorder()
		dashAuth.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated %s %s, got %d", target.method, target.path, rec.Code)
		}
	}

	badReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
	badReq.RemoteAddr = "127.0.0.1:49003"
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	rec = httptest.NewRecorder()
	dashAuth.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong bearer token, got %d", rec.Code)
	}

	okGet := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
	okGet.RemoteAddr = "127.0.0.1:49004"
	okGet.Header.Set("Authorization", "Bearer super-secret-admin-token")
	rec = httptest.NewRecorder()
	dashAuth.ServeHTTP(rec, okGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for authenticated GET /, got %d", rec.Code)
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == hub.DashboardCSRFCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatal("missing dashboard CSRF cookie on authenticated GET /")
	}

	stopForm := url.Values{"csrf_token": {csrfCookie.Value}, "username": {"alice"}}
	stopReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/stop", strings.NewReader(stopForm.Encode()))
	stopReq.RemoteAddr = "127.0.0.1:49005"
	stopReq.SetBasicAuth("admin", "super-secret-admin-token")
	stopReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	stopReq.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	dashAuth.ServeHTTP(rec, stopReq)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for authenticated POST /action/stop, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(stopped) != 1 || stopped[0] != "alice" {
		t.Fatalf("expected alice stopped, got %v", stopped)
	}
}

func TestAuthorizeRateLimitAndIsolatedBoundedCSRFStore(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.DashboardToken = "admin-secret"
	cfg.MaxOAuthCSRFTokens = 4
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	cfg.StopUser = func(context.Context, string) error { return nil }
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	regBody := `{"client_name":"Test","redirect_uris":["http://127.0.0.1:8080/cb"],"token_endpoint_auth_method":"none"}`
	regReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
	regReq.RemoteAddr = "198.51.100.1:10000"
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	srv.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register failed: %d %s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatal(err)
	}

	dash := srv.DashboardHandler()
	dashReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
	dashReq.RemoteAddr = "127.0.0.1:50000"
	dashReq.Header.Set("Authorization", "Bearer admin-secret")
	dashRec := httptest.NewRecorder()
	dash.ServeHTTP(dashRec, dashReq)
	var dashCSRF *http.Cookie
	for _, c := range dashRec.Result().Cookies() {
		if c.Name == hub.DashboardCSRFCookieName {
			dashCSRF = c
		}
	}
	if dashCSRF == nil {
		t.Fatal("expected dashboard CSRF cookie")
	}

	challenge := oauth.RandomToken(32)
	authURL := "/authorize?response_type=code&client_id=" + url.QueryEscape(regResp.ClientID) +
		"&redirect_uri=" + url.QueryEscape("http://127.0.0.1:8080/cb") +
		"&code_challenge=" + url.QueryEscape(challenge) +
		"&code_challenge_method=S256&scope=mcp"

	got429 := false
	okCount := 0
	for range 50 {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil)
		req.RemoteAddr = "198.51.100.99:20000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			okCount++
			continue
		}
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
		t.Fatalf("unexpected authorize status %d", rec.Code)
	}
	if !got429 || okCount == 0 {
		t.Fatalf("expected 200s followed by 429, got okCount=%d got429=%v", okCount, got429)
	}

	// Dashboard CSRF token must still be accepted by the dashboard despite OAuth /authorize flood.
	stopForm := url.Values{"csrf_token": {dashCSRF.Value}, "username": {"alice"}}
	stopReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/action/stop", strings.NewReader(stopForm.Encode()))
	stopReq.RemoteAddr = "127.0.0.1:50001"
	stopReq.Header.Set("Authorization", "Bearer admin-secret")
	stopReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	stopReq.AddCookie(dashCSRF)
	stopRec := httptest.NewRecorder()
	dash.ServeHTTP(stopRec, stopReq)
	if stopRec.Code != http.StatusSeeOther {
		t.Fatalf("dashboard CSRF token was evicted by OAuth /authorize flood: got %d %s", stopRec.Code, stopRec.Body.String())
	}
}

func TestDCRValidationCapAndLRUEviction(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.Tokens = map[string]string{"ghs_alice_secret": "alice"}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	cfg.Now = func() time.Time { return now }
	cfg.MaxRegisteredClients = 3
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	register := func(ip, name, redir string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(map[string]any{
			"client_name":                name,
			"redirect_uris":              []string{redir},
			"token_endpoint_auth_method": "none",
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(string(payload)))
		req.RemoteAddr = ip + ":40000"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	if rec := register("198.51.100.1", strings.Repeat("A", 300), "http://127.0.0.1:8080/cb"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized client_name, got %d", rec.Code)
	}
	longURI := "http://127.0.0.1:8080/" + strings.Repeat("x", 600)
	if rec := register("198.51.100.2", "ok", longURI); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized redirect_uri, got %d", rec.Code)
	}

	const redirectURI = "http://127.0.0.1:8080/cb"
	var ids []string
	for i := range 3 {
		now = now.Add(time.Minute)
		rec := register("198.51.100.10", "c", redirectURI)
		if rec.Code != http.StatusCreated {
			t.Fatalf("register %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
		var out struct {
			ClientID string `json:"client_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		ids = append(ids, out.ClientID)
	}

	// Pin client 0 with an active OAuth token via real consent + token exchange.
	v0 := oauth.RandomToken(32)
	c0 := issueAuthCodeViaConsent(t, srv, ids[0], redirectURI, v0, "alice", "ghs_alice_secret")
	_ = exchangeCodeForAccessToken(t, srv, ids[0], redirectURI, c0, v0)

	// Register client 4 -> should evict client 1 (oldest unreferenced).
	now = now.Add(time.Minute)
	rec4 := register("198.51.100.11", "c4", redirectURI)
	if rec4.Code != http.StatusCreated {
		t.Fatalf("register 4 failed: %d %s", rec4.Code, rec4.Body.String())
	}
	var out4 struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec4.Body.Bytes(), &out4)

	var persisted persistedOAuthState
	if err := oauth.ReadJSONFile(cfg.StatePath, &persisted, true, testMaxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	_, c0Exists := persisted.Clients[ids[0]]
	_, c1Exists := persisted.Clients[ids[1]]
	_, c2Exists := persisted.Clients[ids[2]]
	_, c4Exists := persisted.Clients[out4.ClientID]
	if len(persisted.Clients) != 3 || !c0Exists || c1Exists || !c2Exists || !c4Exists {
		t.Fatalf("unexpected eviction state: count=%d c0=%v c1=%v c2=%v c4=%v", len(persisted.Clients), c0Exists, c1Exists, c2Exists, c4Exists)
	}

	// Pin remaining 2 clients -> next registration returns 503 capacity error.
	v2 := oauth.RandomToken(32)
	code2 := issueAuthCodeViaConsent(t, srv, ids[2], redirectURI, v2, "alice", "ghs_alice_secret")
	_ = exchangeCodeForAccessToken(t, srv, ids[2], redirectURI, code2, v2)

	v4 := oauth.RandomToken(32)
	code4 := issueAuthCodeViaConsent(t, srv, out4.ClientID, redirectURI, v4, "alice", "ghs_alice_secret")
	_ = exchangeCodeForAccessToken(t, srv, out4.ClientID, redirectURI, code4, v4)

	rec5 := register("198.51.100.12", "c5", redirectURI)
	if rec5.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when all client slots are pinned by active grants, got %d: %s", rec5.Code, rec5.Body.String())
	}
}

func TestOAuthRateLimiterBehindTrustedProxyPreventsGlobalLockout(t *testing.T) {
	cfg := hub.DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.TrustedProxyCIDRs = []string{"127.0.0.1/32"}
	cfg.TrustCloudflare = true
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	regBody := `{"client_name":"Client","redirect_uris":["http://127.0.0.1:8080/cb"],"token_endpoint_auth_method":"none"}`

	got429 := false
	created := 0
	for range 50 {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
		req.RemoteAddr = "127.0.0.1:51000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("CF-Connecting-IP", "198.51.100.10")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code == http.StatusCreated {
			created++
			continue
		}
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
		t.Fatalf("caller A unexpected status: %d", rec.Code)
	}
	if !got429 || created == 0 {
		t.Fatalf("expected 201s followed by 429 for caller A, got created=%d got429=%v", created, got429)
	}

	reqB := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
	reqB.RemoteAddr = "127.0.0.1:51002"
	reqB.Header.Set("Content-Type", "application/json")
	reqB.Header.Set("CF-Connecting-IP", "203.0.113.20")
	recB := httptest.NewRecorder()
	srv.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusCreated {
		t.Fatalf("caller B behind trusted proxy was globally locked out: got %d %s", recB.Code, recB.Body.String())
	}
}
