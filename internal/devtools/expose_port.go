package devtools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const (
	// DefaultExposeTTL is the default lifetime of an ephemeral exposed port route.
	DefaultExposeTTL = 10 * time.Minute
	// MaxExposeTTL is the maximum permitted lifetime of an ephemeral exposed port route.
	MaxExposeTTL = 1 * time.Hour
	// DefaultMaxExposedRoutes is the default cap on concurrent active routes.
	DefaultMaxExposedRoutes = 16
	// DefaultExposePathPrefix is the default HTTP path prefix served by PortExposer.
	DefaultExposePathPrefix = "/proxy/"

	harnessReservedPortMin = 8765
	harnessReservedPortMax = 8768
	exposeTokenBytes       = 24
)

var (
	// ErrExposeInvalidTarget indicates an invalid host, port, or TTL in an expose request.
	ErrExposeInvalidTarget = errors.New("devtools: invalid expose_port target")
	// ErrExposeForbiddenPort indicates a target port reserved for harness control-plane services.
	ErrExposeForbiddenPort = errors.New("devtools: forbidden harness loopback port")
	// ErrExposeRouteNotFound indicates the requested route token does not exist or has expired.
	ErrExposeRouteNotFound = errors.New("devtools: exposed route not found")
	// ErrExposeEmergencyStopped indicates PortExposer is halted by EmergencyStop.
	ErrExposeEmergencyStopped = errors.New("devtools: port exposer is halted by emergency stop")
	// ErrExposeLimitReached indicates the maximum number of active exposed routes is reached.
	ErrExposeLimitReached = errors.New("devtools: maximum active exposed routes reached")
)

// PortExposerOptions configures a PortExposer instance.
type PortExposerOptions struct {
	BaseURL       string
	PathPrefix    string
	DefaultTTL    time.Duration
	MaxTTL        time.Duration
	MaxRoutes     int
	ReservedPorts []int
	Now           func() time.Time
}

// ExposePortRequest requests an ephemeral token-scoped reverse-proxy route to a loopback port.
type ExposePortRequest struct {
	Host  string        `json:"host,omitempty"`
	Port  int           `json:"port"`
	TTL   time.Duration `json:"ttl,omitempty"`
	Label string        `json:"label,omitempty"`
}

