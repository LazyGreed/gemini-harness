// Package hub implements the single-port multi-user admin gateway for gemini-harness.
//
// Each authenticated bearer token maps strictly to one allowed Linux username
// (uid >= 1000). The hub never executes user code; it reverse-proxies HTTP/SSE
// traffic over per-user Unix sockets (/run/gemini-harness/<user>/mcp.sock) and
// optionally auto-wakes gemini-harness@<user>.service on demand.
package hub

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	defaultListen    = "127.0.0.1:8765"
	defaultSocketDir = "/run/gemini-harness"
	defaultMinUID    = 1000
	defaultWakeWait  = 5 * time.Second

	// SocketFilename is the per-user Unix domain socket filename inside SocketDir/<user>.
	SocketFilename = "mcp.sock"
	// PrincipalHeader carries the authenticated hub principal to worker processes.
	PrincipalHeader = "X-Harness-Principal"
	// ProxyTokenHeader carries the optional shared secret between the hub and worker processes.
	ProxyTokenHeader = "X-Harness-Proxy-Token"
)

// Config configures the single-port multi-user hub.
type Config struct {
	Listen            string            `toml:"listen"`
	DashboardListen   string            `toml:"dashboard_listen"`
	DashboardToken    string            `toml:"dashboard_token"`
	PublicURL         string            `toml:"public_url"`
	SocketDir         string            `toml:"socket_dir"`
	StatePath         string            `toml:"state_path"`
	AllowUsers        []string          `toml:"allow_users"`
	Tokens            map[string]string `toml:"tokens"` // bearer_token -> linux_username
	TrustedProxyCIDRs []string          `toml:"trusted_proxy_cidrs"`
	TrustedProxyToken string            `toml:"-"`
	TrustCloudflare   bool              `toml:"trust_cloudflare"`
	MinUID            int               `toml:"min_uid"`
	IdleTimeoutMin    int               `toml:"idle_timeout_min"`
	WakeTimeoutSec    int               `toml:"wake_timeout_sec"`

	// Optional dependency hooks and bounds for testing; ignored by TOML encoding/decoding.
	LookupUID            func(username string) (int, error)               `toml:"-"`
	WakeUser             func(ctx context.Context, username string) error `toml:"-"`
	StopUser             func(ctx context.Context, username string) error `toml:"-"`
	DisableWake          bool                                             `toml:"-"`
	Now                  func() time.Time                                 `toml:"-"`
	MaxOAuthCSRFTokens   int                                              `toml:"-"`
	MaxRegisteredClients int                                              `toml:"-"`
}

// DefaultConfig returns safe defaults for /etc/gemini-harness/hub.toml.
func DefaultConfig() Config {
	return Config{
		Listen:         defaultListen,
		PublicURL:      "https://mcp.example.com",
		SocketDir:      defaultSocketDir,
		StatePath:      "/var/lib/gemini-harness/hub-oauth.json",
		MinUID:         defaultMinUID,
		WakeTimeoutSec: 5,
	}
}

// LoadConfig reads and validates a hub TOML configuration file.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("hub: read config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return Config{}, fmt.Errorf("hub: unknown config key(s) in %s: %s", path, strings.Join(keys, ", "))
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks hub configuration invariants.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = defaultListen
	}
	if strings.TrimSpace(c.SocketDir) == "" {
		c.SocketDir = defaultSocketDir
	}
	if c.MinUID < defaultMinUID {
		c.MinUID = defaultMinUID
	}
	if c.WakeTimeoutSec <= 0 {
		c.WakeTimeoutSec = 5
	}
	if dash := strings.TrimSpace(c.DashboardListen); dash != "" {
		if err := oauth.ValidateLoopbackListen(dash); err != nil {
			return fmt.Errorf("hub: invalid dashboard_listen: %w", err)
		}
		if strings.TrimSpace(c.DashboardToken) == "" {
			return errors.New("hub: dashboard_token is required when dashboard_listen is set")
		}
	}
	if _, err := oauth.ParseTrustedProxyCIDRs(c.TrustedProxyCIDRs); err != nil {
		return fmt.Errorf("hub: %w", err)
	}
	for _, u := range c.AllowUsers {
		if !validLinuxUsername(u) {
			return fmt.Errorf("hub: invalid allow_users entry %q", u)
		}
		if u == "root" {
			return errors.New("hub: root is forbidden in allow_users")
		}
	}
	for tok, u := range c.Tokens {
		if strings.TrimSpace(tok) == "" {
			return errors.New("hub: empty token in config")
		}
		if !validLinuxUsername(u) || u == "root" {
			return fmt.Errorf("hub: invalid token target user %q", u)
		}
	}
	return nil
}

