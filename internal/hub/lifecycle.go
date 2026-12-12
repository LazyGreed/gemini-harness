package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func systemdStopUser(ctx context.Context, username string) error {
	unit := fmt.Sprintf("gemini-harness@%s.service", username)
	cmd := exec.CommandContext(ctx, "systemctl", "stop", unit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl stop %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func userTokenFingerprints(bindings []tokenBinding) map[string][]string {
	byUser := make(map[string][]string)
	for _, b := range bindings {
		byUser[b.user] = append(byUser[b.user], hex.EncodeToString(b.hash))
	}
	for u := range byUser {
		slices.Sort(byUser[u])
	}
	return byUser
}

// ReloadConfig atomically reloads allow_users, tokens, dashboard auth, proxy trust, and timeouts from disk,
// reloads OAuth state, and purges OAuth tokens/codes for revoked or token-rotated users.
func (s *Server) ReloadConfig(path string) error {
	next, err := LoadConfig(path)
	if err != nil {
		return err
	}
	clientIPFn, err := buildClientIPFunc(next.TrustedProxyCIDRs, next.TrustCloudflare)
	if err != nil {
		return err
	}
	allowed := make(map[string]bool, len(next.AllowUsers))
	for _, u := range next.AllowUsers {
		allowed[u] = true
	}
	bindings := make([]tokenBinding, 0, len(next.Tokens))
	for tok, u := range next.Tokens {
		sum := sha256.Sum256([]byte(tok))
		bindings = append(bindings, tokenBinding{hash: sum[:], user: u})
	}
	newFingerprints := userTokenFingerprints(bindings)

	s.mu.Lock()
	oldFingerprints := userTokenFingerprints(s.tokens)
	rotatedUsers := make(map[string]bool)
	for u, oldHashes := range oldFingerprints {
		if !slices.Equal(oldHashes, newFingerprints[u]) {
			rotatedUsers[u] = true
		}
	}
	s.cfg.AllowUsers = next.AllowUsers
	s.cfg.Tokens = next.Tokens
	s.cfg.DashboardToken = next.DashboardToken
	s.cfg.TrustedProxyCIDRs = next.TrustedProxyCIDRs
	s.cfg.TrustCloudflare = next.TrustCloudflare
	s.cfg.IdleTimeoutMin = next.IdleTimeoutMin
	s.cfg.WakeTimeoutSec = next.WakeTimeoutSec
	s.allowed = allowed
	s.tokens = bindings
	s.dashboardTokenHash = hashDashboardToken(next.DashboardToken)
	for u := range s.proxies {
		if !allowed[u] {
			delete(s.proxies, u)
		}
	}
	s.mu.Unlock()

	if s.limiter != nil {
		s.limiter.SetClientIP(clientIPFn)
	}

	if err := s.loadOAuthState(); err != nil {
		return err
	}
	return s.purgeRevokedOAuthState(allowed, rotatedUsers)
}

func (s *Server) workerIsIdle(ctx context.Context, sockPath string) bool {
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", sockPath)
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var payload struct {
		PTYActive int `json:"pty_active"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false
	}
	return payload.PTYActive == 0
}

// ReapIdle stops user workers idle past IdleTimeoutMin when no PTYs are active.
func (s *Server) ReapIdle(ctx context.Context) []string {
	s.mu.Lock()
	idleMin := s.cfg.IdleTimeoutMin
	if idleMin <= 0 {
		s.mu.Unlock()
		return nil
	}
	cutoff := s.now().Add(-time.Duration(idleMin) * time.Minute)
	candidates := make([]string, 0)
	for user, last := range s.lastActive {
		if last.Before(cutoff) {
			candidates = append(candidates, user)
		}
	}
	stopFn := s.stopUser
	s.mu.Unlock()

	if stopFn == nil {
		return nil
	}
	reaped := make([]string, 0)
	for _, u := range candidates {
		sock := s.SocketPath(u)
		if _, err := os.Stat(sock); err != nil {
			s.mu.Lock()
			delete(s.proxies, u)
			delete(s.lastActive, u)
			s.mu.Unlock()
			continue
		}
		if !s.workerIsIdle(ctx, sock) {
			continue
		}
		if err := stopFn(ctx, u); err == nil {
			s.mu.Lock()
			delete(s.proxies, u)
			delete(s.lastActive, u)
			s.mu.Unlock()
			reaped = append(reaped, u)
		} else {
			slog.Warn("hub: failed to stop idle worker", "user", u, "error", err)
		}
	}
	return reaped
}

// ManageUserResult summarizes an add-user, rotate-token, or revoke-user operation.
type ManageUserResult struct {
	Action     string `json:"action"`
	Username   string `json:"username"`
	Token      string `json:"token,omitempty"`
	ConfigPath string `json:"config_path"`
}

// ManageUser updates hub.toml atomically for add-user, rotate-token, or revoke-user.
func ManageUser(configPath, action, username string) (ManageUserResult, error) {
	username = strings.TrimSpace(username)
	if !validLinuxUsername(username) || username == "root" {
		return ManageUserResult{}, fmt.Errorf("hub: invalid username %q", username)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlockCfg, err := oauth.LockFile(ctx, configPath+".lock")
	if err != nil {
		return ManageUserResult{}, fmt.Errorf("hub: lock config %s: %w", configPath, err)
	}
	defer unlockCfg()

	cfg, err := LoadConfig(configPath)
	if err != nil {
		return ManageUserResult{}, err
	}
	if cfg.Tokens == nil {
		cfg.Tokens = map[string]string{}
	}

	res := ManageUserResult{Action: action, Username: username, ConfigPath: configPath}
	switch action {
	case "add-user":
		for tok, u := range cfg.Tokens {
			if u == username {
				delete(cfg.Tokens, tok)
			}
		}
		newTok := "ghs_" + oauth.RandomToken(32)
		cfg.Tokens[newTok] = username
		if !slices.Contains(cfg.AllowUsers, username) {
			cfg.AllowUsers = append(cfg.AllowUsers, username)
			slices.Sort(cfg.AllowUsers)
		}
		res.Token = newTok
	case "rotate-token":
		for tok, u := range cfg.Tokens {
			if u == username {
				delete(cfg.Tokens, tok)
			}
		}
		newTok := "ghs_" + oauth.RandomToken(32)
		cfg.Tokens[newTok] = username
		if !slices.Contains(cfg.AllowUsers, username) {
			cfg.AllowUsers = append(cfg.AllowUsers, username)
			slices.Sort(cfg.AllowUsers)
		}
		if err := purgeUserFromStateFile(ctx, cfg.StatePath, username); err != nil {
			return ManageUserResult{}, fmt.Errorf("hub: purge OAuth state for %s: %w", username, err)
		}
		res.Token = newTok
	case "revoke-user":
		for tok, u := range cfg.Tokens {
			if u == username {
				delete(cfg.Tokens, tok)
			}
		}
		filtered := make([]string, 0, len(cfg.AllowUsers))
		for _, u := range cfg.AllowUsers {
			if u != username {
				filtered = append(filtered, u)
			}
		}
		cfg.AllowUsers = filtered
		if err := purgeUserFromStateFile(ctx, cfg.StatePath, username); err != nil {
			return ManageUserResult{}, fmt.Errorf("hub: purge OAuth state for %s: %w", username, err)
		}
	default:
		return ManageUserResult{}, fmt.Errorf("hub: unknown user action %q", action)
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return ManageUserResult{}, err
	}
	if err := oauth.WriteBytesAtomic(configPath, buf.Bytes(), 0o755, 0o600, nil); err != nil {
		return ManageUserResult{}, err
	}
	return res, nil
}

func purgeUserFromStateFile(ctx context.Context, statePath, username string) error {
	if statePath == "" {
		return nil
	}
	if _, err := os.Lstat(statePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	unlock, err := oauth.LockFile(ctx, statePath+".lock")
	if err != nil {
		return err
	}
	defer unlock()

	var st oauthState
	if err := oauth.ReadJSONFile(statePath, &st, true, maxOAuthStateSize); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.Tokens == nil {
		return nil
	}
	changed := false
	for k, rec := range st.Tokens {
		if rec.Username == username {
			delete(st.Tokens, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return oauth.WriteJSONAtomic(statePath, st, maxOAuthStateSize, nil)
}
