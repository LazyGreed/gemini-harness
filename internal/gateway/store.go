package gateway

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	privatePath      = ".harness/private"
	storePath        = "go-oauth"
	credentialsFile  = storePath + "/credentials.json"
	stateFile        = storePath + "/grants.json"
	lockFile         = storePath + "/lock"
	maxStoreSize     = 32 << 20
	pbkdf2Iterations = 310_000
)

type passphraseHash struct {
	Algorithm  string `json:"algorithm"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt_hex"`
	Hash       string `json:"hash_hex"`
}

type credentials struct {
	Version    int            `json:"version"`
	Passphrase string         `json:"operator_passphrase"`
	Verifier   passphraseHash `json:"passphrase_pbkdf2"`
	Static     struct {
		ID       string `json:"client_id"`
		Secret   string `json:"client_secret"`
		IssuedAt int64  `json:"client_id_issued_at"`
	} `json:"static_client"`
	Bearer     string `json:"operator_bearer_token"`
	ConsentKey string `json:"consent_key"`
	CreatedAt  string `json:"created_at"`
}

func (c credentials) verifyPassphrase(input string) bool {
	if input == "" || len(input) > 1024 || c.Verifier.Algorithm != "pbkdf2_hmac_sha256" ||
		c.Verifier.Iterations < pbkdf2Iterations || c.Verifier.Iterations > 1_000_000 {
		return false
	}
	salt, err := hex.DecodeString(c.Verifier.Salt)
	if err != nil || len(salt) < 16 || len(salt) > 64 {
		return false
	}
	digest, err := pbkdf2.Key(sha256.New, input, salt, c.Verifier.Iterations, sha256.Size)
	return err == nil && oauth.SameSecret(hex.EncodeToString(digest), c.Verifier.Hash)
}

// ClientRecord stores a registered OAuth client in the gateway grant store.
type ClientRecord struct {
	Name          string   `json:"client_name"`
	Redirects     []string `json:"redirect_uris"`
	Grants        []string `json:"grant_types"`
	AuthMethod    string   `json:"token_endpoint_auth_method"`
	SecretHash    string   `json:"secret_sha256,omitempty"`
	InactiveAfter int64    `json:"inactive_after,omitempty"`
	Approved      bool     `json:"approved,omitempty"`
}

// RevocationRetry tracks short-lived credentials for idempotent revocation retries after client pruning.
type RevocationRetry struct {
	AuthMethod  string `json:"token_endpoint_auth_method"`
	SecretHash  string `json:"secret_sha256,omitempty"`
	TokenDigest string `json:"token_digest,omitempty"`
	Until       int64  `json:"until"`
}

// GrantRecord stores an issued access or refresh grant.
type GrantRecord struct {
	ClientID   string `json:"client_id"`
	Principal  string `json:"principal"`
	Scope      string `json:"scope"`
	Resource   string `json:"resource"`
	Redirect   string `json:"redirect_uri,omitempty"`
	Family     string `json:"refresh_family,omitempty"`
	Expires    int64  `json:"expires_at"`
	MaxExpires int64  `json:"max_expires_at,omitempty"`
}

// RotatedRefreshRecord tracks a consumed public refresh token for reuse detection.
type RotatedRefreshRecord struct {
	ClientID string `json:"client_id"`
	Family   string `json:"refresh_family"`
	Expires  int64  `json:"expires_at"`
}

// CodeGrantRecord stores a pending authorization code grant with its PKCE challenge.
type CodeGrantRecord struct {
	GrantRecord
	RedirectExplicit bool   `json:"redirect_uri_explicit"`
	Challenge        string `json:"code_challenge"`
}

// ConsentGrantRecord stores an awaiting-consent authorization request.
type ConsentGrantRecord struct {
	CodeGrantRecord
	State string `json:"state,omitempty"`
	Peer  string `json:"peer,omitempty"`
}

// AttemptWindow tracks a fixed-duration rate-limit counter.
type AttemptWindow = oauth.AttemptWindow