func validLinuxUsername(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
		if i == 0 && !(r >= 'a' && r <= 'z' || r == '_') {
			return false
		}
		if !ok {
			return false
		}
	}
	return true
}

type tokenBinding struct {
	hash []byte
	user string
}

// Server is the single-port reverse-proxy and auth router.
type Server struct {
	cfg                Config
	configPath         string
	allowed            map[string]bool
	tokens             []tokenBinding
	dashboardTokenHash []byte
	trustedProxyToken  string
	lookupUID          func(username string) (int, error)
	wakeUser           func(ctx context.Context, username string) error
	stopUser           func(ctx context.Context, username string) error
	now                func() time.Time
	mu                 sync.Mutex
	proxies            map[string]*httputil.ReverseProxy
	lastActive         map[string]time.Time
	oauthMu            sync.Mutex
	oauth              oauthState
	codes              map[string]authCodeRecord
	csrf               *oauth.CSRFStore
	dashCSRF           *oauth.CSRFStore
	limiter            *oauth.RateLimiter
	maxClients         int
}

func buildClientIPFunc(cidrs []string, trustCloudflare bool) (func(*http.Request) string, error) {
	prefixes, err := oauth.ParseTrustedProxyCIDRs(cidrs)
	if err != nil {
		return nil, err
	}
	if len(prefixes) == 0 && trustCloudflare {
		prefixes = []netip.Prefix{
			netip.MustParsePrefix("127.0.0.1/32"),
			netip.MustParsePrefix("::1/128"),
		}
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	return oauth.TrustedProxyClientIP(prefixes, trustCloudflare), nil
}

func hashDashboardToken(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(trimmed))
	return sum[:]
}

// New creates a validated hub Server.
func New(cfg Config) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.TrustedProxyToken != "" && strings.TrimSpace(cfg.TrustedProxyToken) == "" {
		return nil, errors.New("hub: trusted proxy token must not be whitespace-only")
	}
	trustedProxyToken := strings.TrimSpace(cfg.TrustedProxyToken)
	clientIPFn, err := buildClientIPFunc(cfg.TrustedProxyCIDRs, cfg.TrustCloudflare)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(cfg.AllowUsers))
	for _, u := range cfg.AllowUsers {
		allowed[u] = true
	}
	bindings := make([]tokenBinding, 0, len(cfg.Tokens))
	for tok, u := range cfg.Tokens {
		sum := sha256.Sum256([]byte(tok))
		bindings = append(bindings, tokenBinding{hash: sum[:], user: u})
	}
	lookupUID := cfg.LookupUID
	if lookupUID == nil {
		lookupUID = systemLookupUID
	}
	wakeUser := cfg.WakeUser
	if cfg.DisableWake {
		wakeUser = nil
	} else if wakeUser == nil {
		wakeUser = systemdWakeUser
	}
	stopUser := cfg.StopUser
	if stopUser == nil {
		stopUser = systemdStopUser
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxCSRF := cfg.MaxOAuthCSRFTokens
	if maxCSRF <= 0 {
		maxCSRF = maxOAuthCSRFTokens
	}
	maxClients := cfg.MaxRegisteredClients
	if maxClients <= 0 {
		maxClients = maxRegisteredClients
	}
	srv := &Server{
		cfg:                cfg,
		allowed:            allowed,
		tokens:             bindings,
		dashboardTokenHash: hashDashboardToken(cfg.DashboardToken),
		trustedProxyToken:  trustedProxyToken,
		lookupUID:          lookupUID,
		wakeUser:           wakeUser,
		stopUser:           stopUser,
		now:                nowFn,
		proxies:            make(map[string]*httputil.ReverseProxy),
		lastActive:         make(map[string]time.Time),
		csrf:               oauth.NewBoundedCSRFStore(csrfTokenTTL, maxCSRF),
		dashCSRF:           oauth.NewBoundedCSRFStore(csrfTokenTTL, maxDashboardCSRFTokens),
		limiter:            oauth.NewRateLimiterWithClientIP(rateLimitWindow, rateLimitMaxHits, clientIPFn),
		maxClients:         maxClients,
	}
	if err := srv.loadOAuthState(); err != nil {
		return nil, err
	}
	return srv, nil
}

