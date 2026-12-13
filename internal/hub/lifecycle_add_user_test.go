package hub

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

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

	// Overwrite alice's existing token via add-user.
	res, err := ManageUser(cfgPath, "add-user", "alice")
	if err != nil || res.Token == "" || res.Token == "ghs_alice_initial_secret" {
		t.Fatalf("add-user overwrite failed: %v %+v", err, res)
	}

	// Verify hub.toml replaced alice's token while preserving bob's.
	updatedCfg, err := LoadConfig(cfgPath)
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

	// Verify persisted OAuth state purged alice's tokens while preserving bob's.
	var persisted oauthState
	if err := oauth.ReadJSONFile(statePath, &persisted, true, maxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted.Tokens[HashToken(aliceAccess)]; exists {
		t.Fatal("alice access token still persisted after add-user overwrite")
	}
	if _, exists := persisted.Tokens[HashToken(aliceRefresh)]; exists {
		t.Fatal("alice refresh token still persisted after add-user overwrite")
	}
	if _, exists := persisted.Tokens[HashToken(bobAccess)]; !exists {
		t.Fatal("bob access token unexpectedly purged by alice add-user overwrite")
	}

	// ReloadConfig should also invalidate alice's in-memory OAuth token while keeping bob's.
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.resolveOAuthToken(aliceAccess); ok {
		t.Fatal("alice OAuth access token still resolved after ReloadConfig")
	}
	if _, ok := srv.resolveOAuthToken(bobAccess); !ok {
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

	// 1. New user creation succeeds when state_path does not yet exist.
	aliceRes, err := ManageUser(cfgPath, "add-user", "alice")
	if err != nil || aliceRes.Token == "" {
		t.Fatalf("add-user for new user alice failed: %v %+v", err, aliceRes)
	}

	// 2. Seed persisted OAuth state for alice, then add brand-new user bob.
	aliceAccess := "ghub_alice_access_token_value"
	now := time.Now()
	st := oauthState{
		Tokens: map[string]oauthTokenRecord{
			HashToken(aliceAccess): {
				TokenHash: HashToken(aliceAccess),
				Username:  "alice",
				ClientID:  "client-1",
				Kind:      "access",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	if err := oauth.WriteJSONAtomic(statePath, st, maxOAuthStateSize, nil); err != nil {
		t.Fatal(err)
	}

	bobRes, err := ManageUser(cfgPath, "add-user", "bob")
	if err != nil || bobRes.Token == "" {
		t.Fatalf("add-user for new user bob failed: %v %+v", err, bobRes)
	}

	updatedCfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updatedCfg.AllowUsers, []string{"alice", "bob"}) {
		t.Fatalf("unexpected allow_users: %v", updatedCfg.AllowUsers)
	}
	if updatedCfg.Tokens[aliceRes.Token] != "alice" || updatedCfg.Tokens[bobRes.Token] != "bob" {
		t.Fatalf("unexpected tokens map after adding alice and bob: %v", updatedCfg.Tokens)
	}

	// Alice's persisted OAuth token must remain intact.
	var persisted oauthState
	if err := oauth.ReadJSONFile(statePath, &persisted, true, maxOAuthStateSize); err != nil {
		t.Fatal(err)
	}
	if _, exists := persisted.Tokens[HashToken(aliceAccess)]; !exists {
		t.Fatal("alice persisted OAuth token unexpectedly removed when adding new user bob")
	}
}
