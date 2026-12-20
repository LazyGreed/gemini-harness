package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	ScopeMCP      = "mcp"
	ScopeClaudeAI = "claudeai"
	GrantCode     = "authorization_code"
	GrantRefresh  = "refresh_token"
	GrantClient   = "client_credentials"
	AuthPost      = "client_secret_post"
	AuthBasic     = "client_secret_basic"
	AuthNone      = "none"

	MaxOAuthBody = 32 << 10
	MaxDCRBody   = 8 << 10
)

var (
	SupportedGrants  = []string{GrantCode, GrantRefresh, GrantClient}
	SupportedMethods = []string{AuthPost, AuthBasic, AuthNone}
)

// RandomToken returns a URL-safe base64 token encoding size cryptographically random bytes.
func RandomToken(size int) string {
	b := make([]byte, size)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ValidRandomToken reports whether raw is a strict unpadded base64url encoding of size bytes.
func ValidRandomToken(raw string, size int) bool {
	data, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	return err == nil && len(data) == size && len(raw) == base64.RawURLEncoding.EncodedLen(size)
}

// SHA256Hex returns the lowercase hex SHA-256 digest of raw.
func SHA256Hex(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

// SameSecret compares two strings in constant time.
func SameSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// VerifyPKCE verifies an RFC 7636 S256 code_verifier against a base64url code_challenge.
func VerifyPKCE(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, r := range verifier {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	digest := sha256.Sum256([]byte(verifier))
	return SameSecret(base64.RawURLEncoding.EncodeToString(digest[:]), challenge)
}

// IsGoogleRedirectHost reports whether host is one of the exact Google OAuth callback hosts.
func IsGoogleRedirectHost(host string) bool {
	switch strings.ToLower(host) {
	case "oauth-redirect.googleusercontent.com",
		"oauth-redirect-sandbox.googleusercontent.com",
		"oauth-redirect-test.googleusercontent.com":
		return true
	default:
		return false
	}
}

// GoogleRedirect validates an exact Google OAuth callback URL.
func GoogleRedirect(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "#\\ \t\r\n") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !IsGoogleRedirectHost(u.Host) {
		return nil, false
	}
	path := u.EscapedPath()
	if !(strings.HasPrefix(path, "/r/") || strings.HasPrefix(path, "/a/")) || len(path) <= 3 {
		return nil, false
	}
	for _, segment := range strings.Split(path[3:], "/") {
		part, err := url.PathUnescape(segment)
		if err != nil || part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\") {
			return nil, false
		}
	}
	_, err = url.ParseQuery(u.RawQuery)
	return u, err == nil
}

// IsChatGPTRedirectHost reports whether host is the exact ChatGPT OAuth callback host.
func IsChatGPTRedirectHost(host string) bool {
	return strings.EqualFold(host, "chatgpt.com")
}

// ChatGPTRedirect validates an exact ChatGPT connector OAuth callback URL:
//   - https://chatgpt.com/connector_platform_oauth_redirect
//   - https://chatgpt.com/connector/oauth/<callback_id>
func ChatGPTRedirect(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "#\\ \t\r\n") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !IsChatGPTRedirectHost(u.Host) {
		return nil, false
	}
	path := u.EscapedPath()
	switch {
	case path == "/connector_platform_oauth_redirect":
	case strings.HasPrefix(path, "/connector/oauth/") && len(path) > len("/connector/oauth/"):
		segment := path[len("/connector/oauth/"):]
		if strings.Contains(segment, "/") {
			return nil, false
		}
		part, err := url.PathUnescape(segment)
		if err != nil || part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\") {
			return nil, false
		}
	default:
		return nil, false
	}
	_, err = url.ParseQuery(u.RawQuery)
	return u, err == nil
}

// IsClaudeRedirectHost reports whether host is an exact Claude OAuth callback host.
func IsClaudeRedirectHost(host string) bool {
	switch strings.ToLower(host) {
	case "claude.ai", "claude.com":
		return true
	default:
		return false
	}
}