// OAuthState represents the persisted gateway OAuth grant store.
type OAuthState struct {
	Version           int                        `json:"version"`
	Clients           map[string]ClientRecord    `json:"clients"`
	Pending           map[string]ConsentGrantRecord `json:"pending_consent"`
	Codes             map[string]CodeGrantRecord `json:"authorization_codes"`
	Access            map[string]GrantRecord          `json:"access_tokens"`
	Refresh           map[string]GrantRecord          `json:"refresh_tokens"`
	RotatedRefresh    map[string]RotatedRefreshRecord `json:"rotated_refresh_tokens,omitempty"`
	Limits            map[string]AttemptWindow        `json:"consent_rate_limits"`
	DCR               AttemptWindow              `json:"registration_rate_limit"`
	DCRPeer           map[string]AttemptWindow   `json:"registration_peer_limits,omitempty"`
	RevocationRetries map[string]RevocationRetry `json:"revocation_retries,omitempty"`
}

func emptyState() OAuthState {
	return OAuthState{
		Version: 1,
		Clients: make(map[string]ClientRecord),
		Pending: make(map[string]ConsentGrantRecord),
		Codes:   make(map[string]CodeGrantRecord),
		Access:  make(map[string]GrantRecord),
		Refresh: make(map[string]GrantRecord),
		Limits:  make(map[string]AttemptWindow),
		DCRPeer: make(map[string]AttemptWindow),
	}
}

func (s OAuthState) clone() OAuthState {
	out := s
	if s.Clients != nil {
		out.Clients = make(map[string]ClientRecord, len(s.Clients))
		for k, v := range s.Clients {
			v.Redirects = slices.Clone(v.Redirects)
			v.Grants = slices.Clone(v.Grants)
			out.Clients[k] = v
		}
	}
	out.Pending = maps.Clone(s.Pending)
	out.Codes = maps.Clone(s.Codes)
	out.Access = maps.Clone(s.Access)
	out.Refresh = maps.Clone(s.Refresh)
	out.RotatedRefresh = maps.Clone(s.RotatedRefresh)
	out.Limits = maps.Clone(s.Limits)
	out.DCRPeer = maps.Clone(s.DCRPeer)
	out.RevocationRetries = maps.Clone(s.RevocationRetries)
	return out
}

func (s *OAuthState) prune(now int64) {
	for key, value := range s.Pending {
		if value.Expires <= now {
			delete(s.Pending, key)
		}
	}
	live := make(map[string]bool)
	for key, value := range s.Codes {
		if value.Expires <= now {
			delete(s.Codes, key)
		} else {
			live[value.ClientID] = true
		}
	}
	for _, tokens := range []map[string]GrantRecord{s.Access, s.Refresh} {
		for key, value := range tokens {
			if value.Expires <= now || (value.MaxExpires > 0 && value.MaxExpires <= now) {
				delete(tokens, key)
			} else {
				live[value.ClientID] = true
			}
		}
	}
	for key, rotated := range s.RotatedRefresh {
		if rotated.Expires <= now {
			delete(s.RotatedRefresh, key)
		}
	}
	for id, client := range s.Clients {
		// State created before admission limits did not have inactivity metadata.
		if client.InactiveAfter == 0 {
			client.InactiveAfter = now + registrationTTL
			if live[id] {
				client.Approved = true
				client.InactiveAfter = now + clientIdleTTL
			}
			s.Clients[id] = client
		}
		if !live[id] && client.InactiveAfter <= now {
			delete(s.Clients, id)
		}
	}
	for id, retry := range s.RevocationRetries {
		if retry.Until <= now {
			delete(s.RevocationRetries, id)
		}
	}
	for _, windows := range []map[string]AttemptWindow{s.Limits, s.DCRPeer} {
		for key, value := range windows {
			if value.Until <= now {
				delete(windows, key)
			}
		}
	}
}

