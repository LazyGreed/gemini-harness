// Package gateway serves the Gemini OAuth and stateless MCP HTTP endpoints.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config binds the gateway to a workspace and an OAuth issuer origin.
// Hosts permits additional HTTP Host authorities, with optional :* ports.
// StaticRedirectURIs lists exact Google OAuth callbacks for the pre-registered client.
// Health can supply the application's /healthz payload. An error yields 503.
// TrustCloudflare uses the visitor IP for OAuth admission and consent limits.
// Enable it only for a private loopback listener reserved for a trusted Cloudflare tunnel.
type Config struct {
	Root               string
	PublicURL          string
	Hosts              []string
	Tools              []Tool
	Resources          []Resource
	Call               func(context.Context, string, map[string]any) (any, error)
	ReadResource       func(context.Context, string) (string, error)
	Health             func(context.Context) (any, error)
	StaticRedirectURIs []string
	TrustCloudflare    bool
	TrustedProxy       bool
}

// Server is an HTTP handler backed by workspace-local credentials and grants.
type Server struct {
	cfg        Config
	store      *store
	creds      credentials
	publicURL  string
	authority  string
	resource   string
	hosts      map[string]bool
	tools      map[string]Tool
	toolList   []toolInfo
	resources  map[string]Resource
	resList    []Resource
	bearerHash string

	inflightMu sync.Mutex
	inflight   map[string]map[*inflightRequest]struct{}
}

func New(cfg Config) (*Server, error) {
	origin, ok := parseOrigin(strings.TrimRight(cfg.PublicURL, "/"))
	if !ok || cfg.Root == "" || (origin.Scheme != "https" && !loopbackHost(origin.Hostname())) {
		return nil, errors.New("gateway requires a workspace root and an HTTPS origin or HTTP loopback origin")
	}
	if cfg.TrustCloudflare && (origin.Scheme != "https" || !publicHost(origin.Hostname())) {
		return nil, errors.New("TrustCloudflare requires a nonlocal HTTPS public origin")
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
		if _, ok := parseAuthority(strings.TrimSuffix(host, ":*")); !ok {
			return nil, fmt.Errorf("invalid gateway host %q", host)
		}
		if strings.HasSuffix(host, ":*") {
			authority, _ := parseAuthority(strings.TrimSuffix(host, ":*"))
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
		}
	}
	for _, uri := range s.cfg.StaticRedirectURIs {
		if _, ok := googleRedirect(uri); !ok {
			return nil, errors.New("invalid static Google callback URL")
		}
	}
	if err := s.configureCatalog(cfg.Tools, cfg.Resources); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.store, s.creds, err = openStore(ctx, cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("open gateway OAuth store: %w", err)
	}
	s.bearerHash = sha256Hex(s.creds.Bearer)
	return s, nil
}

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

// Principal returns the stable authenticated identity for a tool or resource call.
// An unauthenticated context returns the empty string.
func Principal(ctx context.Context) string {
	principal, _ := ctx.Value(principalKey{}).(string)
	return principal
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !s.cfg.TrustedProxy && !s.allowedHost(r.Host) {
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
		w.Header().Add("Vary", "Origin")
		if len(origins) == 1 {
			w.Header().Set("Access-Control-Allow-Origin", origins[0])
			w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate")
		}
		if r.Method == http.MethodOptions && len(origins) == 1 &&
			methodAllowed(methods, r.Header.Get("Access-Control-Request-Method")) {
			w.Header().Set("Access-Control-Allow-Methods", methods)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if r.URL.Path == "/mcp" {
		s.mcp(w, r)
		return
	}
	if !methodAllowed(methods, r.Method) {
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
		writeJSON(w, http.StatusOK, map[string]any{
			"resource": s.resource, "authorization_servers": []string{s.publicURL},
			"scopes_supported": []string{mcpScope}, "bearer_methods_supported": []string{"header"},
		})
	case "/.well-known/oauth-authorization-server":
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
	case "/mcp", "/register", "/token", "/revoke":
		return http.MethodPost
	case "/oauth/consent":
		return "GET, POST"
	case "/healthz", "/authorize", "/.well-known/google-connected-apps",
		"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server":
		return http.MethodGet
	default:
		return ""
	}
}

func methodAllowed(allowed, method string) bool {
	return method != "" && (allowed == method || (allowed == "GET, POST" && (method == "GET" || method == "POST")))
}

func parseAuthority(raw string) (*url.URL, bool) {
	u, err := url.Parse("http://" + raw)
	if err != nil || u.Host != raw || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(raw, "/?#@% \t\r\n") || strings.HasSuffix(raw, ":") {
		return nil, false
	}
	name := u.Hostname()
	if u.Port() != "" {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return nil, false
		}
	}
	if strings.ContainsAny(name, "[]:") || strings.HasPrefix(raw, "[") {
		ip, err := netip.ParseAddr(name)
		if err != nil || !ip.Is6() || !strings.HasPrefix(raw, "[") {
			return nil, false
		}
	} else {
		for _, r := range strings.ToLower(name) {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
				return nil, false
			}
		}
	}
	return u, true
}

func parseOrigin(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "" ||
		strings.ContainsAny(raw, "?#") {
		return nil, false
	}
	if _, ok := parseAuthority(u.Host); !ok {
		return nil, false
	}
	u.Host = strings.ToLower(u.Host)
	return u, true
}

func loopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (s *Server) allowedHost(raw string) bool {
	u, ok := parseAuthority(strings.ToLower(raw))
	if !ok {
		return false
	}
	return loopbackHost(u.Hostname()) || s.hosts[u.Host] ||
		s.hosts[strings.TrimSuffix(u.Host, ":"+u.Port())+":*"]
}

func (s *Server) allowedOrigin(raw, path string) bool {
	u, ok := parseOrigin(raw)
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
	case "https://gemini.google.com", "https://aistudio.google.com":
		return true
	}
	return u.Scheme == "http" && loopbackHost(u.Hostname())
}

func publicHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsGlobalUnicast() && !ip.IsPrivate()
	}
	return strings.Contains(host, ".") && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local")
}

func requestPeer(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip, _ := netip.ParseAddr(host)
	return ip.Unmap().WithZone("")
}

func loopbackRequest(r *http.Request) bool {
	u, ok := parseAuthority(strings.ToLower(r.Host))
	if !ok || !requestPeer(r).IsLoopback() {
		return false
	}
	host := u.Hostname()
	ip, _ := netip.ParseAddr(host)
	if host != "localhost" && !ip.IsLoopback() {
		return false
	}
	for _, header := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP", "X-Forwarded-Host"} {
		if len(r.Header.Values(header)) != 0 {
			return false
		}
	}
	return true
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "Response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func contentType(r *http.Request, want string) bool {
	values := r.Header.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	mediaType, params, err := mime.ParseMediaType(values[0])
	charset := strings.ToLower(params["charset"])
	return err == nil && mediaType == want && (charset == "" || charset == "utf-8")
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, int) {
	if r.ContentLength > limit {
		return nil, http.StatusRequestEntityTooLarge
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, http.StatusRequestEntityTooLarge
	}
	if err != nil || (r.ContentLength >= 0 && int64(len(body)) != r.ContentLength) {
		return nil, http.StatusBadRequest
	}
	return body, 0
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store.load(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]bool{"ok": false})
		return
	}
	if s.cfg.Health != nil {
		result, err := s.cfg.Health(r.Context())
		if err != nil {
			if result == nil {
				result = map[string]bool{"ok": false}
			}
			writeJSON(w, http.StatusServiceUnavailable, result)
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "ok"})
}
