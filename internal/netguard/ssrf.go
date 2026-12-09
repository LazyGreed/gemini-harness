package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrBlockedHost indicates a hostname is blocked by SSRF policy.
	ErrBlockedHost = errors.New("netguard: blocked host")
	// ErrBlockedAddress indicates an IP address is blocked by SSRF policy.
	ErrBlockedAddress = errors.New("netguard: blocked IP address")
)

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	awsIMDSv6   = netip.MustParseAddr("fd00:ec2::254")
)

// Policy configures which network destinations are permitted by SSRF validation.
type Policy struct {
	AllowLoopback bool
	AllowPrivate  bool
}

// DefaultFetchPolicy permits loopback and private addresses while blocking metadata,
// link-local, multicast, CGNAT, and unspecified destinations.
var DefaultFetchPolicy = Policy{
	AllowLoopback: true,
	AllowPrivate:  true,
}

// StrictPublicPolicy permits only globally routable unicast addresses, blocking
// loopback, RFC1918/ULA private, link-local, multicast, CGNAT, and metadata targets.
var StrictPublicPolicy = Policy{
	AllowLoopback: false,
	AllowPrivate:  false,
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
	if cgnatPrefix.Contains(addr) {
		return fmt.Errorf("%w: CGNAT/metadata %q", ErrBlockedAddress, addr.String())
	}
	if addr == awsIMDSv6 {
		return fmt.Errorf("%w: cloud metadata %q", ErrBlockedAddress, addr.String())
	}
	if addr.IsPrivate() && !p.AllowPrivate {
		return fmt.Errorf("%w: private %q", ErrBlockedAddress, addr.String())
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

// DialControl enforces addr policy right before connect() to prevent DNS-rebinding SSRF.
func (p Policy) DialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid dialed IP %q", ErrBlockedAddress, host)
	}
	return p.ValidateAddr(addr)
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
			return p.ValidateHost(req.Context(), req.URL.Hostname())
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