var confirmState = errors.New("confirm current OAuth state durability")

type store struct {
	root          *os.Root
	syncDirectory func(*os.File) error

	cacheMu   sync.Mutex
	cached    OAuthState
	cacheInfo os.FileInfo
	hasCache  bool
	diskReads atomic.Int64
}

func openStore(ctx context.Context, root string, syncHook func(*os.File) error) (*store, credentials, error) {
	var creds credentials
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return nil, creds, err
	}
	defer workspace.Close()
	if err := workspace.Mkdir(".harness", 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, creds, err
	}
	harness, err := workspace.Lstat(".harness")
	if err != nil {
		return nil, creds, err
	}
	if !harness.IsDir() {
		return nil, creds, errors.New(".harness must be a directory")
	}
	if err := workspace.Mkdir(privatePath, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, creds, err
	}
	if err := requirePrivateDir(workspace, privatePath); err != nil {
		return nil, creds, err
	}
	private, err := workspace.OpenRoot(privatePath)
	if err != nil {
		return nil, creds, err
	}
	if syncHook == nil {
		syncHook = (*os.File).Sync
	}
	s := &store{root: private, syncDirectory: syncHook}
	err = s.initialize(ctx, &creds)
	if err != nil {
		private.Close()
		return nil, creds, err
	}
	return s, creds, nil
}

func requirePrivateDir(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must be an owner-only directory", name)
	}
	return nil
}

