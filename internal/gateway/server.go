// Package gateway serves the Gemini OAuth and stateless MCP HTTP endpoints.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

// Config binds the gateway to a workspace and an OAuth issuer origin.
// Hosts permits additional HTTP Host authorities, with optional :* ports.
// StaticRedirectURIs lists exact trusted OAuth callbacks for the pre-registered client.
// Health can supply the application's /healthz payload. An error yields 503.
// TrustCloudflare uses the visitor IP for OAuth admission and consent limits.
// Enable it only for a private loopback listener reserved for a trusted Cloudflare tunnel.
// StoreSyncHook optionally overrides directory fsync in tests.
type Config struct {
	Root               string
	PublicURL          string
	Hosts              []string
	Tools              []Tool
	Resources          []Resource
	ResourceTemplates  []ResourceTemplate
	Call               func(context.Context, string, map[string]any) (any, error)
	Piggyback          func(context.Context, string) string
	ReadResource       func(context.Context, string) (string, error)
	ListPrompts        func(context.Context) ([]Prompt, error)
	GetPrompt          func(context.Context, string, map[string]string) (*PromptResult, error)
	Health             func(context.Context) (any, error)
	StaticRedirectURIs []string
	TrustCloudflare    bool
	TrustedProxy       bool
	UnixSocket         string
	TrustedProxyToken  string
	StoreSyncHook      func(*os.File) error
}

// Server is an HTTP handler backed by workspace-local credentials and grants.
type Server struct {
	cfg                   Config
	store                 *store
	creds                 credentials
	publicURL             string
	authority             string
	resource              string
	hosts                 map[string]bool
	tools                 map[string]Tool
	toolList              []toolInfo
	resources             map[string]Resource
	resList               []Resource
	resTemplates          []ResourceTemplate
	bearerHash            string
	trustedProxyTokenHash string

	inflightMu sync.Mutex
	inflight   map[string]map[*inflightRequest]struct{}

	notifyOnce sync.Once
	notify     *mcpNotifyState
}

func New(cfg Config) (*Server, error) {
	origin, ok := oauth.ParseOrigin(strings.TrimRight(cfg.PublicURL, "/"))
	if !ok || cfg.Root == "" || (origin.Scheme != "https" && !oauth.IsPrimaryLoopbackHost(origin.Hostname())) {
		return nil, errors.New("gateway requires a workspace root and an HTTPS origin or HTTP loopback origin")
	}
	if cfg.TrustCloudflare && (origin.Scheme != "https" || !oauth.IsPublicHost(origin.Hostname())) {
		return nil, errors.New("TrustCloudflare requires a nonlocal HTTPS public origin")
	}
	trimmedProxyToken := strings.TrimSpace(cfg.TrustedProxyToken)
	if cfg.TrustedProxyToken != "" && trimmedProxyToken == "" {
		return nil, errors.New("TrustedProxyToken must not be whitespace-only")
	}
	if cfg.TrustedProxy && strings.TrimSpace(cfg.UnixSocket) == "" && trimmedProxyToken == "" {
		return nil, errors.New("TrustedProxy requires UnixSocket binding or TrustedProxyToken")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve gateway workspace: %w", err)
	}
	cfg.Root = root
	s := &Server{
		cfg: cfg, publicURL: origin.String(), authority: origin.Host, resource: origin.String() + "/mcp",
		hosts: map[string]bool{origin.Host: true},
	}
	for _, host := range cfg.Hosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if _, ok := oauth.ParseAuthority(strings.TrimSuffix(host, ":*")); !ok {
			return nil, fmt.Errorf("invalid gateway host %q", host)
		}
		if strings.HasSuffix(host, ":*") {
			authority, _ := oauth.ParseAuthority(strings.TrimSuffix(host, ":*"))
			if authority.Port() != "" {
				return nil, fmt.Errorf("invalid gateway host wildcard %q", host)
			}
		}
		s.hosts[host] = true
	}
	s.cfg.StaticRedirectURIs = append([]string(nil), cfg.StaticRedirectURIs...)
	if cfg.StaticRedirectURIs == nil {
		s.cfg.StaticRedirectURIs = []string{
			"https://oauth-redirect.googleusercontent.com/r/gemini-harness",
			"https://oauth-redirect.googleusercontent.com/a/gemini-harness",
			"https://chatgpt.com/connector_platform_oauth_redirect",
			"https://claude.ai/api/mcp/auth_callback",
			"https://claude.com/api/mcp/auth_callback",
			"https://antigravity.google/oauth-callback",
			"https://antigravity.google.com/oauth/callback",
		}
	}
	for _, uri := range s.cfg.StaticRedirectURIs {
		if _, ok := oauth.TrustedRedirect(uri); !ok {
			return nil, errors.New("invalid static OAuth callback URL")
		}
	}
	if err := s.configureCatalog(cfg.Tools, cfg.Resources); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.store, s.creds, err = openStore(ctx, cfg.Root, cfg.StoreSyncHook)
	if err != nil {
		return nil, fmt.Errorf("open gateway OAuth store: %w", err)
	}
	s.bearerHash = oauth.SHA256Hex(s.creds.Bearer)
	if trimmedProxyToken != "" {
		s.trustedProxyTokenHash = oauth.SHA256Hex(trimmedProxyToken)
	}
	return s, nil
}

// Root returns the resolved workspace root path.
func (s *Server) Root() string { return s.cfg.Root }

