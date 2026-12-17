package hub_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hub"
)

func TestHubLoadConfigRejectsUnknownTOMLKeys(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	content := `listen = "127.0.0.1:8765"
public_url = "https://hub.example.com"
allow_users = ["alice"]
unknown_typo_key = true
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.LoadConfig(cfgPath); err == nil || !strings.Contains(err.Error(), "unknown_typo_key") {
		t.Fatalf("expected unknown TOML key error, got: %v", err)
	}
}

func TestHubHealthzMinimalAndHostValidation(t *testing.T) {
	cfg := hub.Config{
		Listen:     "127.0.0.1:8765",
		PublicURL:  "https://hub.example.com",
		SocketDir:  t.TempDir(),
		AllowUsers: []string{"alice", "bob"},
		MinUID:     1000,
		LookupUID:  func(string) (int, error) { return 1001, nil },
	}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Untrusted Host header must be rejected with 403.
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodGet, "http://evil.attacker.example/healthz", nil)
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted Host, got %d", badRec.Code)
	}

	// Configured PublicURL host is accepted and /healthz returns minimal {"ok":true}.
	okRec := httptest.NewRecorder()
	okReq := httptest.NewRequest(http.MethodGet, "https://hub.example.com/healthz", nil)
	srv.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for PublicURL host /healthz, got %d", okRec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(okRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if len(body) != 1 || body["ok"] != true {
		t.Fatalf("expected minimal {\"ok\":true} on /healthz, got: %v", body)
	}
}

func TestHubAllowedHostDefaultPorts(t *testing.T) {
	cases := []struct {
		name      string
		publicURL string
		host      string
		wantCode  int
	}{
		{
			name:      "https omits port allows bare host",
			publicURL: "https://hub.example.com",
			host:      "hub.example.com",
			wantCode:  http.StatusOK,
		},
		{
			name:      "https omits port allows explicit 443",
			publicURL: "https://hub.example.com",
			host:      "hub.example.com:443",
			wantCode:  http.StatusOK,
		},
		{
			name:      "https omits port allows uppercase host with 443",
			publicURL: "https://hub.example.com",
			host:      "HUB.EXAMPLE.COM:443",
			wantCode:  http.StatusOK,
		},
		{
			name:      "https omits port rejects 80",
			publicURL: "https://hub.example.com",
			host:      "hub.example.com:80",
			wantCode:  http.StatusForbidden,
		},
		{
			name:      "https omits port rejects non-default port",
			publicURL: "https://hub.example.com",
			host:      "hub.example.com:8443",
			wantCode:  http.StatusForbidden,
		},
		{
			name:      "https explicit 443 allows bare host",
			publicURL: "https://hub.example.com:443",
			host:      "hub.example.com",
			wantCode:  http.StatusOK,
		},
		{
			name:      "https explicit 443 allows explicit 443",
			publicURL: "https://hub.example.com:443",
			host:      "hub.example.com:443",
			wantCode:  http.StatusOK,
		},
		{
			name:      "http omits port allows bare host",
			publicURL: "http://hub.example.com",
			host:      "hub.example.com",
			wantCode:  http.StatusOK,
		},
		{
			name:      "http omits port allows explicit 80",
			publicURL: "http://hub.example.com",
			host:      "hub.example.com:80",
			wantCode:  http.StatusOK,
		},
		{
			name:      "http omits port rejects 443",
			publicURL: "http://hub.example.com",
			host:      "hub.example.com:443",
			wantCode:  http.StatusForbidden,
		},
		{
			name:      "https custom port requires matching port",
			publicURL: "https://hub.example.com:8443",
			host:      "hub.example.com:8443",
			wantCode:  http.StatusOK,
		},
		{
			name:      "https custom port rejects bare host",
			publicURL: "https://hub.example.com:8443",
			host:      "hub.example.com",
			wantCode:  http.StatusForbidden,
		},
		{
			name:      "https custom port rejects 443",
			publicURL: "https://hub.example.com:8443",
			host:      "hub.example.com:443",
			wantCode:  http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := hub.New(hub.Config{
				Listen:     "127.0.0.1:8765",
				PublicURL:  tc.publicURL,
				SocketDir:  t.TempDir(),
				AllowUsers: []string{"alice"},
				MinUID:     1000,
				LookupUID:  func(string) (int, error) { return 1001, nil },
			})
			if err != nil {
				t.Fatalf("hub.New: %v", err)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "http://placeholder/healthz", nil)
			req.Host = tc.host
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("Host=%q PublicURL=%q: got %d, want %d (body=%q)", tc.host, tc.publicURL, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestHubRefreshTokenReuseRevokesFamilyAndTokenRateLimited(t *testing.T) {
	dir := t.TempDir()
	cfg := hub.Config{
		Listen:     "127.0.0.1:8765",
		PublicURL:  "https://hub.example.com",
		SocketDir:  dir,
		StatePath:  filepath.Join(dir, "hub-oauth.json"),
		AllowUsers: []string{"alice"},
		Tokens:     map[string]string{"alice-pass": "alice"},
		MinUID:     1000,
		LookupUID:  func(string) (int, error) { return 1001, nil },
	}
	srv, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	clientID, clientSecret := registerHubClient(t, srv, "reuse-client", "client_secret_post", []string{"https://gemini.google.com/callback"})
	verifier := "pkce-verifier-for-refresh-reuse-test-1234567890"
	code := issueAuthCodeViaConsent(t, srv, clientID, "https://gemini.google.com/callback", verifier, "alice", "alice-pass")

	// Exchange code -> initial (access1, refresh1).
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"https://gemini.google.com/callback"},
		"code_verifier": {verifier},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code exchange failed: %d %s", rec.Code, rec.Body.String())
	}
	var pairA map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pairA); err != nil {
		t.Fatal(err)
	}
	refreshA := pairA["refresh_token"].(string)

	// Rotate refreshA -> (accessB, refreshB).
	rotForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshA},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	rotReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(rotForm.Encode()))
	rotReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rotRec := httptest.NewRecorder()
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("refresh rotation failed: %d %s", rotRec.Code, rotRec.Body.String())
	}
	var pairB map[string]any
	if err := json.Unmarshal(rotRec.Body.Bytes(), &pairB); err != nil {
		t.Fatal(err)
	}
	refreshB := pairB["refresh_token"].(string)

	// Replay old refreshA -> must be rejected and revoke family (including refreshB).
	replayReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(rotForm.Encode()))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	replayRec := httptest.NewRecorder()
	srv.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on rotated refresh replay, got %d: %s", replayRec.Code, replayRec.Body.String())
	}

	// refreshB in the same family must now be revoked.
	useBForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshB},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	useBReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(useBForm.Encode()))
	useBReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	useBRec := httptest.NewRecorder()
	srv.ServeHTTP(useBRec, useBReq)
	if useBRec.Code != http.StatusBadRequest {
		t.Fatalf("expected family-revoked refreshB to fail with 400, got %d: %s", useBRec.Code, useBRec.Body.String())
	}

	// /token endpoint must enforce rate limiting.
	rateLimited := false
	for i := 0; i < 40; i++ {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token", strings.NewReader(useBForm.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code == http.StatusTooManyRequests {
			rateLimited = true
			break
		}
	}
	if !rateLimited {
		t.Fatal("expected /token endpoint to return 429 Too Many Requests under burst")
	}
}