// SetConfigPath records the hub.toml path for SIGHUP live reload.
func (s *Server) SetConfigPath(path string) {
	s.mu.Lock()
	s.configPath = path
	s.mu.Unlock()
}

func systemLookupUID(username string) (int, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return -1, err
	}
	return strconv.Atoi(u.Uid)
}

func systemdWakeUser(ctx context.Context, username string) error {
	unit := fmt.Sprintf("gemini-harness@%s.service", username)
	cmd := exec.CommandContext(ctx, "systemctl", "start", unit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl start %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SocketPath returns the confined per-user Unix socket path.
func (s *Server) SocketPath(username string) string {
	return filepath.Join(s.cfg.SocketDir, username, SocketFilename)
}

func (s *Server) resolveToken(raw string) (string, bool) {
	s.mu.Lock()
	tokens := s.tokens
	s.mu.Unlock()
	sum := sha256.Sum256([]byte(raw))
	matchedUser := ""
	matched := 0
	for _, b := range tokens {
		if subtle.ConstantTimeCompare(b.hash, sum[:]) == 1 {
			matchedUser = b.user
			matched++
		}
	}
	return matchedUser, matched == 1
}

// AuthorizeUser verifies that username is valid, listed in allow_users, and meets min_uid.
func (s *Server) AuthorizeUser(username string) error {
	if !validLinuxUsername(username) || username == "root" {
		return fmt.Errorf("user %q is not allowed", username)
	}
	s.mu.Lock()
	allowed := s.allowed
	minUID := s.cfg.MinUID
	s.mu.Unlock()
	if len(allowed) == 0 || !allowed[username] {
		return fmt.Errorf("user %q is not in allow_users", username)
	}
	uid, err := s.lookupUID(username)
	if err != nil {
		return fmt.Errorf("lookup user %q: %w", username, err)
	}
	if uid < minUID {
		return fmt.Errorf("user %q uid %d below min_uid %d", username, uid, minUID)
	}
	return nil
}

func (s *Server) ensureSocket(ctx context.Context, username string) (string, error) {
	sock := s.SocketPath(username)
	if _, err := os.Stat(sock); err == nil {
		return sock, nil
	}
	if s.wakeUser == nil {
		return "", fmt.Errorf("worker socket %s not found and auto-wake disabled", sock)
	}
	wakeTimeout := time.Duration(s.cfg.WakeTimeoutSec) * time.Second
	if wakeTimeout <= 0 {
		wakeTimeout = defaultWakeWait
	}
	wakeCtx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	if err := s.wakeUser(wakeCtx, username); err != nil {
		return "", err
	}
	deadline := time.Now().Add(wakeTimeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			return sock, nil
		}
		select {
		case <-wakeCtx.Done():
			return "", fmt.Errorf("worker socket %s did not appear: %w", sock, wakeCtx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("worker socket %s did not become ready within %s", sock, wakeTimeout)
}

func (s *Server) proxyFor(username, sockPath string) *httputil.ReverseProxy {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActive[username] = s.now()
	if p, ok := s.proxies[username]; ok {
		return p
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	target, _ := url.Parse("http://unix")
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	proxy.FlushInterval = -1 // stream SSE immediately
	origDirector := proxy.Director
	proxyToken := s.trustedProxyToken
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Header.Del(PrincipalHeader)
		req.Header.Set(PrincipalHeader, "hub:"+username)
		req.Header.Del(ProxyTokenHeader)
		if proxyToken != "" {
			req.Header.Set(ProxyTokenHeader, proxyToken)
		}
		req.Header.Del("Authorization")
		req.Host = "127.0.0.1"
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		wrapped := fmt.Errorf("worker proxy error for %s: %w", username, err)
		http.Error(w, wrapped.Error(), http.StatusBadGateway)
	}
	s.proxies[username] = proxy
	return proxy
}

// ServeHTTP handles /healthz, OAuth 2.1 + PKCE endpoints, and authenticated per-user reverse proxying.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !s.allowedHost(r.Host) {
		http.Error(w, "Invalid Host", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/healthz" {
		s.serveHealth(w)
		return
	}
	if s.handleOAuthRoute(w, r) {
		return
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	token, ok := strings.CutPrefix(authz, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="mcp"`, strings.TrimRight(s.cfg.PublicURL, "/")))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	rawTok := strings.TrimSpace(token)
	username, valid := s.resolveOAuthToken(rawTok)
	if !valid {
		username, valid = s.resolveToken(rawTok)
	}
	if !valid {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if err := s.AuthorizeUser(username); err != nil {
		http.Error(w, "Forbidden: "+err.Error(), http.StatusForbidden)
		return
	}
	sock, err := s.ensureSocket(r.Context(), username)
	if err != nil {
		http.Error(w, "Worker unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	s.proxyFor(username, sock).ServeHTTP(w, r)
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func (s *Server) allowedHost(raw string) bool {
	u, ok := oauth.ParseAuthority(strings.ToLower(strings.TrimSpace(raw)))
	if !ok {
		return false
	}
	if oauth.IsPrimaryLoopbackHost(u.Hostname()) {
		return true
	}
	s.mu.Lock()
	pubRaw := strings.TrimSpace(s.cfg.PublicURL)
	s.mu.Unlock()
	if pubRaw != "" {
		if pubU, err := url.Parse(pubRaw); err == nil && pubU.Host != "" {
			if !strings.EqualFold(u.Hostname(), pubU.Hostname()) {
				return false
			}
			defPort := defaultPortForScheme(pubU.Scheme)
			pubPort := pubU.Port()
			if pubPort == "" {
				pubPort = defPort
			}
			reqPort := u.Port()
			if reqPort == "" {
				reqPort = defPort
			}
			if reqPort == pubPort {
				return true
			}
		}
	}
	return false
}

func (s *Server) serveHealth(w http.ResponseWriter) {
	oauth.NoStore(w)
	oauth.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true,
	})
}

// HashToken returns the SHA-256 hex digest of a bearer token (for operator tooling).
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Serve runs the hub HTTP server, SIGHUP config reloader, and idle worker reaper until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("hub: listen %s: %w", s.cfg.Listen, err)
	}
	defer ln.Close()
	_, dashErrCh, dErr := s.startDashboard(ctx)
	if dErr != nil {
		return dErr
	}
	// ReadTimeout is intentionally omitted because this server reverse-proxies
	// long-lived SSE/streaming MCP connections (proxy.FlushInterval = -1).
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	sighup := make(chan os.Signal, 2)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighup:
				s.mu.Lock()
				path := s.configPath
				s.mu.Unlock()
				if path != "" {
					if err := s.ReloadConfig(path); err != nil {
						slog.Error("hub: SIGHUP config reload failed", "path", path, "error", err)
					}
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.ReapIdle(ctx)
			}
		}
	}()
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	case err := <-dashErrCh:
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return err
	}
}
