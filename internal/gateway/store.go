package gateway

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"syscall"
	"time"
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
	return err == nil && sameSecret(hex.EncodeToString(digest), c.Verifier.Hash)
}

type client struct {
	Name          string   `json:"client_name"`
	Redirects     []string `json:"redirect_uris"`
	Grants        []string `json:"grant_types"`
	AuthMethod    string   `json:"token_endpoint_auth_method"`
	SecretHash    string   `json:"secret_sha256,omitempty"`
	InactiveAfter int64    `json:"inactive_after,omitempty"`
	Approved      bool     `json:"approved,omitempty"`
}

type revocationRetry struct {
	AuthMethod  string `json:"token_endpoint_auth_method"`
	SecretHash  string `json:"secret_sha256,omitempty"`
	TokenDigest string `json:"token_digest,omitempty"`
	Until       int64  `json:"until"`
}

type grant struct {
	ClientID  string `json:"client_id"`
	Principal string `json:"principal"`
	Scope     string `json:"scope"`
	Resource  string `json:"resource"`
	Redirect  string `json:"redirect_uri,omitempty"`
	Family    string `json:"refresh_family,omitempty"`
	Expires   int64  `json:"expires_at"`
}

type codeGrant struct {
	grant
	RedirectExplicit bool   `json:"redirect_uri_explicit"`
	Challenge        string `json:"code_challenge"`
}

type consentGrant struct {
	codeGrant
	State string `json:"state,omitempty"`
	Peer  string `json:"peer,omitempty"`
}

type attemptWindow struct {
	Count int   `json:"count"`
	Until int64 `json:"until"`
}

func (window attemptWindow) next(now, seconds int64) attemptWindow {
	if window.Until <= now {
		window = attemptWindow{Until: now + seconds}
	}
	window.Count++
	return window
}

type state struct {
	Version           int                        `json:"version"`
	Clients           map[string]client          `json:"clients"`
	Pending           map[string]consentGrant    `json:"pending_consent"`
	Codes             map[string]codeGrant       `json:"authorization_codes"`
	Access            map[string]grant           `json:"access_tokens"`
	Refresh           map[string]grant           `json:"refresh_tokens"`
	Limits            map[string]attemptWindow   `json:"consent_rate_limits"`
	DCR               attemptWindow              `json:"registration_rate_limit"`
	DCRPeer           map[string]attemptWindow   `json:"registration_peer_limits,omitempty"`
	RevocationRetries map[string]revocationRetry `json:"revocation_retries,omitempty"`
}

func emptyState() state {
	return state{
		Version: 1,
		Clients: make(map[string]client),
		Pending: make(map[string]consentGrant),
		Codes:   make(map[string]codeGrant),
		Access:  make(map[string]grant),
		Refresh: make(map[string]grant),
		Limits:  make(map[string]attemptWindow),
		DCRPeer: make(map[string]attemptWindow),
	}
}

