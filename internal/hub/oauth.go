package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	oauthScope        = "mcp"
	authCodeTTL       = 5 * time.Minute
	accessTokenTTL    = 24 * time.Hour
	refreshTokenTTL   = 30 * 24 * time.Hour
	csrfTokenTTL      = 15 * time.Minute
	rateLimitWindow   = 5 * time.Minute
	rateLimitMaxHits  = 25
	csrfCookieName          = "ghub_csrf"
	dashboardCSRFCookieName = "ghub_dash_csrf"
)

func (s *Server) checkRateLimit(r *http.Request, bucket string) bool {
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	key := bucket + ":" + ip
	now := time.Now()
	cutoff := now.Add(-rateLimitWindow)

	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	if s.rateHits == nil {
		s.rateHits = make(map[string][]time.Time)
	}
	kept := s.rateHits[key][:0]
	for _, ts := range s.rateHits[key] {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= rateLimitMaxHits {
		s.rateHits[key] = kept
		return false
	}
	s.rateHits[key] = append(kept, now)
	return true
}

func (s *Server) issueCSRFToken(w http.ResponseWriter) string {
	tok := randomSecret(24)
	s.oauthMu.Lock()
	if s.csrfTokens == nil {
		s.csrfTokens = make(map[string]time.Time)
	}
	now := time.Now()
	for k, exp := range s.csrfTokens {
		if now.After(exp) {
			delete(s.csrfTokens, k)
		}
	}
	s.csrfTokens[tok] = now.Add(csrfTokenTTL)
	s.oauthMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    tok,
		Path:     "/oauth/consent",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(csrfTokenTTL.Seconds()),
	})
	return tok
}

func (s *Server) verifyCSRFToken(r *http.Request, formTok string) bool {
	formTok = strings.TrimSpace(formTok)
	if formTok == "" {
		return false
	}
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(formTok)) != 1 {
		return false
	}
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	exp, ok := s.csrfTokens[formTok]
	if ok {
		delete(s.csrfTokens, formTok)
	}
	return ok && time.Now().Before(exp)
}

func (s *Server) issueDashboardCSRFToken(w http.ResponseWriter) string {
	tok := randomSecret(24)
	key := "dash:" + tok
	s.oauthMu.Lock()
	if s.csrfTokens == nil {
		s.csrfTokens = make(map[string]time.Time)
	}
	now := time.Now()
	for k, exp := range s.csrfTokens {
		if now.After(exp) {
			delete(s.csrfTokens, k)
		}
	}
	s.csrfTokens[key] = now.Add(csrfTokenTTL)
	s.oauthMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardCSRFCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(csrfTokenTTL.Seconds()),
	})
	return tok
}

func (s *Server) verifyDashboardCSRFToken(r *http.Request, formTok string) bool {
	formTok = strings.TrimSpace(formTok)
	if formTok == "" {
		return false
	}
	cookie, err := r.Cookie(dashboardCSRFCookieName)
	if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(formTok)) != 1 {
		return false
	}
	key := "dash:" + formTok
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	exp, ok := s.csrfTokens[key]
	if ok {
		delete(s.csrfTokens, key)
	}
	return ok && time.Now().Before(exp)
}

type oauthClient struct {
	ID           string   `json:"client_id"`
	Secret       string   `json:"client_secret,omitempty"`
	Name         string   `json:"client_name,omitempty"`
	RedirectURIs []string `json:"redirect_uris"`
}

type authCodeRecord struct {
	Code          string    `json:"code"`
	ClientID      string    `json:"client_id"`
	RedirectURI   string    `json:"redirect_uri"`
	CodeChallenge string    `json:"code_challenge"`
	Username      string    `json:"username"`
	ExpiresAt     time.Time `json:"expires_at"`
}

type oauthTokenRecord struct {
	TokenHash string    `json:"token_hash"`
	Username  string    `json:"username"`
	ClientID  string    `json:"client_id"`
	Kind      string    `json:"kind"` // "access" or "refresh"
	ExpiresAt time.Time `json:"expires_at"`
}

type oauthState struct {
	Clients map[string]oauthClient      `json:"clients"`
	Tokens  map[string]oauthTokenRecord `json:"tokens"` // keyed by token_hash
}

