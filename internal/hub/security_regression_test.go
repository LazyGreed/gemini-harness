package hub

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

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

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
	st := oauthState{
		Clients: map[string]oauthClient{
			"client-1": {
				ID:           "client-1",
				AuthMethod:   oauth.AuthNone,
				Name:         "Test Client",
				RedirectURIs: []string{"http://127.0.0.1:8080/cb"},
				CreatedAt:    now,
				LastUsedAt:   now,
			},
		},
		Tokens: map[string]oauthTokenRecord{
			HashToken(aliceAccess): {
				TokenHash: HashToken(aliceAccess),
				Username:  "alice",
				ClientID:  "client-1",
				Kind:      "access",
				ExpiresAt: now.Add(time.Hour),
			},
			HashToken(aliceRefresh): {
				TokenHash: HashToken(aliceRefresh),
				Username:  "alice",
				ClientID:  "client-1",
				Kind:      "refresh",
				ExpiresAt: now.Add(24 * time.Hour),
			},
			HashToken(bobAccess): {
				TokenHash: HashToken(bobAccess),
				Username:  "bob",
				ClientID:  "client-1",
				Kind:      "access",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	if err := oauth.WriteJSONAtomic(statePath, st, maxOAuthStateSize, nil); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.LookupUID = func(string) (int, error) { return 1001, nil }
	cfg.DisableWake = true
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Seed an in-memory pending auth code for alice as well.
	srv.oauthMu.Lock()
	srv.codes[oauth.SHA256Hex("pending-alice-code")] = authCodeRecord{
		ClientID:  "client-1",
		Username:  "alice",
		ExpiresAt: now.Add(5 * time.Minute),
	}
	srv.oauthMu.Unlock()

	// Rotate alice's token via ManageUser.
	rotated, err := ManageUser(cfgPath, "rotate-token", "alice")
	if err != nil || rotated.Token == "" || rotated.Token == "ghs_alice_initial_secret" {
		t.Fatalf("rotate-token failed: %v %+v", err, rotated)
	}

	// Verify persisted hub-oauth.json purged alice's grants while retaining bob's.
	var persisted oauthState
	if err := oauth.ReadJSONFile(statePath, &persisted, true, maxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted.Tokens[HashToken(aliceAccess)]; exists {
		t.Fatal("alice access token still persisted after rotate-token")
	}
	if _, exists := persisted.Tokens[HashToken(aliceRefresh)]; exists {
		t.Fatal("alice refresh token still persisted after rotate-token")
	}
	if _, exists := persisted.Tokens[HashToken(bobAccess)]; !exists {
		t.Fatal("bob access token unexpectedly purged by alice rotate-token")
	}

	// Reload running hub server and verify in-memory access, refresh, and pending codes are invalidated.
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.resolveOAuthToken(aliceAccess); ok {
		t.Fatal("alice OAuth access token still resolved after ReloadConfig")
	}
	if _, ok := srv.resolveOAuthToken(bobAccess); !ok {
		t.Fatal("bob OAuth access token stopped resolving after alice rotate-token")
	}
	srv.oauthMu.Lock()
	_, codeExists := srv.codes[oauth.SHA256Hex("pending-alice-code")]
	srv.oauthMu.Unlock()
	if codeExists {
		t.Fatal("alice pending auth code was not purged on ReloadConfig after token rotation")
	}

	// Attempt refresh token grant with alice's old refresh token -> must fail with 400 invalid_grant.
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
	// 1. Config.Validate rejects dashboard_listen without dashboard_token.
	badCfg := DefaultConfig()
	badCfg.DashboardListen = "127.0.0.1:8766"
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected Validate() to reject dashboard_listen without dashboard_token")
	}

	// 2. When dashboard_token is unset, mutating actions are disabled (403) even from loopback.
	stopped := []string{}
	cfgNoTok := DefaultConfig()
	cfgNoTok.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfgNoTok.AllowUsers = []string{"alice"}
	cfgNoTok.LookupUID = func(string) (int, error) { return 1001, nil }
	cfgNoTok.StopUser = func(_ context.Context, u string) error {
		stopped = append(stopped, u)
		return nil
	}
	srvNoTok, err := New(cfgNoTok)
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

	// 3. When dashboard_token is set, all endpoints require Bearer or Basic admin auth.
	cfgAuth := DefaultConfig()
	cfgAuth.DashboardListen = "127.0.0.1:8766"
	cfgAuth.DashboardToken = "super-secret-admin-token"
	cfgAuth.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfgAuth.AllowUsers = []string{"alice"}
	cfgAuth.LookupUID = func(string) (int, error) { return 1001, nil }
	cfgAuth.StopUser = func(_ context.Context, u string) error {
		stopped = append(stopped, u)
		return nil
	}
	srvAuth, err := New(cfgAuth)
	if err != nil {
		t.Fatal(err)
	}
	dashAuth := srvAuth.DashboardHandler()

	// Unauthenticated requests get 401.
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

	// Wrong token gets 401.
	badReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/api/status", nil)
	badReq.RemoteAddr = "127.0.0.1:49003"
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	rec = httptest.NewRecorder()
	dashAuth.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong bearer token, got %d", rec.Code)
	}

	// Valid Bearer token gets 200 and CSRF cookie, then authenticated POST /action/stop succeeds (303).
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
		if c.Name == DashboardCSRFCookieName {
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
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.DashboardToken = "admin-secret"
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Shrink OAuth CSRF cap for fast deterministic overflow testing.
	srv.csrf = oauth.NewBoundedCSRFStore(csrfTokenTTL, 4)

	// Register one client.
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

	// Issue a dashboard CSRF token first; flooding OAuth /authorize must NOT evict it.
	dash := srv.DashboardHandler()
	dashReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
	dashReq.RemoteAddr = "127.0.0.1:50000"
	dashReq.Header.Set("Authorization", "Bearer admin-secret")
	dashRec := httptest.NewRecorder()
	dash.ServeHTTP(dashRec, dashReq)
	var dashCSRF *http.Cookie
	for _, c := range dashRec.Result().Cookies() {
		if c.Name == DashboardCSRFCookieName {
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

	// Exceed rateLimitMaxHits from a single IP -> must return 429 Too Many Requests.
	got429 := false
	for i := range rateLimitMaxHits + 5 {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+authURL, nil)
		req.RemoteAddr = "198.51.100.99:20000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if i < rateLimitMaxHits && rec.Code != http.StatusOK {
			t.Fatalf("authorize #%d expected 200, got %d", i+1, rec.Code)
		}
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected GET /authorize to return 429 after exceeding rate limit")
	}
	if got := srv.csrf.Len(); got > 4 {
		t.Fatalf("OAuth CSRFStore exceeded cap 4: got %d", got)
	}
	// Dashboard CSRF token must still be intact in isolated dashCSRF store.
	verifyReq := httptest.NewRequest(http.MethodPost, "/", nil)
	verifyReq.AddCookie(dashCSRF)
	if !srv.dashCSRF.Verify(verifyReq, "dash:", DashboardCSRFCookieName, dashCSRF.Value) {
		t.Fatal("dashboard CSRF token was evicted by OAuth /authorize flood")
	}
}

func TestDCRValidationCapAndLRUEviction(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.Now = func() time.Time { return now }
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.maxClients = 3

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

	// 1. Oversized client_name and redirect_uri rejected with 400.
	if rec := register("198.51.100.1", strings.Repeat("A", maxClientNameLen+1), "http://127.0.0.1:8080/cb"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized client_name, got %d", rec.Code)
	}
	longURI := "http://127.0.0.1:8080/" + strings.Repeat("x", maxRedirectURILen)
	if rec := register("198.51.100.2", "ok", longURI); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized redirect_uri, got %d", rec.Code)
	}

	// 2. Register 3 clients; pin client 1 with an active token; client 4 evicts client 2 (oldest unreferenced).
	var ids []string
	for i := range 3 {
		now = now.Add(time.Minute)
		rec := register("198.51.100.10", "c", "http://127.0.0.1:8080/cb")
		if rec.Code != http.StatusCreated {
			t.Fatalf("register %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
		var out struct {
			ClientID string `json:"client_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		ids = append(ids, out.ClientID)
	}
	srv.oauthMu.Lock()
	srv.oauth.Tokens["tok-c0"] = oauthTokenRecord{
		TokenHash: "tok-c0",
		Username:  "alice",
		ClientID:  ids[0],
		Kind:      "access",
		ExpiresAt: now.Add(time.Hour),
	}
	srv.oauthMu.Unlock()

	now = now.Add(time.Minute)
	rec4 := register("198.51.100.11", "c4", "http://127.0.0.1:8080/cb")
	if rec4.Code != http.StatusCreated {
		t.Fatalf("register 4 failed: %d %s", rec4.Code, rec4.Body.String())
	}
	var out4 struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec4.Body.Bytes(), &out4)

	srv.oauthMu.Lock()
	clientCount := len(srv.oauth.Clients)
	_, c0Exists := srv.oauth.Clients[ids[0]]
	_, c1Exists := srv.oauth.Clients[ids[1]]
	_, c2Exists := srv.oauth.Clients[ids[2]]
	_, c4Exists := srv.oauth.Clients[out4.ClientID]
	srv.oauthMu.Unlock()

	if clientCount != 3 || !c0Exists || c1Exists || !c2Exists || !c4Exists {
		t.Fatalf("unexpected eviction state: count=%d c0=%v c1=%v c2=%v c4=%v", clientCount, c0Exists, c1Exists, c2Exists, c4Exists)
	}

	// 3. Pin all 3 remaining clients -> next registration returns 503 capacity error.
	srv.oauthMu.Lock()
	srv.oauth.Tokens["tok-c2"] = oauthTokenRecord{TokenHash: "tok-c2", Username: "alice", ClientID: ids[2], Kind: "access", ExpiresAt: now.Add(time.Hour)}
	srv.oauth.Tokens["tok-c4"] = oauthTokenRecord{TokenHash: "tok-c4", Username: "alice", ClientID: out4.ClientID, Kind: "access", ExpiresAt: now.Add(time.Hour)}
	srv.oauthMu.Unlock()

	rec5 := register("198.51.100.12", "c5", "http://127.0.0.1:8080/cb")
	if rec5.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when all client slots are pinned by active grants, got %d: %s", rec5.Code, rec5.Body.String())
	}
}

func TestOAuthRateLimiterBehindTrustedProxyPreventsGlobalLockout(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StatePath = filepath.Join(t.TempDir(), "hub-oauth.json")
	cfg.AllowUsers = []string{"alice"}
	cfg.TrustedProxyCIDRs = []string{"127.0.0.1/32"}
	cfg.TrustCloudflare = true
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	regBody := `{"client_name":"Client","redirect_uris":["http://127.0.0.1:8080/cb"],"token_endpoint_auth_method":"none"}`

	// Caller A exhausts its register rate limit behind loopback reverse proxy.
	for i := range rateLimitMaxHits {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
		req.RemoteAddr = "127.0.0.1:51000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("CF-Connecting-IP", "198.51.100.10")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("caller A request %d failed: %d", i+1, rec.Code)
		}
	}
	reqABlocked := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/register", strings.NewReader(regBody))
	reqABlocked.RemoteAddr = "127.0.0.1:51001"
	reqABlocked.Header.Set("Content-Type", "application/json")
	reqABlocked.Header.Set("CF-Connecting-IP", "198.51.100.10")
	recA := httptest.NewRecorder()
	srv.ServeHTTP(recA, reqABlocked)
	if recA.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for caller A after %d hits, got %d", rateLimitMaxHits, recA.Code)
	}

	// Caller B behind the same 127.0.0.1 proxy must NOT be locked out.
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
