package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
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

// ReloadConfig atomically reloads allow_users, tokens, and timeouts from disk,
// reloads OAuth state, and purges in-memory OAuth tokens/codes for revoked users.
func (s *Server) ReloadConfig(path string) error {
	next, err := LoadConfig(path)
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
	s.mu.Lock()
	s.cfg.AllowUsers = next.AllowUsers
	s.cfg.Tokens = next.Tokens
	s.cfg.IdleTimeoutMin = next.IdleTimeoutMin
	s.cfg.WakeTimeoutSec = next.WakeTimeoutSec
	s.allowed = allowed
	s.tokens = bindings
	for u := range s.proxies {
		if !allowed[u] {
			delete(s.proxies, u)
		}
	}
	s.mu.Unlock()

	s.loadOAuthState()
	s.purgeDisallowedOAuthState(allowed)
	return nil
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
	cutoff := time.Now().Add(-time.Duration(idleMin) * time.Minute)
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
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return ManageUserResult{}, err
	}
	if cfg.Tokens == nil {
		cfg.Tokens = map[string]string{}
	}

	res := ManageUserResult{Action: action, Username: username, ConfigPath: configPath}
	switch action {
	case "add-user", "rotate-token":
		for tok, u := range cfg.Tokens {
			if u == username {
				delete(cfg.Tokens, tok)
			}
		}
		newTok := "ghs_" + randomSecret(32)
		cfg.Tokens[newTok] = username
		if !slices.Contains(cfg.AllowUsers, username) {
			cfg.AllowUsers = append(cfg.AllowUsers, username)
			slices.Sort(cfg.AllowUsers)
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
		// Also purge OAuth grants for this user if state file exists.
		if cfg.StatePath != "" {
			if raw, rErr := os.ReadFile(cfg.StatePath); rErr == nil {
				var st oauthState
				if json.Unmarshal(raw, &st) == nil && st.Tokens != nil {
					for k, rec := range st.Tokens {
						if rec.Username == username {
							delete(st.Tokens, k)
						}
					}
					if out, mErr := json.MarshalIndent(st, "", "  "); mErr == nil {
						tmp := cfg.StatePath + ".tmp"
						if os.WriteFile(tmp, out, 0o600) == nil {
							_ = os.Rename(tmp, cfg.StatePath)
						}
					}
				}
			}
		}
	default:
		return ManageUserResult{}, fmt.Errorf("hub: unknown user action %q", action)
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return ManageUserResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return ManageUserResult{}, err
	}
	tmp := configPath + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return ManageUserResult{}, err
	}
	if err := os.Rename(tmp, configPath); err != nil {
		_ = os.Remove(tmp)
		return ManageUserResult{}, err
	}
	return res, nil
}