func randomSecret(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Server) loadOAuthState() {
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	if s.oauth.Clients == nil {
		s.oauth.Clients = make(map[string]oauthClient)
	}
	if s.oauth.Tokens == nil {
		s.oauth.Tokens = make(map[string]oauthTokenRecord)
	}
	if s.codes == nil {
		s.codes = make(map[string]authCodeRecord)
	}
	if s.cfg.StatePath == "" {
		return
	}
	raw, err := os.ReadFile(s.cfg.StatePath)
	if err != nil {
		return
	}
	var loaded oauthState
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return
	}
	if loaded.Clients != nil {
		s.oauth.Clients = loaded.Clients
	} else {
		s.oauth.Clients = make(map[string]oauthClient)
	}
	if loaded.Tokens != nil {
		s.oauth.Tokens = loaded.Tokens
	} else {
		s.oauth.Tokens = make(map[string]oauthTokenRecord)
	}
}

func (s *Server) purgeDisallowedOAuthState(allowed map[string]bool) {
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	changed := false
	for k, rec := range s.oauth.Tokens {
		if !allowed[rec.Username] {
			delete(s.oauth.Tokens, k)
			changed = true
		}
	}
	for code, rec := range s.codes {
		if !allowed[rec.Username] {
			delete(s.codes, code)
		}
	}
	if changed {
		s.saveOAuthStateLocked()
	}
}

func (s *Server) saveOAuthStateLocked() {
	if s.cfg.StatePath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.cfg.StatePath), 0o700)
	data, err := json.MarshalIndent(s.oauth, "", "  ")
	if err != nil {
		return
	}
	tmp := s.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, s.cfg.StatePath)
	}
}

func (s *Server) resolveOAuthToken(raw string) (string, bool) {
	sum := sha256.Sum256([]byte(raw))
	h := hex.EncodeToString(sum[:])
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	rec, ok := s.oauth.Tokens[h]
	if !ok || rec.Kind != "access" {
		return "", false
	}
	if time.Now().After(rec.ExpiresAt) {
		delete(s.oauth.Tokens, h)
		s.saveOAuthStateLocked()
		return "", false
	}
	return rec.Username, true
}

func isTrustedGoogleUserContentHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	const suffix = ".googleusercontent.com"
	return strings.HasSuffix(host, suffix) && len(host) > len(suffix) && !strings.HasPrefix(host, ".") && !strings.Contains(host, "..")
}

func isTrustedGoogleCallbackURI(rawURI string) bool {
	u, err := url.Parse(rawURI)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "gemini.google.com" || isTrustedGoogleUserContentHost(host)
}

func isTrustedRedirectURI(rawURI string) bool {
	u, err := url.Parse(rawURI)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "127.0.0.1" || host == "localhost" {
		return scheme == "http" || scheme == "https"
	}
	return scheme == "https" && (host == "gemini.google.com" || isTrustedGoogleUserContentHost(host))
}

func (s *Server) allowedCORSOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}
	normOrigin := scheme + "://" + strings.ToLower(u.Host)

	if pubRaw := strings.TrimSpace(s.cfg.PublicURL); pubRaw != "" {
		if pubU, err := url.Parse(pubRaw); err == nil && pubU.Scheme != "" && pubU.Host != "" {
			pubOrigin := strings.ToLower(pubU.Scheme) + "://" + strings.ToLower(pubU.Host)
			if normOrigin == pubOrigin {
				return true
			}
		}
	}

	if scheme == "https" && u.Port() == "" {
		host := strings.ToLower(u.Hostname())
		if host == "gemini.google.com" || host == "aistudio.google.com" || isTrustedGoogleUserContentHost(host) {
			return true
		}
	}
	return false
}

