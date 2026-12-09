// Package oauth provides shared OAuth 2.1, PKCE, HTTP security, CORS,
// loopback validation, rate-limiting, and durable JSON storage primitives.
package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Problem represents an OAuth 2.1 JSON error response (RFC 6749 / RFC 6750).
type Problem struct {
	Status      int    `json:"-"`
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

func (p Problem) Error() string { return p.Code }

// BadRequest builds a 400 Bad Request OAuth Problem.
func BadRequest(code, description string) Problem {
	return Problem{Status: http.StatusBadRequest, Code: code, Description: description}
}

// Unauthorized builds a 401 Unauthorized OAuth Problem.
func Unauthorized(code, description string) Problem {
	return Problem{Status: http.StatusUnauthorized, Code: code, Description: description}
}

// Capacity builds a 503 Service Unavailable OAuth Problem.
func Capacity(detail string) Problem {
	return Problem{Status: http.StatusServiceUnavailable, Code: "temporarily_unavailable", Description: detail}
}

// WriteProblem writes an OAuth error response with Cache-Control: no-store.
func WriteProblem(w http.ResponseWriter, err error) {
	var problem Problem
	if !errors.As(err, &problem) {
		problem = Problem{Status: http.StatusInternalServerError, Code: "server_error", Description: "OAuth operation failed"}
	}
	NoStore(w)
	if problem.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="gemini-harness"`)
	}
	WriteJSON(w, problem.Status, problem)
}

// NoStore sets Cache-Control and Pragma headers to prevent caching of sensitive responses.
func NoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

// WriteJSON marshals payload before setting status so marshal errors are never swallowed after WriteHeader.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "Response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// HasContentType reports whether the request carries exactly one Content-Type matching want (with empty or utf-8 charset).
func HasContentType(r *http.Request, want string) bool {
	values := r.Header.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	mediaType, params, err := mime.ParseMediaType(values[0])
	charset := strings.ToLower(params["charset"])
	return err == nil && mediaType == want && (charset == "" || charset == "utf-8")
}

// ReadBody reads up to limit bytes from r.Body, returning an HTTP status code on failure (or 0 on success).
func ReadBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, int) {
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

// UniqueParams parses URL-encoded parameters and rejects duplicate keys.
func UniqueParams(raw string) (url.Values, error) {
	params, err := url.ParseQuery(raw)
	if err != nil {
		return nil, BadRequest("invalid_request", "Invalid URL-encoded parameters")
	}
	for _, values := range params {
		if len(values) != 1 {
			return nil, BadRequest("invalid_request", "Repeated parameters are invalid")
		}
	}
	return params, nil
}

// ReadForm validates application/x-www-form-urlencoded, caps the body at limit, and parses unique form parameters.
func ReadForm(w http.ResponseWriter, r *http.Request, limit int64) (url.Values, error) {
	if !HasContentType(r, "application/x-www-form-urlencoded") {
		return nil, Problem{Status: http.StatusUnsupportedMediaType, Code: "invalid_request", Description: "Expected a URL-encoded form"}
	}
	body, status := ReadBody(w, r, limit)
	if status != 0 {
		return nil, Problem{Status: status, Code: "invalid_request", Description: "Could not read form body"}
	}
	return UniqueParams(string(body))
}

// ParseAuthority validates and parses a strict HTTP Host authority (host[:port], no userinfo/path/query).
func ParseAuthority(raw string) (*url.URL, bool) {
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

// ParseOrigin validates and normalizes an HTTP(S) origin (scheme + authority, no path/query/fragment/userinfo).
func ParseOrigin(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "" ||
		strings.ContainsAny(raw, "?#") {
		return nil, false
	}
	if _, ok := ParseAuthority(u.Host); !ok {
		return nil, false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u, true
}

// IsPrimaryLoopbackHost reports whether host is exactly localhost, 127.0.0.1, or ::1.
func IsPrimaryLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// IsLoopbackHost reports whether host is localhost or a loopback IP address.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// IsPublicHost reports whether host looks like a non-private, non-local public hostname or global unicast IP.
func IsPublicHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsGlobalUnicast() && !ip.IsPrivate()
	}
	return strings.Contains(host, ".") && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local")
}

// RequestPeer extracts the remote IP address from r.RemoteAddr.
func RequestPeer(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip, _ := netip.ParseAddr(host)
	return ip.Unmap().WithZone("")
}

var proxyHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP", "X-Forwarded-Host"}

// IsLoopbackRequest reports whether r arrived directly from a loopback peer with a loopback Host and no proxy headers.
func IsLoopbackRequest(r *http.Request) bool {
	u, ok := ParseAuthority(strings.ToLower(r.Host))
	if !ok || !RequestPeer(r).IsLoopback() {
		return false
	}
	host := u.Hostname()
	ip, _ := netip.ParseAddr(host)
	if host != "localhost" && !ip.IsLoopback() {
		return false
	}
	for _, header := range proxyHeaders {
		if len(r.Header.Values(header)) != 0 {
			return false
		}
	}
	return true
}

// ValidateLoopbackListen ensures addr is a valid host:port bound to a loopback address.
func ValidateLoopbackListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if !IsLoopbackHost(host) {
		return fmt.Errorf("listen address %q must be loopback", addr)
	}
	return nil
}

// MethodAllowed checks whether method is permitted by allowed (e.g. "POST" or "GET, POST").
func MethodAllowed(allowed, method string) bool {
	if method == "" {
		return false
	}
	for part := range strings.SplitSeq(allowed, ",") {
		if strings.TrimSpace(part) == method {
			return true
		}
	}
	return false
}

// ApplyCORS validates Origin headers and handles CORS response headers and OPTIONS preflights.
// Returns true if the response has already been written (preflight or 403).
func ApplyCORS(w http.ResponseWriter, r *http.Request, allowedMethods string, allowOrigin func(string) bool) bool {
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || (len(origins) == 1 && !allowOrigin(origins[0])) {
		http.Error(w, "Invalid Origin", http.StatusForbidden)
		return true
	}
	w.Header().Add("Vary", "Origin")
	if len(origins) == 1 {
		w.Header().Set("Access-Control-Allow-Origin", origins[0])
		w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate")
	}
	if r.Method == http.MethodOptions && len(origins) == 1 &&
		MethodAllowed(allowedMethods, r.Header.Get("Access-Control-Request-Method")) {
		w.Header().Set("Access-Control-Allow-Methods", allowedMethods)
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}