func (s *state) prune(now int64) {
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
	for _, tokens := range []map[string]grant{s.Access, s.Refresh} {
		for key, value := range tokens {
			if value.Expires <= now {
				delete(tokens, key)
			} else {
				live[value.ClientID] = true
			}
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
	for _, windows := range []map[string]attemptWindow{s.Limits, s.DCRPeer} {
		for key, value := range windows {
			if value.Until <= now {
				delete(windows, key)
			}
		}
	}
}

var confirmState = errors.New("confirm current OAuth state durability")

type durabilityError struct{ err error }

func (e durabilityError) Error() string {
	return "OAuth directory durability unconfirmed: " + e.err.Error()
}
func (e durabilityError) Unwrap() error { return e.err }

func uncertainDurability(err error) bool {
	var target durabilityError
	return errors.As(err, &target)
}

type store struct {
	root          *os.Root
	syncDirectory func(*os.File) error
}

func openStore(ctx context.Context, root string) (*store, credentials, error) {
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
	s := &store{root: private, syncDirectory: (*os.File).Sync}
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
	err = s.readJSON(credentialsFile, creds, true, 64<<10)
	if errors.Is(err, os.ErrNotExist) && errors.Is(stateErr, os.ErrNotExist) {
		if err := s.initCredentials(creds); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if creds.Version != 1 || !validCredentialParts(*creds) || !validRandomToken(creds.ConsentKey, 32) ||
		!validBearer(creds.Bearer) {
		return errors.New("invalid Go OAuth credentials")
	}
	if errors.Is(stateErr, os.ErrNotExist) {
		return s.writeJSON(stateFile, emptyState())
	}
	return nil
}

func (s *store) initCredentials(creds *credentials) error {
	err := s.readJSON("auth-credentials.json", creds, true, 64<<10)
	switch {
	case err == nil:
		if creds.Version != 1 || !validCredentialParts(*creds) {
			return errors.New("invalid legacy OAuth credentials")
		}
	case errors.Is(err, os.ErrNotExist):
		creds.Version = 1
		creds.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		creds.Passphrase = randomToken(18)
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
		creds.Static.ID = "gemini-static-" + randomToken(12)
		creds.Static.Secret = randomToken(32)
		creds.Static.IssuedAt = time.Now().Unix()
	default:
		return err
	}
	// The legacy grant store may have revoked its default bearer.
	creds.Bearer = "gmcp_" + randomToken(32)
	creds.ConsentKey = randomToken(32)
	return s.writeJSON(credentialsFile, creds)
}

func validCredentialParts(creds credentials) bool {
	return creds.Static.ID != "" && len(creds.Static.ID) <= 256 &&
		validRandomToken(creds.Static.Secret, 32) && creds.verifyPassphrase(creds.Passphrase)
}

func validBearer(raw string) bool {
	return len(raw) > 5 && raw[:5] == "gmcp_" && validRandomToken(raw[5:], 32)
}

func validRandomToken(raw string, size int) bool {
	data, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	return err == nil && len(data) == size && len(raw) == base64.RawURLEncoding.EncodedLen(size)
}

func randomToken(size int) string {
	bytes := make([]byte, size)
	_, _ = rand.Read(bytes)
	return base64.RawURLEncoding.EncodeToString(bytes)
}

func sha256Hex(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

func sameSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *store) lock(ctx context.Context) (func(), error) {
	f, err := s.root.OpenFile(lockFile, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		// Separate opens serialize both goroutines and processes sharing this workspace.
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	}
	f.Close()
	return nil, err
}

func (s *store) load() (state, error) {
	var data state
	if err := s.readJSON(stateFile, &data, true, maxStoreSize); err != nil {
		return data, err
	}
	if data.Version != 1 || data.Clients == nil || data.Pending == nil || data.Codes == nil ||
		data.Access == nil || data.Refresh == nil || data.Limits == nil {
		return data, errors.New("invalid Go OAuth grant store")
	}
	if data.DCRPeer == nil {
		data.DCRPeer = make(map[string]attemptWindow)
	}
	return data, nil
}

// A change error leaves the current generation untouched. confirmState asks
// for a sync of that generation, including on an idempotent revoke retry.
func (s *store) update(ctx context.Context, change func(*state) error) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := s.load()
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
		return s.confirmDirectory(dir)
	}
	return s.writeJSON(stateFile, data)
}

func (s *store) readJSON(name string, dest any, secret bool, max int64) error {
	f, err := s.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || (secret && info.Mode().Perm()&0077 != 0) {
		return fmt.Errorf("invalid permissions or file type for %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > max || !json.Valid(data) {
		return fmt.Errorf("invalid or oversized JSON in %s", name)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return fmt.Errorf("invalid JSON structure in %s", name)
	}
	return nil
}

func (s *store) writeJSON(name string, data any) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(data); err != nil {
		return err
	}
	if encoded.Len() > maxStoreSize {
		return errors.New("Go OAuth grant store limit reached")
	}
	dir, err := s.root.Open(storePath)
	if err != nil {
		return err
	}
	defer dir.Close()
	tmp := storePath + "/.tmp-" + randomToken(12)
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer s.root.Remove(tmp)
	_, writeErr := f.Write(encoded.Bytes())
	syncErr := f.Sync()
	if err := errors.Join(writeErr, syncErr, f.Close()); err != nil {
		return err
	}
	if err := s.root.Rename(tmp, name); err != nil {
		return err
	}
	if err := s.confirmDirectory(dir); err != nil {
		slog.Warn("OAuth state published with unconfirmed directory durability", "file", name, "error", err)
		return err
	}
	return nil
}

func (s *store) confirmDirectory(dir *os.File) error {
	var err error
	for range 3 {
		if err = s.syncDirectory(dir); err == nil {
			return nil
		}
	}
	return durabilityError{err}
}