func (s *store) initialize(ctx context.Context, creds *credentials) error {
	if err := s.root.Mkdir(storePath, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := requirePrivateDir(s.root, storePath); err != nil {
		return err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	_, stateErr := s.load()
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return stateErr
	}
	err = oauth.ReadJSONRoot(s.root, credentialsFile, creds, true, 64<<10)
	if errors.Is(err, os.ErrNotExist) && errors.Is(stateErr, os.ErrNotExist) {
		if err := s.initCredentials(creds); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if creds.Version != 1 || !validCredentialParts(*creds) || !oauth.ValidRandomToken(creds.ConsentKey, 32) ||
		!validBearer(creds.Bearer) {
		return errors.New("invalid Go OAuth credentials")
	}
	if errors.Is(stateErr, os.ErrNotExist) {
		return s.writeJSON(stateFile, emptyState())
	}
	return nil
}

func (s *store) initCredentials(creds *credentials) error {
	err := oauth.ReadJSONRoot(s.root, "auth-credentials.json", creds, true, 64<<10)
	switch {
	case err == nil:
		if creds.Version != 1 || !validCredentialParts(*creds) {
			return errors.New("invalid legacy OAuth credentials")
		}
	case errors.Is(err, os.ErrNotExist):
		creds.Version = 1
		creds.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		creds.Passphrase = oauth.RandomToken(18)
		salt := make([]byte, 16)
		_, _ = rand.Read(salt)
		key, err := pbkdf2.Key(sha256.New, creds.Passphrase, salt, pbkdf2Iterations, sha256.Size)
		if err != nil {
			return err
		}
		creds.Verifier = passphraseHash{
			Algorithm: "pbkdf2_hmac_sha256", Iterations: pbkdf2Iterations,
			Salt: hex.EncodeToString(salt), Hash: hex.EncodeToString(key),
		}
		creds.Static.ID = "gemini-static-" + oauth.RandomToken(12)
		creds.Static.Secret = oauth.RandomToken(32)
		creds.Static.IssuedAt = time.Now().Unix()
	default:
		return err
	}
	// The legacy grant store may have revoked its default bearer.
	creds.Bearer = "gmcp_" + oauth.RandomToken(32)
	creds.ConsentKey = oauth.RandomToken(32)
	return s.writeJSON(credentialsFile, creds)
}

func validCredentialParts(creds credentials) bool {
	return creds.Static.ID != "" && len(creds.Static.ID) <= 256 &&
		oauth.ValidRandomToken(creds.Static.Secret, 32) && creds.verifyPassphrase(creds.Passphrase)
}

func validBearer(raw string) bool {
	return len(raw) > 5 && raw[:5] == "gmcp_" && oauth.ValidRandomToken(raw[5:], 32)
}

func (s *store) lock(ctx context.Context) (func(), error) {
	return oauth.LockRootFile(ctx, s.root, lockFile)
}

func (s *store) invalidateCache() {
	s.cacheMu.Lock()
	s.cached = OAuthState{}
	s.cacheInfo = nil
	s.hasCache = false
	s.cacheMu.Unlock()
}

func (s *store) loadFromDisk() (OAuthState, os.FileInfo, error) {
	var data OAuthState
	info, err := oauth.ReadJSONRootWithInfo(s.root, stateFile, &data, true, maxStoreSize)
	if err != nil {
		return data, nil, err
	}
	s.diskReads.Add(1)
	if data.Version != 1 || data.Clients == nil || data.Pending == nil || data.Codes == nil ||
		data.Access == nil || data.Refresh == nil || data.Limits == nil {
		return data, nil, errors.New("invalid Go OAuth grant store")
	}
	if data.DCRPeer == nil {
		data.DCRPeer = make(map[string]AttemptWindow)
	}
	return data, info, nil
}

func (s *store) loadWithInfo() (OAuthState, os.FileInfo, error) {
	info, err := s.root.Lstat(stateFile)
	if err != nil {
		s.invalidateCache()
		return OAuthState{}, nil, err
	}
	if info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 {
		s.cacheMu.Lock()
		if s.hasCache && os.SameFile(s.cacheInfo, info) &&
			s.cacheInfo.ModTime().Equal(info.ModTime()) &&
			s.cacheInfo.Size() == info.Size() &&
			s.cacheInfo.Mode() == info.Mode() {
			cached := s.cached.clone()
			cachedInfo := s.cacheInfo
			s.cacheMu.Unlock()
			return cached, cachedInfo, nil
		}
		s.cacheMu.Unlock()
	}
	data, fileInfo, err := s.loadFromDisk()
	if err != nil {
		s.invalidateCache()
		return OAuthState{}, nil, err
	}
	s.cacheMu.Lock()
	s.cached = data.clone()
	s.cacheInfo = fileInfo
	s.hasCache = true
	s.cacheMu.Unlock()
	return data, fileInfo, nil
}

func (s *store) load() (OAuthState, error) {
	data, _, err := s.loadWithInfo()
	return data, err
}

// A change error leaves the current generation untouched. confirmState asks
// for a sync of that generation, including on an idempotent revoke retry.
func (s *store) update(ctx context.Context, change func(*OAuthState) error) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	data, _, err := s.loadFromDisk()
	if err != nil {
		return err
	}
	data.prune(time.Now().Unix())
	changeErr := change(&data)
	if changeErr != nil && !errors.Is(changeErr, confirmState) {
		return changeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(changeErr, confirmState) {
		dir, err := s.root.Open(storePath)
		if err != nil {
			return err
		}
		defer dir.Close()
		return oauth.ConfirmDirectory(dir, s.syncDirectory)
	}
	err = s.writeJSON(stateFile, data)
	s.invalidateCache()
	return err
}

func (s *store) writeJSON(name string, data any) error {
	return oauth.WriteJSONRoot(s.root, storePath, name, data, maxStoreSize, s.syncDirectory)
}

// GrantsReadCount returns the number of times grants.json has been read from disk.
func (s *Server) GrantsReadCount() int64 {
	return s.store.diskReads.Load()
}

// LoadOAuthState returns the current OAuth grant store snapshot.
func (s *Server) LoadOAuthState() (OAuthState, error) {
	return s.store.load()
}

// UpdateOAuthState atomically reads, mutates, and persists the OAuth grant store.
func (s *Server) UpdateOAuthState(ctx context.Context, change func(*OAuthState) error) error {
	return s.store.update(ctx, change)
}
