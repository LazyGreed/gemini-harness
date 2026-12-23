package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

var (
	// ErrInvalidURL indicates a malformed URL or disallowed scheme.
	ErrInvalidURL = errors.New("netguard: invalid URL")
	// ErrNonLoopback indicates a host, address, or request is not loopback.
	ErrNonLoopback = errors.New("netguard: non-loopback target")
)

var proxyHeaders = []string{
	"Forwarded",
	"X-Forwarded-For",
	"X-Real-IP",
	"CF-Connecting-IP",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Forwarded-Port",
	"X-Forwarded-Server",
	"Via",
}

// ParseAuthority validates raw as a host or host:port authority without userinfo or paths.
func ParseAuthority(raw string) (*url.URL, bool) {
	if raw == "" {
		return nil, false
	}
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

// ParseOrigin validates raw as an http(s) origin without userinfo, path, query, or fragment.
func ParseOrigin(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "" ||
		strings.ContainsAny(raw, "?#") {
		return nil, false
	}
	if _, ok := ParseAuthority(u.Host); !ok {
		return nil, false
	}
	u.Host = strings.ToLower(u.Host)
	return u, true
}

// IsLoopbackIP reports whether addr (after unmapping IPv4-mapped IPv6) is a loopback address without a zone.
func IsLoopbackIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// IsLoopbackHost reports whether host (bare IP, host, or host:port) refers to localhost or a loopback IP.
func IsLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" || strings.ContainsAny(trimmed, "/?#@% \t\r\n") {
		return false
	}
	first := trimmed[0]
	if first == '[' {
		if trimmed[len(trimmed)-1] == ']' {
			ip, err := netip.ParseAddr(trimmed[1 : len(trimmed)-1])
			return err == nil && ip.Is6() && IsLoopbackIP(ip)
		}
		ap, err := netip.ParseAddrPort(trimmed)
		return err == nil && ap.Port() != 0 && IsLoopbackIP(ap.Addr())
	}
	if first == 'l' || first == 'L' {
		name := trimmed
		if colon := strings.IndexByte(trimmed, ':'); colon >= 0 {
			portStr := trimmed[colon+1:]
			if portStr == "" {
				return false
			}
			port, err := strconv.ParseUint(portStr, 10, 16)
			if err != nil || port == 0 {
				return false
			}
			name = trimmed[:colon]
		}
		if strings.HasSuffix(name, ".") {
			name = name[:len(name)-1]
		}
		return strings.EqualFold(name, "localhost")
	}
	if colon := strings.IndexByte(trimmed, ':'); colon >= 0 {
		if strings.IndexByte(trimmed[:colon], '.') >= 0 {
			ap, err := netip.ParseAddrPort(trimmed)
			return err == nil && ap.Port() != 0 && IsLoopbackIP(ap.Addr())
		}
		ip, err := netip.ParseAddr(trimmed)
		return err == nil && IsLoopbackIP(ip)
	}
	if first >= '0' && first <= '9' {
		ip, err := netip.ParseAddr(trimmed)
		return err == nil && IsLoopbackIP(ip)
	}
	return false
}

// IsLoopbackRemoteAddr reports whether an http.Request RemoteAddr (ip or ip:port) is loopback.
func IsLoopbackRemoteAddr(remoteAddr string) bool {
	trimmed := strings.TrimSpace(remoteAddr)
	if trimmed == "" {
		return false
	}
	host := trimmed
	if parsed, _, err := net.SplitHostPort(trimmed); err == nil {
		host = parsed
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return IsLoopbackIP(ip)
}

// IsLoopbackRequest verifies that r originates from a loopback RemoteAddr, targets a
// loopback Host header, and carries no reverse-proxy forwarding headers.
func IsLoopbackRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if !IsLoopbackRemoteAddr(r.RemoteAddr) || !IsLoopbackHost(r.Host) {
		return false
	}
	for _, header := range proxyHeaders {
		if len(r.Header.Values(header)) != 0 {
			return false
		}
	}
	return true
}

// ValidateLoopbackURL verifies that raw is a valid http(s) URL targeting a loopback host without userinfo.
func ValidateLoopbackURL(raw string) error {
	return validateLoopbackURL(raw, "http", "https")
}

// ValidateLoopbackWSURL verifies that raw is a valid ws(s) URL targeting a loopback host without userinfo.
func ValidateLoopbackWSURL(raw string) error {
	return validateLoopbackURL(raw, "ws", "wss")
}

func validateLoopbackURL(raw, schemeA, schemeB string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != schemeA && u.Scheme != schemeB) {
		return fmt.Errorf("%w: must be a valid %s/%s URL", ErrInvalidURL, schemeA, schemeB)
	}
	if u.User != nil {
		return fmt.Errorf("%w: userinfo is not allowed in loopback URL", ErrInvalidURL)
	}
	if u.Host == "" || !IsLoopbackHost(u.Host) {
		return fmt.Errorf("%w: host %q must be loopback", ErrNonLoopback, u.Hostname())
	}
	return nil
}

// ValidateLoopbackListen verifies that addr is a valid host:port listener address bound to loopback.
// Port 0 is permitted for ephemeral test listeners.
func ValidateLoopbackListen(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("%w: invalid listen address %q: %v", ErrInvalidURL, addr, err)
	}
	if _, err := strconv.ParseUint(portStr, 10, 16); err != nil {
		return fmt.Errorf("%w: invalid listen port %q", ErrInvalidURL, portStr)
	}
	if !IsLoopbackHost(host) {
		return fmt.Errorf("%w: listen host %q must be loopback", ErrNonLoopback, host)
	}
	return nil
}