func (s *Server) handleOAuthRoute(w http.ResponseWriter, r *http.Request) bool {
	pub := strings.TrimRight(s.cfg.PublicURL, "/")
	origin := r.Header.Get("Origin")
	originAllowed := false
	if origin != "" {
		w.Header().Add("Vary", "Origin")
		originAllowed = s.allowedCORSOrigin(origin)
		if originAllowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate")
		} else if r.Method == http.MethodOptions {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return true
		}
	}
	if r.Method == http.MethodOptions {
		if originAllowed {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version")
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	switch r.URL.Path {
	case "/.well-known/google-connected-apps":
		writeJSONResp(w, http.StatusNotFound, map[string]string{"error": "not_configured"})
		return true
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		writeJSONResp(w, http.StatusOK, map[string]any{
			"resource":                 pub + "/mcp",
			"authorization_servers":    []string{pub},
			"scopes_supported":         []string{oauthScope},
			"bearer_methods_supported": []string{"header"},
		})
		return true
	case "/.well-known/oauth-authorization-server":
		methods := []string{"client_secret_post", "client_secret_basic", "none"}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"issuer":                                    pub,
			"authorization_endpoint":                    pub + "/authorize",
			"token_endpoint":                            pub + "/token",
			"registration_endpoint":                     pub + "/register",
			"revocation_endpoint":                       pub + "/revoke",
			"response_types_supported":                  []string{"code"},
			"grant_types_supported":                     []string{"authorization_code", "refresh_token", "client_credentials"},
			"code_challenge_methods_supported":          []string{"S256"},
			"token_endpoint_auth_methods_supported":     methods,
			"revocation_endpoint_auth_methods_supported": methods,
			"scopes_supported":                          []string{oauthScope},
		})
		return true
	case "/register":
		s.handleRegister(w, r)
		return true
	case "/authorize":
		s.handleAuthorize(w, r)
		return true
	case "/oauth/consent":
		s.handleConsent(w, r)
		return true
	case "/token":
		s.handleToken(w, r)
		return true
	case "/revoke":
		s.handleRevoke(w, r)
		return true
	}
	return false
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkRateLimit(r, "register") {
		w.Header().Set("Retry-After", "60")
		writeJSONResp(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
		return
	}
	for _, rawURI := range req.RedirectURIs {
		if !isTrustedRedirectURI(rawURI) {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
			return
		}
	}
	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "client_secret_post"
	}
	client := oauthClient{
		ID:           "gemini-hub-" + randomSecret(16),
		Name:         strings.TrimSpace(req.ClientName),
		RedirectURIs: req.RedirectURIs,
	}
	if authMethod != "none" {
		client.Secret = randomSecret(24)
	}
	s.oauthMu.Lock()
	s.oauth.Clients[client.ID] = client
	s.saveOAuthStateLocked()
	s.oauthMu.Unlock()

	resp := map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": authMethod,
		"scope":                      oauthScope,
	}
	if client.Secret != "" {
		resp["client_secret"] = client.Secret
		resp["client_secret_expires_at"] = 0
	}
	writeJSONResp(w, http.StatusCreated, resp)
}

