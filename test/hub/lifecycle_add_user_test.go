package hub_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/hub"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

type persistedOAuthClient struct {
	ID           string    `json:"client_id"`
	AuthMethod   string    `json:"token_endpoint_auth_method"`
	Name         string    `json:"client_name,omitempty"`
	RedirectURIs []string  `json:"redirect_uris"`
	CreatedAt    time.Time `json:"created_at,omitempty"`
	LastUsedAt   time.Time `json:"last_used_at,omitempty"`
}

type persistedOAuthToken struct {
	TokenHash string    `json:"token_hash"`
	Username  string    `json:"username"`
	ClientID  string    `json:"client_id"`
	Kind      string    `json:"kind"`
	ExpiresAt time.Time `json:"expires_at"`
}

type persistedOAuthState struct {
	Clients map[string]persistedOAuthClient `json:"clients"`
	Tokens  map[string]persistedOAuthToken  `json:"tokens"`
}

const testMaxOAuthStateSize = 32 << 20

func bearerAccepted(srv *hub.Server, token string) bool {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec.Code != http.StatusUnauthorized
}

func TestAddUserExistingPurgesPersistedOAuthState(t *testing.T) {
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

	res, err := hub.ManageUser(cfgPath, "add-user", "alice")
	if err != nil || res.Token == "" || res.Token == "ghs_alice_initial_secret" {
		t.Fatalf("add-user overwrite failed: %v %+v", err, res)
	}

	updatedCfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, oldExists := updatedCfg.Tokens["ghs_alice_initial_secret"]; oldExists {
		t.Fatal("old alice token still present in hub.toml after add-user overwrite")
	}
	if updatedCfg.Tokens[res.Token] != "alice" {
		t.Fatalf("new alice token missing or mapped to wrong user: %q", updatedCfg.Tokens[res.Token])
	}
	if updatedCfg.Tokens["ghs_bob_initial_secret"] != "bob" {
		t.Fatal("bob token unexpectedly modified by alice add-user overwrite")
	}

	var persisted persistedOAuthState
	if err := oauth.ReadJSONFile(statePath, &persisted, true, testMaxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted.Tokens[hub.HashToken(aliceAccess)]; exists {
		t.Fatal("alice access token still persisted after add-user overwrite")
	}
	if _, exists := persisted.Tokens[hub.HashToken(aliceRefresh)]; exists {
		t.Fatal("alice refresh token still persisted after add-user overwrite")
	}
	if _, exists := persisted.Tokens[hub.HashToken(bobAccess)]; !exists {
		t.Fatal("bob access token unexpectedly purged by alice add-user overwrite")
	}

	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if bearerAccepted(srv, aliceAccess) {
		t.Fatal("alice OAuth access token still resolved after ReloadConfig")
	}
	if !bearerAccepted(srv, bobAccess) {
		t.Fatal("bob OAuth access token stopped resolving after alice add-user overwrite")
	}
}

func TestAddUserNewUserCreation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	statePath := filepath.Join(dir, "hub-oauth.json")

	rawCfg := `listen = "127.0.0.1:8765"
public_url = "https://hub.example.ts.net"
socket_dir = "` + dir + `"
state_path = "` + statePath + `"
min_uid = 1000
allow_users = []
`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	aliceRes, err := hub.ManageUser(cfgPath, "add-user", "alice")
	if err != nil || aliceRes.Token == "" {
		t.Fatalf("add-user for new user alice failed: %v %+v", err, aliceRes)
	}

	aliceAccess := "ghub_alice_access_token_value"
	now := time.Now()
	st := persistedOAuthState{
		Tokens: map[string]persistedOAuthToken{
			hub.HashToken(aliceAccess): {
				TokenHash: hub.HashToken(aliceAccess),
				Username:  "alice",
				ClientID:  "client-1",
				Kind:      "access",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	if err := oauth.WriteJSONAtomic(statePath, st, testMaxOAuthStateSize, nil); err != nil {
		t.Fatal(err)
	}

	bobRes, err := hub.ManageUser(cfgPath, "add-user", "bob")
	if err != nil || bobRes.Token == "" {
		t.Fatalf("add-user for new user bob failed: %v %+v", err, bobRes)
	}

	updatedCfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updatedCfg.AllowUsers, []string{"alice", "bob"}) {
		t.Fatalf("unexpected allow_users: %v", updatedCfg.AllowUsers)
	}
	if updatedCfg.Tokens[aliceRes.Token] != "alice" || updatedCfg.Tokens[bobRes.Token] != "bob" {
		t.Fatalf("unexpected tokens map after adding alice and bob: %v", updatedCfg.Tokens)
	}

	var persisted persistedOAuthState
	if err := oauth.ReadJSONFile(statePath, &persisted, true, testMaxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted.Tokens[hub.HashToken(aliceAccess)]; !exists {
		t.Fatal("alice persisted OAuth token unexpectedly removed when adding new user bob")
	}
}
