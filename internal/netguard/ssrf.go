package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	// ErrBlockedHost indicates a hostname is blocked by SSRF policy.
	ErrBlockedHost = errors.New("netguard: blocked host")
	// ErrBlockedAddress indicates an IP address is blocked by SSRF policy.
	ErrBlockedAddress = errors.New("netguard: blocked IP address")
	// ErrBlockedPort indicates a loopback port is blocked by SSRF policy.
	ErrBlockedPort = errors.New("netguard: blocked loopback port")
)

var (
	cgnatPrefix       = netip.MustParsePrefix("100.64.0.0/10")
	thisNetworkPrefix = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4Prefix  = netip.MustParsePrefix("240.0.0.0/4")
	awsIMDSv6         = netip.MustParseAddr("fd00:ec2::254")

	blockedLoopbackPortsMu sync.RWMutex
	blockedLoopbackPorts   = map[uint16]bool{}
)

// RegisterBlockedLoopbackPort registers a live harness loopback port (such as the
// MCP gateway, Control Center, or internal RPC listener) to be blocked by SSRF
// fetch policies. Passing 0 is a no-op.
func RegisterBlockedLoopbackPort(port uint16) {
	if port == 0 {
		return
	}
	blockedLoopbackPortsMu.Lock()
	blockedLoopbackPorts[port] = true
	blockedLoopbackPortsMu.Unlock()
}

// UnregisterBlockedLoopbackPort removes a dynamically registered loopback port.
func UnregisterBlockedLoopbackPort(port uint16) {
	if port == 0 {
		return
	}
	blockedLoopbackPortsMu.Lock()
	delete(blockedLoopbackPorts, port)
	blockedLoopbackPortsMu.Unlock()
}

func isRegisteredBlockedLoopbackPort(port uint16) bool {
	blockedLoopbackPortsMu.RLock()
	blocked := blockedLoopbackPorts[port]
	blockedLoopbackPortsMu.RUnlock()
	return blocked
}

// IsBlockedLoopbackPort reports whether port is blocked on loopback targets by
// DefaultFetchPolicy (statically or via RegisterBlockedLoopbackPort).
func IsBlockedLoopbackPort(port int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	return DefaultFetchPolicy.isBlockedLoopbackPort(uint16(port))
}

// Policy configures which network destinations are permitted by SSRF validation.
type Policy struct {
	AllowLoopback bool
	AllowPrivate  bool
	// BlockedLoopbackPorts blocks specific ports on loopback targets (e.g. harness
	// MCP gateway or Control Center) even when AllowLoopback is true.
	BlockedLoopbackPorts map[uint16]bool
	// AllowRegisteredLoopbackPorts, when true, skips dynamically registered
	// loopback ports while still honoring Policy.BlockedLoopbackPorts.
	AllowRegisteredLoopbackPorts bool
}

// DefaultFetchPolicy permits loopback and private addresses while blocking metadata,
// link-local, multicast, CGNAT, unspecified destinations, and default harness
// loopback ports (8765 MCP gateway, 8766 Control Center) plus any dynamically
// registered harness ports.
var DefaultFetchPolicy = Policy{
	AllowLoopback: true,
	AllowPrivate:  true,
	BlockedLoopbackPorts: map[uint16]bool{
		8765: true,
		8766: true,
	},
}

// StrictPublicPolicy permits only globally routable unicast addresses, blocking
// loopback, RFC1918/ULA private, link-local, multicast, CGNAT, and metadata targets.
var StrictPublicPolicy = Policy{
	AllowLoopback: false,
	AllowPrivate:  false,
}

func (p Policy) isBlockedLoopbackPort(port uint16) bool {
	if port == 0 {
		return false
	}
	if p.BlockedLoopbackPorts != nil && p.BlockedLoopbackPorts[port] {
		return true
	}
	if !p.AllowRegisteredLoopbackPorts && isRegisteredBlockedLoopbackPort(port) {
		return true
	}
	return false
}

// ValidateAddr checks whether addr is permitted under the policy.
func (p Policy) ValidateAddr(addr netip.Addr) error {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrBlockedAddress)
	}
	if addr.IsLoopback() {
		if !p.AllowLoopback {
			return fmt.Errorf("%w: loopback %q", ErrBlockedAddress, addr.String())
		}
		return nil
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return fmt.Errorf("%w: link-local/multicast/unspecified %q", ErrBlockedAddress, addr.String())
	}
	if addr.Is4() {
		if thisNetworkPrefix.Contains(addr) || reservedV4Prefix.Contains(addr) {
			return fmt.Errorf("%w: reserved/non-routable %q", ErrBlockedAddress, addr.String())
		}
		if cgnatPrefix.Contains(addr) {
			return fmt.Errorf("%w: CGNAT/metadata %q", ErrBlockedAddress, addr.String())
		}
	} else if addr == awsIMDSv6 {
		return fmt.Errorf("%w: cloud metadata %q", ErrBlockedAddress, addr.String())
	}
	if addr.IsPrivate() && !p.AllowPrivate {
		return fmt.Errorf("%w: private %q", ErrBlockedAddress, addr.String())
	}
	return nil
}

// ValidateAddrPort checks whether addr and port are permitted under the policy.
func (p Policy) ValidateAddrPort(addr netip.Addr, port uint16) error {
	if err := p.ValidateAddr(addr); err != nil {
		return err
	}
	unmapped := addr.Unmap()
	if unmapped.IsLoopback() && p.isBlockedLoopbackPort(port) {
		return fmt.Errorf("%w: loopback port %d on %q", ErrBlockedPort, port, unmapped.String())
	}
	return nil
}