// ExposedRoute describes an active ephemeral reverse-proxy route.
type ExposedRoute struct {
	Token     string    `json:"token"`
	Target    string    `json:"target"`
	Port      int       `json:"port"`
	Label     string    `json:"label,omitempty"`
	ProxyPath string    `json:"proxy_path"`
	ProxyURL  string    `json:"proxy_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type exposedRouteEntry struct {
	route     ExposedRoute
	proxy     *httputil.ReverseProxy
	transport *http.Transport
}

// PortExposer manages ephemeral token-scoped reverse-proxy routes to loopback services
// with TTL expiry, netguard loopback/port validation, and EmergencyStop teardown.
type PortExposer struct {
	baseURL       string
	pathPrefix    string
	defaultTTL    time.Duration
	maxTTL        time.Duration
	maxRoutes     int
	reservedPorts map[int]struct{}
	now           func() time.Time

	mu      sync.RWMutex
	stopped bool
	routes  map[string]*exposedRouteEntry
}

// NewPortExposer creates a PortExposer with safe defaults.
func NewPortExposer(opts PortExposerOptions) *PortExposer {
	prefix := strings.TrimSpace(opts.PathPrefix)
	if prefix == "" {
		prefix = DefaultExposePathPrefix
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	defaultTTL := opts.DefaultTTL
	if defaultTTL <= 0 {
		defaultTTL = DefaultExposeTTL
	}
	maxTTL := opts.MaxTTL
	if maxTTL <= 0 {
		maxTTL = MaxExposeTTL
	}
	if defaultTTL > maxTTL {
		defaultTTL = maxTTL
	}
	maxRoutes := opts.MaxRoutes
	if maxRoutes <= 0 {
		maxRoutes = DefaultMaxExposedRoutes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	reserved := make(map[int]struct{}, 4+len(opts.ReservedPorts))
	for p := harnessReservedPortMin; p <= harnessReservedPortMax; p++ {
		reserved[p] = struct{}{}
	}
	for _, p := range opts.ReservedPorts {
		if p > 0 {
			reserved[p] = struct{}{}
		}
	}
	return &PortExposer{
		baseURL:       strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"),
		pathPrefix:    prefix,
		defaultTTL:    defaultTTL,
		maxTTL:        maxTTL,
		maxRoutes:     maxRoutes,
		reservedPorts: reserved,
		now:           nowFn,
		routes:        make(map[string]*exposedRouteEntry),
	}
}

// Expose validates req and registers a new token-scoped reverse-proxy route.
func (e *PortExposer) Expose(req ExposePortRequest) (ExposedRoute, error) {
	if e == nil {
		return ExposedRoute{}, fmt.Errorf("%w: port exposer is nil", ErrExposeInvalidTarget)
	}
	targetURL, canonicalHost, err := e.validateTarget(req.Host, req.Port)
	if err != nil {
		return ExposedRoute{}, err
	}
	ttl := req.TTL
	if ttl < 0 {
		return ExposedRoute{}, fmt.Errorf("%w: ttl must be nonnegative", ErrExposeInvalidTarget)
	}
	if ttl == 0 {
		ttl = e.defaultTTL
	}
	if ttl > e.maxTTL {
		return ExposedRoute{}, fmt.Errorf("%w: ttl %s exceeds maximum %s", ErrExposeInvalidTarget, ttl, e.maxTTL)
	}

	token, err := generateExposeToken()
	if err != nil {
		return ExposedRoute{}, fmt.Errorf("devtools: generate expose token: %w", err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return ExposedRoute{}, ErrExposeEmergencyStopped
	}
	now := e.now().UTC()
	e.pruneExpiredLocked(now)
	if len(e.routes) >= e.maxRoutes {
		return ExposedRoute{}, fmt.Errorf("%w: limit %d", ErrExposeLimitReached, e.maxRoutes)
	}

	proxyPath := e.pathPrefix + token + "/"
	proxyURL := ""
	if e.baseURL != "" {
		proxyURL = e.baseURL + proxyPath
	}
	route := ExposedRoute{
		Token:     token,
		Target:    targetURL.String(),
		Port:      req.Port,
		Label:     strings.TrimSpace(req.Label),
		ProxyPath: proxyPath,
		ProxyURL:  proxyURL,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	transport := newLoopbackProxyTransport(canonicalHost, req.Port)
	prefixNoSlash := strings.TrimSuffix(proxyPath, "/")
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
			stripped := strings.TrimPrefix(pr.In.URL.Path, prefixNoSlash)
			if stripped == "" || !strings.HasPrefix(stripped, "/") {
				stripped = "/" + stripped
			}
			pr.Out.URL.Path = stripped
			pr.Out.URL.RawPath = ""
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream loopback service unavailable", http.StatusBadGateway)
		},
	}

	e.routes[token] = &exposedRouteEntry{
		route:     route,
		proxy:     proxy,
		transport: transport,
	}
	return route, nil
}

// Revoke removes an active route by token and closes its idle upstream connections.
func (e *PortExposer) Revoke(token string) error {
	if e == nil {
		return ErrExposeRouteNotFound
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return ErrExposeRouteNotFound
	}
	e.mu.Lock()
	now := e.now().UTC()
	e.pruneExpiredLocked(now)
	entry, ok := e.routes[tok]
	if ok {
		delete(e.routes, tok)
	}
	e.mu.Unlock()
	if !ok {
		return ErrExposeRouteNotFound
	}
	entry.transport.CloseIdleConnections()
	return nil
}

// Get returns the active non-expired route for token, if present.
func (e *PortExposer) Get(token string) (ExposedRoute, bool) {
	if e == nil {
		return ExposedRoute{}, false
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return ExposedRoute{}, false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.stopped {
		return ExposedRoute{}, false
	}
	entry, ok := e.routes[tok]
	if !ok || !e.now().UTC().Before(entry.route.ExpiresAt) {
		return ExposedRoute{}, false
	}
	return entry.route, true
}

// List returns all active non-expired routes sorted by creation time then token.
func (e *PortExposer) List() []ExposedRoute {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	e.pruneExpiredLocked(e.now().UTC())
	out := make([]ExposedRoute, 0, len(e.routes))
	for _, entry := range e.routes {
		out = append(out, entry.route)
	}
	e.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Token < out[j].Token
	})
	return out
}

// EmergencyStop halts new exposures and immediately revokes all active routes.
// Returns the number of routes torn down.
func (e *PortExposer) EmergencyStop() int {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	e.stopped = true
	tornDown := make([]*exposedRouteEntry, 0, len(e.routes))
	for tok, entry := range e.routes {
		tornDown = append(tornDown, entry)
		delete(e.routes, tok)
	}
	e.mu.Unlock()
	for _, entry := range tornDown {
		entry.transport.CloseIdleConnections()
	}
	return len(tornDown)
}

// ResetEmergencyStop clears the emergency stop latch for local operator recovery.
func (e *PortExposer) ResetEmergencyStop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = false
	e.mu.Unlock()
}

// IsStopped reports whether EmergencyStop is currently engaged.
func (e *PortExposer) IsStopped() bool {
	if e == nil {
		return true
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.stopped
}

// Close tears down all active routes and releases upstream idle connections.
func (e *PortExposer) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	entries := make([]*exposedRouteEntry, 0, len(e.routes))
	for tok, entry := range e.routes {
		entries = append(entries, entry)
		delete(e.routes, tok)
	}
	e.mu.Unlock()
	for _, entry := range entries {
		entry.transport.CloseIdleConnections()
	}
	return nil
}

// ServeHTTP handles incoming reverse-proxy requests at <PathPrefix><token>/...
func (e *PortExposer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e == nil {
		http.NotFound(w, r)
		return
	}
	e.mu.RLock()
	stopped := e.stopped
	e.mu.RUnlock()
	if stopped {
		http.Error(w, "port exposer halted by emergency stop", http.StatusServiceUnavailable)
		return
	}
	if !strings.HasPrefix(r.URL.Path, e.pathPrefix) {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, e.pathPrefix)
	token := rest
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		token = rest[:idx]
	}
	if token == "" {
		http.NotFound(w, r)
		return
	}

	now := e.now().UTC()
	e.mu.RLock()
	entry, ok := e.routes[token]
	expired := ok && !now.Before(entry.route.ExpiresAt)
	e.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if expired {
		_ = e.Revoke(token)
		http.NotFound(w, r)
		return
	}
	entry.proxy.ServeHTTP(w, r)
}

func (e *PortExposer) validateTarget(rawHost string, port int) (*url.URL, string, error) {
	if port < 1 || port > 65535 {
		return nil, "", fmt.Errorf("%w: port %d out of range [1, 65535]", ErrExposeInvalidTarget, port)
	}
	if _, forbidden := e.reservedPorts[port]; forbidden {
		return nil, "", fmt.Errorf("%w: port %d is reserved for harness services", ErrExposeForbiddenPort, port)
	}
	if netguard.IsBlockedLoopbackPort(port) {
		return nil, "", fmt.Errorf("%w: port %d is blocked by netguard loopback policy", ErrExposeForbiddenPort, port)
	}
	host := strings.TrimSpace(rawHost)
	if host == "" {
		host = "127.0.0.1"
	}
	// Reject host strings containing ports, paths, userinfo, or whitespace.
	if strings.ContainsAny(host, "/?#@% \t\r\n") {
		return nil, "", fmt.Errorf("%w: malformed host %q", ErrExposeInvalidTarget, host)
	}
	if !netguard.IsLoopbackHost(host) {
		return nil, "", fmt.Errorf("%w: host %q: %w", ErrExposeInvalidTarget, host, netguard.ErrNonLoopback)
	}
	canonicalHost := host
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		canonicalHost = "127.0.0.1"
	}
	rawURL := "http://" + net.JoinHostPort(canonicalHost, strconv.Itoa(port))
	if err := netguard.ValidateLoopbackURL(rawURL); err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrExposeInvalidTarget, err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrExposeInvalidTarget, err)
	}
	return parsed, canonicalHost, nil
}

func (e *PortExposer) pruneExpiredLocked(now time.Time) {
	for tok, entry := range e.routes {
		if !now.Before(entry.route.ExpiresAt) {
			delete(e.routes, tok)
			entry.transport.CloseIdleConnections()
		}
	}
}

func generateExposeToken() (string, error) {
	var raw [exposeTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func newLoopbackProxyTransport(expectedHost string, expectedPort int) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   netguard.SafeDialControl,
	}
	expectedPortStr := strconv.Itoa(expectedPort)
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid upstream address %q", ErrExposeInvalidTarget, addr)
			}
			if port != expectedPortStr {
				return nil, fmt.Errorf("%w: unexpected upstream port %q", ErrExposeForbiddenPort, port)
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				if !netguard.IsLoopbackIP(ip) {
					return nil, fmt.Errorf("%w: %w", ErrExposeInvalidTarget, netguard.ErrNonLoopback)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			}
			if !strings.EqualFold(host, expectedHost) || !netguard.IsLoopbackHost(host) {
				return nil, fmt.Errorf("%w: %w", ErrExposeInvalidTarget, netguard.ErrNonLoopback)
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("%w: resolve loopback host %q: %v", ErrExposeInvalidTarget, host, err)
			}
			for _, ip := range ips {
				if !netguard.IsLoopbackIP(ip) {
					return nil, fmt.Errorf("%w: %w", ErrExposeInvalidTarget, netguard.ErrNonLoopback)
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
		},
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
}