// ClaudeRedirect validates an exact Claude connector OAuth callback URL:
//   - https://claude.ai/api/mcp/auth_callback
//   - https://claude.com/api/mcp/auth_callback
func ClaudeRedirect(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "#\\ \t\r\n") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !IsClaudeRedirectHost(u.Host) {
		return nil, false
	}
	if u.EscapedPath() != "/api/mcp/auth_callback" {
		return nil, false
	}
	_, err = url.ParseQuery(u.RawQuery)
	return u, err == nil
}

// IsAntigravityRedirectHost reports whether host is an exact Antigravity OAuth callback host.
func IsAntigravityRedirectHost(host string) bool {
	switch strings.ToLower(host) {
	case "antigravity.google", "antigravity.google.com":
		return true
	default:
		return false
	}
}

// AntigravityRedirect validates an exact Antigravity OAuth callback URL:
//   - https://antigravity.google/oauth-callback (App, CLI, IDE)
//   - https://antigravity.google.com/oauth/callback (Remote Agents)
func AntigravityRedirect(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "#\\ \t\r\n") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return nil, false
	}
	host := strings.ToLower(u.Host)
	path := u.EscapedPath()
	switch host {
	case "antigravity.google":
		if path != "/oauth-callback" {
			return nil, false
		}
	case "antigravity.google.com":
		if path != "/oauth/callback" {
			return nil, false
		}
	default:
		return nil, false
	}
	_, err = url.ParseQuery(u.RawQuery)
	return u, err == nil
}

// TrustedRedirect validates an exact trusted OAuth callback URL
// (Google Connected Apps, ChatGPT connector, Claude connector, or Antigravity callbacks).
func TrustedRedirect(raw string) (*url.URL, bool) {
	if u, ok := GoogleRedirect(raw); ok {
		return u, true
	}
	if u, ok := ChatGPTRedirect(raw); ok {
		return u, true
	}
	if u, ok := ClaudeRedirect(raw); ok {
		return u, true
	}
	return AntigravityRedirect(raw)
}

// IsGoogleOrigin reports whether origin is an allowed Google web origin for OAuth/MCP CORS.
func IsGoogleOrigin(origin string) bool {
	u, ok := ParseOrigin(origin)
	if !ok || u.Scheme != "https" || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "gemini.google.com" || host == "aistudio.google.com" || IsGoogleRedirectHost(host)
}

// IsClaudeOrigin reports whether origin is an allowed Claude web origin for OAuth/MCP CORS.
func IsClaudeOrigin(origin string) bool {
	u, ok := ParseOrigin(origin)
	if !ok || u.Scheme != "https" || u.Port() != "" {
		return false
	}
	return IsClaudeRedirectHost(u.Hostname())
}

// IsAntigravityOrigin reports whether origin is an allowed Antigravity web origin for OAuth/MCP CORS.
func IsAntigravityOrigin(origin string) bool {
	u, ok := ParseOrigin(origin)
	if !ok || u.Scheme != "https" || u.Port() != "" {
		return false
	}
	return IsAntigravityRedirectHost(u.Hostname())
}

// IsTrustedOrigin reports whether origin is an allowed web client origin for OAuth/MCP CORS.
func IsTrustedOrigin(origin string) bool {
	if IsGoogleOrigin(origin) || IsClaudeOrigin(origin) || IsAntigravityOrigin(origin) {
		return true
	}
	u, ok := ParseOrigin(origin)
	if !ok || u.Scheme != "https" || u.Port() != "" {
		return false
	}
	return IsChatGPTRedirectHost(u.Hostname())
}