// ValidateHost validates a hostname or IP literal against metadata blocklists and DNS resolution.
func (p Policy) ValidateHost(ctx context.Context, host string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return fmt.Errorf("%w: empty host", ErrBlockedHost)
	}
	if isBlockedMetadataHost(h) {
		return fmt.Errorf("%w: metadata host %q", ErrBlockedHost, host)
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return p.ValidateAddr(ip)
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		if !p.AllowLoopback {
			return fmt.Errorf("%w: loopback host %q", ErrBlockedHost, host)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", h)
	if err != nil {
		return nil // let the dialer surface DNS errors while DialControl still guards connect()
	}
	for _, addr := range ips {
		if err := p.ValidateAddr(addr); err != nil {
			return fmt.Errorf("netguard: host %q resolves to blocked address: %w", host, err)
		}
	}
	return nil
}

// ValidateURL validates an HTTP(S) URL against host, address, and blocked loopback port rules.
func (p Policy) ValidateURL(ctx context.Context, u *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: nil URL", ErrInvalidURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: disallowed scheme %q", ErrInvalidURL, u.Scheme)
	}
	host := u.Hostname()
	if err := p.ValidateHost(ctx, host); err != nil {
		return err
	}
	port, err := effectiveURLPort(u)
	if err != nil {
		return err
	}
	if !p.isBlockedLoopbackPort(port) {
		return nil
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return fmt.Errorf("%w: loopback port %d on %q", ErrBlockedPort, port, host)
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		if ip.Unmap().IsLoopback() {
			return fmt.Errorf("%w: loopback port %d on %q", ErrBlockedPort, port, host)
		}
		return nil
	}
	if ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", h); err == nil {
		for _, addr := range ips {
			if addr.Unmap().IsLoopback() {
				return fmt.Errorf("%w: loopback port %d on %q", ErrBlockedPort, port, host)
			}
		}
	}
	return nil
}

func effectiveURLPort(u *url.URL) (uint16, error) {
	if rawPort := u.Port(); rawPort != "" {
		parsed, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil || parsed == 0 {
			return 0, fmt.Errorf("%w: invalid port %q", ErrInvalidURL, rawPort)
		}
		return uint16(parsed), nil
	}
	if u.Scheme == "https" {
		return 443, nil
	}
	return 80, nil
}

// DialControl enforces addr and port policy right before connect() to prevent DNS-rebinding SSRF.
func (p Policy) DialControl(_ string, address string, _ syscall.RawConn) error {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid dialed IP %q", ErrBlockedAddress, host)
	}
	var port uint16
	if portStr != "" {
		parsed, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			return fmt.Errorf("%w: invalid dialed port %q", ErrInvalidURL, portStr)
		}
		port = uint16(parsed)
	}
	return p.ValidateAddrPort(addr, port)
}

// NewDialer returns a net.Dialer configured with DialControl under p.
func (p Policy) NewDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		Control: p.DialControl,
	}
}

// NewHTTPTransport returns a cloned http.Transport whose DialContext enforces p.
func (p Policy) NewHTTPTransport(dialTimeout time.Duration) *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DialContext = p.NewDialer(dialTimeout).DialContext
	return base
}

// NewHTTPClient returns an http.Client enforcing p on both connections and HTTP redirects.
func (p Policy) NewHTTPClient(timeout, dialTimeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: p.NewHTTPTransport(dialTimeout),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("netguard: stopped after 10 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w: disallowed redirect scheme %q", ErrInvalidURL, req.URL.Scheme)
			}
			return p.ValidateURL(req.Context(), req.URL)
		},
	}
}

func isBlockedMetadataHost(h string) bool {
	return h == "metadata" ||
		h == "metadata.goog" ||
		h == "metadata.google.internal" ||
		strings.HasSuffix(h, ".metadata.google.internal") ||
		h == "instance-data"
}

// ValidateFetchAddr validates addr against DefaultFetchPolicy.
func ValidateFetchAddr(addr netip.Addr) error {
	return DefaultFetchPolicy.ValidateAddr(addr)
}

// ValidateFetchHost validates host against DefaultFetchPolicy.
func ValidateFetchHost(ctx context.Context, host string) error {
	return DefaultFetchPolicy.ValidateHost(ctx, host)
}

// ValidateFetchURL validates u against DefaultFetchPolicy (host, IP, and blocked loopback ports).
func ValidateFetchURL(ctx context.Context, u *url.URL) error {
	return DefaultFetchPolicy.ValidateURL(ctx, u)
}

// SafeDialControl enforces DefaultFetchPolicy on net.Dialer.Control calls.
func SafeDialControl(network, address string, c syscall.RawConn) error {
	return DefaultFetchPolicy.DialControl(network, address, c)
}

// NewSafeDialer returns a net.Dialer guarded by DefaultFetchPolicy.
func NewSafeDialer(timeout time.Duration) *net.Dialer {
	return DefaultFetchPolicy.NewDialer(timeout)
}

// NewSafeHTTPTransport returns an http.Transport guarded by DefaultFetchPolicy.
func NewSafeHTTPTransport(dialTimeout time.Duration) *http.Transport {
	return DefaultFetchPolicy.NewHTTPTransport(dialTimeout)
}

// NewSafeHTTPClient returns an http.Client guarded by DefaultFetchPolicy.
func NewSafeHTTPClient(timeout, dialTimeout time.Duration) *http.Client {
	return DefaultFetchPolicy.NewHTTPClient(timeout, dialTimeout)
}