// PublicURL returns the normalized OAuth issuer / public origin URL.
func (s *Server) PublicURL() string { return s.publicURL }

// Resource returns the MCP protected resource URL.
func (s *Server) Resource() string { return s.resource }

// Credentials returns private operator bootstrap details for local commands.
func (s *Server) Credentials() (map[string]string, error) {
	return map[string]string{
		"credentials_path":      filepath.Join(s.cfg.Root, privatePath, credentialsFile),
		"oauth_state_path":      filepath.Join(s.cfg.Root, privatePath, stateFile),
		"public_url":            s.publicURL,
		"mcp_url":               s.resource,
		"client_id":             s.creds.Static.ID,
		"client_secret":         s.creds.Static.Secret,
		"operator_passphrase":   s.creds.Passphrase,
		"operator_bearer_token": s.creds.Bearer,
		"created_at":            s.creds.CreatedAt,
	}, nil
}

func (s *Server) Close() error { return s.store.root.Close() }

type principalKey struct{}
type unixSocketConnKey struct{}

// ConnContext marks requests arriving over a Unix domain socket listener so
// TrustedProxy mode can verify per-request Unix-socket provenance.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if c == nil {
		return ctx
	}
	if _, ok := c.(*net.UnixConn); ok {
		return WithUnixSocketConn(ctx)
	}
	if addr := c.LocalAddr(); addr != nil && addr.Network() == "unix" {
		return WithUnixSocketConn(ctx)
	}
	return ctx
}

// WithUnixSocketConn tags ctx as originating from a verified Unix domain socket connection.
func WithUnixSocketConn(ctx context.Context) context.Context {
	return context.WithValue(ctx, unixSocketConnKey{}, true)
}

func isUnixSocketConn(ctx context.Context) bool {
	ok, _ := ctx.Value(unixSocketConnKey{}).(bool)
	return ok
}

// Principal returns the stable authenticated identity for a tool or resource call.
// An unauthenticated context returns the empty string.
func Principal(ctx context.Context) string {
	principal, _ := ctx.Value(principalKey{}).(string)
	return principal
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !(s.cfg.TrustedProxy && r.URL.Path == "/mcp") && !s.allowedHost(r.Host) {
		http.Error(w, "Invalid Host", http.StatusForbidden)
		return
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || (len(origins) == 1 && !s.allowedOrigin(origins[0], r.URL.Path)) {
		http.Error(w, "Invalid Origin", http.StatusForbidden)
		return
	}
	methods := routeMethods(r.URL.Path)
	if methods == "" {
		http.NotFound(w, r)
		return
	}
	if r.URL.Path != "/oauth/consent" {
		if oauth.ApplyCORS(w, r, methods, func(origin string) bool {
			return s.allowedOrigin(origin, r.URL.Path)
		}) {
			return
		}
	}
	if r.URL.Path == "/mcp" {
		s.mcp(w, r)
		return
	}
	if !oauth.MethodAllowed(methods, r.Method) {
		w.Header().Set("Allow", methods)
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/healthz":
		s.health(w, r)
	case "/.well-known/google-connected-apps":
		s.googleMetadata(w)
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		oauth.WriteJSON(w, http.StatusOK, oauth.ProtectedResourceMetadata(s.publicURL))
	case "/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp":
		s.authorityMetadata(w)
	case "/register":
		s.register(w, r)
	case "/authorize":
		s.authorize(w, r)
	case "/oauth/consent":
		s.consent(w, r)
	case "/token":
		s.token(w, r)
	case "/revoke":
		s.revoke(w, r)
	}
}

func routeMethods(path string) string {
	switch path {
	case "/mcp":
		return "GET, POST, DELETE"
	case "/register", "/token", "/revoke":
		return http.MethodPost
	case "/oauth/consent":
		return "GET, POST"
	case "/healthz", "/authorize", "/.well-known/google-connected-apps",
		"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp":
		return http.MethodGet
	default:
		return ""
	}
}

func (s *Server) allowedHost(raw string) bool {
	u, ok := oauth.ParseAuthority(strings.ToLower(raw))
	if !ok {
		return false
	}
	return oauth.IsPrimaryLoopbackHost(u.Hostname()) || s.hosts[u.Host] ||
		s.hosts[strings.TrimSuffix(u.Host, ":"+u.Port())+":*"]
}

func (s *Server) allowedOrigin(raw, path string) bool {
	u, ok := oauth.ParseOrigin(raw)
	if !ok {
		return false
	}
	if u.String() == s.publicURL {
		return true
	}
	if path == "/oauth/consent" {
		return false
	}
	switch u.String() {
	case "https://gemini.google.com", "https://aistudio.google.com", "https://chatgpt.com":
		return true
	}
	if oauth.IsClaudeOrigin(u.String()) || oauth.IsAntigravityOrigin(u.String()) {
		return true
	}
	return u.Scheme == "http" && oauth.IsPrimaryLoopbackHost(u.Hostname())
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store.load(); err != nil {
		oauth.WriteJSON(w, http.StatusServiceUnavailable, map[string]bool{"ok": false})
		return
	}
	if s.cfg.Health != nil {
		result, err := s.cfg.Health(r.Context())
		if err != nil {
			if result == nil {
				result = map[string]bool{"ok": false}
			}
			oauth.WriteJSON(w, http.StatusServiceUnavailable, result)
			return
		}
		oauth.WriteJSON(w, http.StatusOK, result)
		return
	}
	oauth.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "ok"})
}