func (s *Server) validClientRedirect(clientID, redirectURI string) bool {
	if !isTrustedRedirectURI(redirectURI) {
		return false
	}
	s.oauthMu.Lock()
	c, ok := s.oauth.Clients[clientID]
	s.oauthMu.Unlock()
	if !ok {
		// Allow static Google OAuth callbacks even without prior /register.
		return isTrustedGoogleCallbackURI(redirectURI)
	}
	for _, allowed := range c.RedirectURIs {
		if allowed == redirectURI {
			return true
		}
	}
	return false
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	responseType := strings.TrimSpace(q.Get("response_type"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	method := strings.TrimSpace(q.Get("code_challenge_method"))
	state := q.Get("state")

	if responseType != "code" || clientID == "" || redirectURI == "" || !s.validClientRedirect(clientID, redirectURI) {
		http.Error(w, "Invalid OAuth authorization request", http.StatusBadRequest)
		return
	}
	if codeChallenge == "" || (method != "" && method != "S256") {
		http.Error(w, "PKCE S256 code_challenge is required", http.StatusBadRequest)
		return
	}
	s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, "")
}

func (s *Server) renderConsentForm(w http.ResponseWriter, clientID, redirectURI, codeChallenge, state, errMsg string) {
	csrfTok := s.issueCSRFToken(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'")
	var options strings.Builder
	s.mu.Lock()
	allowUsers := append([]string(nil), s.cfg.AllowUsers...)
	s.mu.Unlock()
	for _, u := range allowUsers {
		eu := html.EscapeString(u)
		options.WriteString(`<option value="` + eu + `">` + eu + `</option>`)
	}
	s.oauthMu.Lock()
	clientName := ""
	if c, ok := s.oauth.Clients[clientID]; ok {
		clientName = strings.TrimSpace(c.Name)
	}
	s.oauthMu.Unlock()
	clientDisplay := `<code>` + html.EscapeString(clientID) + `</code>`
	if clientName != "" && clientName != clientID {
		clientDisplay = html.EscapeString(clientName) + ` (<code>` + html.EscapeString(clientID) + `</code>)`
	}
	redirectHost := redirectURI
	if u, err := url.Parse(redirectURI); err == nil && u.Host != "" {
		redirectHost = u.Host
	}
	errHTML := ""
	if errMsg != "" {
		errHTML = `<p style="color:#c0392b;font-weight:600">` + html.EscapeString(errMsg) + `</p>`
	}
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>Gemini Harness Hub — Authorize</title>
<style>body{font-family:system-ui,sans-serif;max-width:420px;margin:48px auto;padding:0 16px;color:#111}
label{display:block;margin:12px 0 4px;font-weight:600}select,input{width:100%%;padding:8px;box-sizing:border-box}
.meta{background:#f4f6f8;border:1px solid #d0d7de;border-radius:6px;padding:10px 12px;margin:12px 0;font-size:14px}
button{margin-top:16px;width:100%%;padding:10px;background:#1d5c42;color:#fff;border:0;border-radius:6px;font-weight:600;cursor:pointer}</style>
</head><body><h2>Gemini Harness Hub</h2><p>Authorize MCP access to your isolated <code>/home/&lt;user&gt;/gemini-workspace</code>.</p>
<div class="meta"><div><strong>Client:</strong> %s</div><div><strong>Redirect Host:</strong> <code>%s</code></div></div>%s
<form method="POST" action="/oauth/consent">
<input type="hidden" name="csrf_token" value="%s">
<input type="hidden" name="client_id" value="%s">
<input type="hidden" name="redirect_uri" value="%s">
<input type="hidden" name="code_challenge" value="%s">
<input type="hidden" name="state" value="%s">
<label for="username">Linux User</label><select id="username" name="username">%s</select>
<label for="token">User Access Secret</label><input id="token" name="token" type="password" required autocomplete="current-password">
<button type="submit">Approve Access</button></form></body></html>`,
		clientDisplay,
		html.EscapeString(redirectHost),
		errHTML,
		html.EscapeString(csrfTok),
		html.EscapeString(clientID),
		html.EscapeString(redirectURI),
		html.EscapeString(codeChallenge),
		html.EscapeString(state),
		options.String(),
	)
}

func (s *Server) handleConsent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.checkRateLimit(r, "consent") {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	clientID := strings.TrimSpace(r.FormValue("client_id"))
	redirectURI := strings.TrimSpace(r.FormValue("redirect_uri"))
	codeChallenge := strings.TrimSpace(r.FormValue("code_challenge"))
	state := r.FormValue("state")
	username := strings.TrimSpace(r.FormValue("username"))
	secret := strings.TrimSpace(r.FormValue("token"))
	csrfTok := r.FormValue("csrf_token")

	if clientID == "" || redirectURI == "" || codeChallenge == "" || !s.validClientRedirect(clientID, redirectURI) {
		http.Error(w, "Invalid OAuth consent request", http.StatusBadRequest)
		return
	}
	if !s.verifyCSRFToken(r, csrfTok) {
		s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, "Session expired or invalid CSRF token. Please try again.")
		return
	}
	resolvedUser, ok := s.resolveToken(secret)
	if !ok || subtle.ConstantTimeCompare([]byte(resolvedUser), []byte(username)) != 1 {
		s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, "Invalid username or access secret.")
		return
	}
	if err := s.authorizeUser(username); err != nil {
		s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, err.Error())
		return
	}

	code := randomSecret(32)
	s.oauthMu.Lock()
	s.codes[code] = authCodeRecord{
		Code:          code,
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		Username:      username,
		ExpiresAt:     time.Now().Add(authCodeTTL),
	}
	s.oauthMu.Unlock()

	target, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "Invalid redirect_uri", http.StatusBadRequest)
		return
	}
	q := target.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (s *Server) verifyClientSecretLocked(clientID, providedSecret string) bool {
	c, ok := s.oauth.Clients[clientID]
	if !ok || c.Secret == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(providedSecret), []byte(c.Secret)) == 1
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	grantType := strings.TrimSpace(r.FormValue("grant_type"))
	clientID := strings.TrimSpace(r.FormValue("client_id"))
	clientSecret := strings.TrimSpace(r.FormValue("client_secret"))
	if basicID, basicSecret, ok := r.BasicAuth(); ok {
		basicID = strings.TrimSpace(basicID)
		basicSecret = strings.TrimSpace(basicSecret)
		if clientID != "" && basicID != "" && clientID != basicID {
			writeJSONResp(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		if clientID == "" {
			clientID = basicID
		}
		if clientSecret == "" {
			clientSecret = basicSecret
		}
	}

	switch grantType {
	case "authorization_code":
		if clientID == "" {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
			return
		}
		code := strings.TrimSpace(r.FormValue("code"))
		redirectURI := strings.TrimSpace(r.FormValue("redirect_uri"))
		verifier := strings.TrimSpace(r.FormValue("code_verifier"))

		s.oauthMu.Lock()
		rec, ok := s.codes[code]
		if ok {
			delete(s.codes, code)
		}
		secretOK := ok && s.verifyClientSecretLocked(rec.ClientID, clientSecret)
		s.oauthMu.Unlock()

		if !ok || time.Now().After(rec.ExpiresAt) || rec.RedirectURI != redirectURI || rec.ClientID != clientID {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if !secretOK {
			writeJSONResp(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		sum := sha256.Sum256([]byte(verifier))
		computed := base64.RawURLEncoding.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(computed), []byte(rec.CodeChallenge)) != 1 {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if err := s.authorizeUser(rec.Username); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		s.issueTokenPair(w, rec.Username, rec.ClientID)
	case "refresh_token":
		refreshRaw := strings.TrimSpace(r.FormValue("refresh_token"))
		sum := sha256.Sum256([]byte(refreshRaw))
		h := hex.EncodeToString(sum[:])

		s.oauthMu.Lock()
		rec, ok := s.oauth.Tokens[h]
		if !ok || rec.Kind != "refresh" || time.Now().After(rec.ExpiresAt) {
			if ok && time.Now().After(rec.ExpiresAt) {
				delete(s.oauth.Tokens, h)
				s.saveOAuthStateLocked()
			}
			s.oauthMu.Unlock()
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if (clientID != "" && rec.ClientID != clientID) || !s.verifyClientSecretLocked(rec.ClientID, clientSecret) {
			s.oauthMu.Unlock()
			writeJSONResp(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		delete(s.oauth.Tokens, h)
		s.saveOAuthStateLocked()
		s.oauthMu.Unlock()

		if err := s.authorizeUser(rec.Username); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		s.issueTokenPair(w, rec.Username, rec.ClientID)
	default:
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (s *Server) issueTokenPair(w http.ResponseWriter, username, clientID string) {
	accessRaw := "ghub_" + randomSecret(32)
	refreshRaw := "ghubr_" + randomSecret(32)
	accessHash := HashToken(accessRaw)
	refreshHash := HashToken(refreshRaw)
	now := time.Now()

	s.oauthMu.Lock()
	s.oauth.Tokens[accessHash] = oauthTokenRecord{
		TokenHash: accessHash, Username: username, ClientID: clientID, Kind: "access", ExpiresAt: now.Add(accessTokenTTL),
	}
	s.oauth.Tokens[refreshHash] = oauthTokenRecord{
		TokenHash: refreshHash, Username: username, ClientID: clientID, Kind: "refresh", ExpiresAt: now.Add(refreshTokenTTL),
	}
	s.saveOAuthStateLocked()
	s.oauthMu.Unlock()

	w.Header().Set("Cache-Control", "no-store")
	writeJSONResp(w, http.StatusOK, map[string]any{
		"access_token":  accessRaw,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenTTL.Seconds()),
		"refresh_token": refreshRaw,
		"scope":         oauthScope,
	})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	_ = r.ParseForm()
	if tok := strings.TrimSpace(r.FormValue("token")); tok != "" {
		h := HashToken(tok)
		s.oauthMu.Lock()
		delete(s.oauth.Tokens, h)
		s.saveOAuthStateLocked()
		s.oauthMu.Unlock()
	}
	w.WriteHeader(http.StatusOK)
}

func writeJSONResp(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