// IsTrustedRedirectURI validates redirect URIs for dynamic client registration.
// Trusted callbacks must satisfy TrustedRedirect; if allowGeminiHost is true, https://gemini.google.com/... is allowed;
// if allowLoopback is true, http/https loopback URLs (127.0.0.1 or localhost) are allowed.
func IsTrustedRedirectURI(rawURI string, allowLoopback, allowGeminiHost bool) bool {
	if rawURI == "" || len(rawURI) > 2048 || strings.ContainsAny(rawURI, "#\\ \t\r\n") {
		return false
	}
	if _, ok := TrustedRedirect(rawURI); ok {
		return true
	}
	u, err := url.Parse(rawURI)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if allowLoopback && IsPrimaryLoopbackHost(host) {
		if _, ok := ParseAuthority(strings.ToLower(u.Host)); !ok {
			return false
		}
		return scheme == "http" || scheme == "https"
	}
	if allowGeminiHost && scheme == "https" && host == "gemini.google.com" && u.Port() == "" {
		return true
	}
	return false
}

// RequestedScope reports whether raw is empty or specifies only supported MCP scopes
// ("mcp" and optional client compatibility scopes such as "claudeai").
func RequestedScope(raw string) bool {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return true
	}
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		switch field {
		case ScopeMCP, ScopeClaudeAI:
			if seen[field] {
				return false
			}
			seen[field] = true
		default:
			return false
		}
	}
	return true
}

// ExtractClientCredentials separates HTTP Basic Auth credentials from form parameters.
// Mixing Basic Auth with a form client_secret or a mismatched form client_id is rejected.
func ExtractClientCredentials(r *http.Request, params url.Values) (id, secret string, usedBasic bool, err error) {
	invalid := Unauthorized("invalid_client", "Client authentication failed")
	id, secret = params.Get("client_id"), params.Get("client_secret")
	headers := r.Header.Values("Authorization")
	if len(headers) == 0 {
		return id, secret, false, nil
	}
	user, pass, ok := r.BasicAuth()
	user, userErr := url.QueryUnescape(user)
	pass, passErr := url.QueryUnescape(pass)
	if len(headers) != 1 || !ok || userErr != nil || passErr != nil ||
		(params.Has("client_id") && user != id) || params.Has("client_secret") {
		return "", "", false, invalid
	}
	return user, pass, true, nil
}

// VerifyClientSecret enforces token_endpoint_auth_method and constant-time SHA-256 secret checks.
func VerifyClientSecret(authMethod, secretHash, secret string, usedBasic, hasFormSecret bool) error {
	invalid := Unauthorized("invalid_client", "Client authentication failed")
	if !slices.Contains(SupportedMethods, authMethod) {
		return invalid
	}
	if authMethod == AuthNone {
		if usedBasic || hasFormSecret {
			return invalid
		}
		return nil
	}
	if (authMethod == AuthBasic && !usedBasic) || secret == "" || secretHash == "" || !SameSecret(secretHash, SHA256Hex(secret)) {
		return invalid
	}
	return nil
}

// ProtectedResourceMetadata returns RFC 9728 metadata for the MCP protected resource.
func ProtectedResourceMetadata(publicURL string) map[string]any {
	pub := strings.TrimRight(publicURL, "/")
	return map[string]any{
		"resource":                 pub + "/mcp",
		"authorization_servers":    []string{pub},
		"scopes_supported":         []string{ScopeMCP},
		"bearer_methods_supported": []string{"header"},
	}
}

// AuthorizationServerMetadata returns RFC 8414 metadata for the OAuth 2.1 authorization server.
func AuthorizationServerMetadata(publicURL string, grantTypes []string) map[string]any {
	pub := strings.TrimRight(publicURL, "/")
	return map[string]any{
		"issuer":                                    pub,
		"authorization_endpoint":                    pub + "/authorize",
		"token_endpoint":                            pub + "/token",
		"registration_endpoint":                     pub + "/register",
		"revocation_endpoint":                       pub + "/revoke",
		"scopes_supported":                          []string{ScopeMCP},
		"response_types_supported":                  []string{"code"},
		"grant_types_supported":                     grantTypes,
		"code_challenge_methods_supported":          []string{"S256"},
		"token_endpoint_auth_methods_supported":     SupportedMethods,
		"revocation_endpoint_auth_methods_supported": SupportedMethods,
	}
}
