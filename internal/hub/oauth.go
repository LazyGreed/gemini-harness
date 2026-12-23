package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	oauthScope             = oauth.ScopeMCP
	authCodeTTL            = 5 * time.Minute
	accessTokenTTL         = 24 * time.Hour
	refreshTokenTTL        = 30 * 24 * time.Hour
	csrfTokenTTL           = 15 * time.Minute
	rateLimitWindow        = 5 * time.Minute
	rateLimitMaxHits       = 25
	maxOAuthStateSize      = 32 << 20
	maxDCRStateSize        = maxOAuthStateSize / 2
	maxOAuthCSRFTokens     = 1024
	maxDashboardCSRFTokens = 256
	maxRegisteredClients   = 256
	maxAuthCodes           = 1024
	maxActiveTokens        = 4096
	maxRotatedRefresh      = 4096
	maxClientNameLen       = 256
	maxRedirectURILen      = 512
	dcrIdleTTL             = 30 * 24 * time.Hour

	// CSRFCookieName is the cookie carrying the OAuth consent CSRF token.
	CSRFCookieName = "ghub_csrf"
	// DashboardCSRFCookieName is the cookie carrying the admin dashboard CSRF token.
	DashboardCSRFCookieName = "ghub_dash_csrf"
)

type oauthClient struct {
	ID           string    `json:"client_id"`
	AuthMethod   string    `json:"token_endpoint_auth_method"`
	SecretHash   string    `json:"secret_sha256,omitempty"`
	Name         string    `json:"client_name,omitempty"`
	RedirectURIs []string  `json:"redirect_uris"`
	CreatedAt    time.Time `json:"created_at,omitempty"`
	LastUsedAt   time.Time `json:"last_used_at,omitempty"`
}

type authCodeRecord struct {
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
	Family    string    `json:"family,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

type rotatedRefreshRecord struct {
	ClientID  string    `json:"client_id"`
	Username  string    `json:"username"`
	Family    string    `json:"family"`
	ExpiresAt time.Time `json:"expires_at"`
}

type oauthState struct {
	Clients        map[string]oauthClient          `json:"clients"`
	Tokens         map[string]oauthTokenRecord     `json:"tokens"` // keyed by token_hash
	RotatedRefresh map[string]rotatedRefreshRecord `json:"rotated_refresh,omitempty"`
}

func (s *Server) loadOAuthState() error {
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	if s.oauth.Clients == nil {
		s.oauth.Clients = make(map[string]oauthClient)
	}
	if s.oauth.Tokens == nil {
		s.oauth.Tokens = make(map[string]oauthTokenRecord)
	}
	if s.oauth.RotatedRefresh == nil {
		s.oauth.RotatedRefresh = make(map[string]rotatedRefreshRecord)
	}
	if s.codes == nil {
		s.codes = make(map[string]authCodeRecord)
	}
	if s.cfg.StatePath == "" {
		return nil
	}
	if _, err := os.Lstat(s.cfg.StatePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("hub: stat OAuth state %s: %w", s.cfg.StatePath, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := oauth.LockFile(ctx, s.cfg.StatePath+".lock")
	if err != nil {
		return fmt.Errorf("hub: lock OAuth state %s: %w", s.cfg.StatePath, err)
	}
	defer unlock()

	var loaded oauthState
	if err := oauth.ReadJSONFile(s.cfg.StatePath, &loaded, true, maxOAuthStateSize); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("hub: load OAuth state %s: %w", s.cfg.StatePath, err)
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
	if loaded.RotatedRefresh != nil {
		s.oauth.RotatedRefresh = loaded.RotatedRefresh
	} else {
		s.oauth.RotatedRefresh = make(map[string]rotatedRefreshRecord)
	}
	return nil
}

func (s *Server) purgeRevokedOAuthState(allowed, rotated map[string]bool) error {
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	changed := false
	for k, rec := range s.oauth.Tokens {
		if !allowed[rec.Username] || rotated[rec.Username] {
			delete(s.oauth.Tokens, k)
			changed = true
		}
	}
	for k, rec := range s.oauth.RotatedRefresh {
		if !allowed[rec.Username] || rotated[rec.Username] {
			delete(s.oauth.RotatedRefresh, k)
			changed = true
		}
	}
	for code, rec := range s.codes {
		if !allowed[rec.Username] || rotated[rec.Username] {
			delete(s.codes, code)
		}
	}
	if changed {
		return s.saveOAuthStateLocked(context.Background())
	}
	return nil
}

func (s *Server) saveOAuthStateLocked(ctx context.Context) error {
	if s.cfg.StatePath == "" {
		return nil
	}
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unlock, err := oauth.LockFile(lockCtx, s.cfg.StatePath+".lock")
	if err != nil {
		return fmt.Errorf("hub: lock OAuth state %s: %w", s.cfg.StatePath, err)
	}
	defer unlock()
	if err := oauth.WriteJSONAtomic(s.cfg.StatePath, s.oauth, maxOAuthStateSize, nil); err != nil {
		return fmt.Errorf("hub: save OAuth state %s: %w", s.cfg.StatePath, err)
	}
	return nil
}

func (s *Server) resolveOAuthToken(raw string) (string, bool) {
	h := oauth.SHA256Hex(raw)
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	rec, ok := s.oauth.Tokens[h]
	if !ok || rec.Kind != "access" {
		return "", false
	}
	if time.Now().After(rec.ExpiresAt) {
		delete(s.oauth.Tokens, h)
		if err := s.saveOAuthStateLocked(context.Background()); err != nil && !oauth.IsUncertainDurability(err) {
			slog.Warn("hub: failed to persist expired token cleanup", "error", err)
		}
		return "", false
	}
	return rec.Username, true
}

func (s *Server) allowedCORSOrigin(origin string) bool {
	u, ok := oauth.ParseOrigin(strings.TrimSpace(origin))
	if !ok {
		return false
	}
	if pubU, ok := oauth.ParseOrigin(strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")); ok {
		if u.String() == pubU.String() {
			return true
		}
	}
	return oauth.IsTrustedOrigin(u.String())
}

func (s *Server) requestedResource(raw string) bool {
	res := strings.TrimSpace(raw)
	if res == "" {
		return true
	}
	return res == strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")+"/mcp"
}

func (s *Server) handleOAuthRoute(w http.ResponseWriter, r *http.Request) bool {
	pub := strings.TrimRight(s.cfg.PublicURL, "/")
	if r.URL.Path != "/oauth/consent" {
		origin := r.Header.Get("Origin")
		if origin != "" {
			w.Header().Add("Vary", "Origin")
			if s.allowedCORSOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
			} else if r.Method == http.MethodOptions {
				http.Error(w, "Origin not allowed", http.StatusForbidden)
				return true
			}
		}
		if r.Method == http.MethodOptions {
			if origin != "" && s.allowedCORSOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version, Mcp-Session-Id, Last-Event-ID")
			}
			w.WriteHeader(http.StatusNoContent)
			return true
		}
	}
	switch r.URL.Path {
	case "/.well-known/google-connected-apps":
		oauth.NoStore(w)
		oauth.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not_configured"})
		return true
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		oauth.NoStore(w)
		oauth.WriteJSON(w, http.StatusOK, oauth.ProtectedResourceMetadata(pub))
		return true
	case "/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp":
		oauth.NoStore(w)
		oauth.WriteJSON(w, http.StatusOK, oauth.AuthorizationServerMetadata(pub, []string{oauth.GrantCode, oauth.GrantRefresh}))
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
	oauth.NoStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.limiter.Allow(r, "register") {
		w.Header().Set("Retry-After", "60")
		oauth.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	if !oauth.HasContentType(r, "application/json") {
		oauth.WriteProblem(w, oauth.Problem{Status: http.StatusUnsupportedMediaType, Code: "invalid_request", Description: "Expected application/json"})
		return
	}
	body, status := oauth.ReadBody(w, r, oauth.MaxDCRBody)
	if status != 0 {
		oauth.WriteProblem(w, oauth.Problem{Status: status, Code: "invalid_request", Description: "Could not read registration body"})
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_client_metadata", "Expected a registration object"))
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 8 {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_redirect_uri", "One to eight trusted callback URLs are required"))
		return
	}
	clientName := strings.TrimSpace(req.ClientName)
	if len(clientName) > maxClientNameLen {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_client_metadata", "client_name exceeds maximum length"))
		return
	}
	for _, rawURI := range req.RedirectURIs {
		if len(rawURI) > maxRedirectURILen {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_redirect_uri", "Callback URL exceeds maximum length"))
			return
		}
		if !oauth.IsTrustedRedirectURI(rawURI, true, true) {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_redirect_uri", "Callback URL is outside the allowlist"))
			return
		}
	}
	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = oauth.AuthPost
	}
	if !slices.Contains(oauth.SupportedMethods, authMethod) {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_client_metadata", "Unsupported token_endpoint_auth_method"))
		return
	}
	now := s.now()
	client := oauthClient{
		ID:           "gemini-hub-" + oauth.RandomToken(16),
		AuthMethod:   authMethod,
		Name:         clientName,
		RedirectURIs: req.RedirectURIs,
		CreatedAt:    now,
		LastUsedAt:   now,
	}
	var rawSecret string
	if authMethod != oauth.AuthNone {
		rawSecret = oauth.RandomToken(32)
		client.SecretHash = oauth.SHA256Hex(rawSecret)
	}
	s.oauthMu.Lock()
	if !s.makeRoomForClientLocked(now) {
		s.oauthMu.Unlock()
		oauth.WriteProblem(w, oauth.Capacity("Client registration capacity reached"))
		return
	}
	s.oauth.Clients[client.ID] = client
	if size, err := oauth.EncodedJSONSize(s.oauth); err != nil || size > maxDCRStateSize {
		delete(s.oauth.Clients, client.ID)
		s.oauthMu.Unlock()
		oauth.WriteProblem(w, oauth.Capacity("OAuth client state capacity reached"))
		return
	}
	if err := s.saveOAuthStateLocked(r.Context()); err != nil && !oauth.IsUncertainDurability(err) {
		delete(s.oauth.Clients, client.ID)
		s.oauthMu.Unlock()
		oauth.WriteProblem(w, oauth.Problem{Status: http.StatusInternalServerError, Code: "server_error", Description: "Could not persist client registration"})
		return
	}
	s.oauthMu.Unlock()

	resp := map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        now.Unix(),
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{oauth.GrantCode, oauth.GrantRefresh},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": authMethod,
		"scope":                      oauthScope,
	}
	if rawSecret != "" {
		resp["client_secret"] = rawSecret
		resp["client_secret_expires_at"] = 0
	}
	oauth.WriteJSON(w, http.StatusCreated, resp)
}

func clientActivityTime(c oauthClient) time.Time {
	if !c.LastUsedAt.IsZero() {
		return c.LastUsedAt
	}
	return c.CreatedAt
}

// makeRoomForClientLocked prunes expired tokens/codes and idle or LRU unreferenced DCR clients
// so inserting one new client stays within s.maxClients. Returns false if all slots are pinned by active grants.
func (s *Server) makeRoomForClientLocked(now time.Time) bool {
	capLimit := s.maxClients
	if capLimit <= 0 {
		capLimit = maxRegisteredClients
	}
	for h, rec := range s.oauth.Tokens {
		if now.After(rec.ExpiresAt) {
			delete(s.oauth.Tokens, h)
		}
	}
	for code, rec := range s.codes {
		if now.After(rec.ExpiresAt) {
			delete(s.codes, code)
		}
	}
	active := make(map[string]bool)
	for _, rec := range s.oauth.Tokens {
		active[rec.ClientID] = true
	}
	for _, rec := range s.codes {
		active[rec.ClientID] = true
	}
	idleCutoff := now.Add(-dcrIdleTTL)
	for id, c := range s.oauth.Clients {
		if active[id] {
			continue
		}
		if t := clientActivityTime(c); !t.IsZero() && t.Before(idleCutoff) {
			delete(s.oauth.Clients, id)
		}
	}
	for len(s.oauth.Clients) >= capLimit {
		var victimID string
		var victimTime time.Time
		found := false
		for id, c := range s.oauth.Clients {
			if active[id] {
				continue
			}
			t := clientActivityTime(c)
			if !found || t.Before(victimTime) || (t.Equal(victimTime) && id < victimID) {
				victimID = id
				victimTime = t
				found = true
			}
		}
		if !found {
			return false
		}
		delete(s.oauth.Clients, victimID)
	}
	return true
}

func (s *Server) validRegisteredRedirect(clientID, redirectURI string) bool {
	if !oauth.IsTrustedRedirectURI(redirectURI, true, true) {
		return false
	}
	s.oauthMu.Lock()
	c, ok := s.oauth.Clients[clientID]
	s.oauthMu.Unlock()
	if !ok {
		return false
	}
	return slices.Contains(c.RedirectURIs, redirectURI)
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.limiter.Allow(r, "authorize") {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}
	if len(r.URL.RawQuery) > oauth.MaxOAuthBody {
		oauth.WriteProblem(w, oauth.Problem{Status: http.StatusRequestURITooLong, Code: "invalid_request", Description: "Authorization query too long"})
		return
	}
	q, err := oauth.UniqueParams(r.URL.RawQuery)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	responseType := strings.TrimSpace(q.Get("response_type"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	method := strings.TrimSpace(q.Get("code_challenge_method"))
	state := q.Get("state")

	if responseType != "code" || clientID == "" || redirectURI == "" || !s.validRegisteredRedirect(clientID, redirectURI) {
		http.Error(w, "Invalid OAuth authorization request", http.StatusBadRequest)
		return
	}
	if method != "S256" || !oauth.ValidRandomToken(codeChallenge, 32) || len(state) > 4096 {
		http.Error(w, "PKCE S256 code_challenge is required", http.StatusBadRequest)
		return
	}
	if !oauth.RequestedScope(q.Get("scope")) {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_scope", "Only the mcp scope is supported"))
		return
	}
	if !s.requestedResource(q.Get("resource")) {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_target", "Requested resource is not this MCP endpoint"))
		return
	}
	s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, "")
}

func (s *Server) renderConsentForm(w http.ResponseWriter, clientID, redirectURI, codeChallenge, state, errMsg string) {
	secure := strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.cfg.PublicURL)), "https://")
	csrfTok := s.csrf.Issue(w, "oauth:", CSRFCookieName, "/oauth/consent", secure)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	policy := "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'"
	if oauth.IsTrustedRedirectURI(redirectURI, true, true) {
		if callback, err := url.Parse(redirectURI); err == nil && callback.Scheme != "" && callback.Host != "" {
			if origin, ok := oauth.ParseOrigin(strings.ToLower(callback.Scheme) + "://" + strings.ToLower(callback.Host)); ok {
				// Chromium applies form-action to the callback reached after the form POST redirects.
				policy += " " + origin.String()
			}
		}
	}
	w.Header().Set("Content-Security-Policy", policy)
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
	oauth.NoStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.limiter.Allow(r, "consent") {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}
	params, err := oauth.ReadForm(w, r, oauth.MaxOAuthBody)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	clientID := strings.TrimSpace(params.Get("client_id"))
	redirectURI := strings.TrimSpace(params.Get("redirect_uri"))
	codeChallenge := strings.TrimSpace(params.Get("code_challenge"))
	state := params.Get("state")
	username := strings.TrimSpace(params.Get("username"))
	secret := strings.TrimSpace(params.Get("token"))
	csrfTok := params.Get("csrf_token")

	if clientID == "" || redirectURI == "" || !oauth.ValidRandomToken(codeChallenge, 32) || !s.validRegisteredRedirect(clientID, redirectURI) {
		http.Error(w, "Invalid OAuth consent request", http.StatusBadRequest)
		return
	}
	if !s.csrf.Verify(r, "oauth:", CSRFCookieName, csrfTok) {
		s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, "Session expired or invalid CSRF token. Please try again.")
		return
	}
	resolvedUser, ok := s.resolveToken(secret)
	if !ok || subtle.ConstantTimeCompare([]byte(resolvedUser), []byte(username)) != 1 {
		s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, "Invalid username or access secret.")
		return
	}
	if err := s.AuthorizeUser(username); err != nil {
		s.renderConsentForm(w, clientID, redirectURI, codeChallenge, state, err.Error())
		return
	}

	code := oauth.RandomToken(32)
	now := s.now()
	s.oauthMu.Lock()
	for k, rec := range s.codes {
		if now.After(rec.ExpiresAt) {
			delete(s.codes, k)
		}
	}
	for len(s.codes) >= maxAuthCodes {
		var oldestKey string
		var oldestExp time.Time
		for k, rec := range s.codes {
			if oldestKey == "" || rec.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = rec.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.codes, oldestKey)
	}
	s.codes[oauth.SHA256Hex(code)] = authCodeRecord{
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		Username:      username,
		ExpiresAt:     now.Add(authCodeTTL),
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

func (s *Server) authenticateClientLocked(r *http.Request, params url.Values) (string, oauthClient, error) {
	id, secret, usedBasic, err := oauth.ExtractClientCredentials(r, params)
	if err != nil {
		return "", oauthClient{}, err
	}
	c, ok := s.oauth.Clients[id]
	if !ok {
		return "", oauthClient{}, oauth.Unauthorized("invalid_client", "Client authentication failed")
	}
	if err := oauth.VerifyClientSecret(c.AuthMethod, c.SecretHash, secret, usedBasic, params.Has("client_secret")); err != nil {
		return "", oauthClient{}, err
	}
	c.LastUsedAt = s.now()
	s.oauth.Clients[id] = c
	return id, c, nil
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.limiter.Allow(r, "token") {
		w.Header().Set("Retry-After", "60")
		oauth.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	params, err := oauth.ReadForm(w, r, oauth.MaxOAuthBody)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	if !s.requestedResource(params.Get("resource")) {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_target", "Requested resource is not this MCP endpoint"))
		return
	}
	grantType := strings.TrimSpace(params.Get("grant_type"))

	switch grantType {
	case oauth.GrantCode:
		id, _, usedBasic, err := oauth.ExtractClientCredentials(r, params)
		if err != nil {
			oauth.WriteProblem(w, err)
			return
		}
		if id == "" && !usedBasic {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_request", "client_id is required"))
			return
		}
		code := strings.TrimSpace(params.Get("code"))
		redirectURI := strings.TrimSpace(params.Get("redirect_uri"))
		verifier := strings.TrimSpace(params.Get("code_verifier"))
		codeKey := oauth.SHA256Hex(code)

		s.oauthMu.Lock()
		clientID, _, authErr := s.authenticateClientLocked(r, params)
		if authErr != nil {
			s.oauthMu.Unlock()
			oauth.WriteProblem(w, authErr)
			return
		}
		rec, ok := s.codes[codeKey]
		if ok {
			delete(s.codes, codeKey)
		}
		s.oauthMu.Unlock()

		if !ok || time.Now().After(rec.ExpiresAt) || rec.RedirectURI != redirectURI || rec.ClientID != clientID {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "Authorization code is invalid, expired, or already used"))
			return
		}
		if !oauth.VerifyPKCE(verifier, rec.CodeChallenge) {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "PKCE verification failed"))
			return
		}
		if err := s.AuthorizeUser(rec.Username); err != nil {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "User is no longer authorized"))
			return
		}
		s.issueTokenPair(r.Context(), w, rec.Username, rec.ClientID, "")
	case oauth.GrantRefresh:
		refreshRaw := strings.TrimSpace(params.Get("refresh_token"))
		h := oauth.SHA256Hex(refreshRaw)
		now := s.now()

		s.oauthMu.Lock()
		clientID, _, authErr := s.authenticateClientLocked(r, params)
		if authErr != nil {
			s.oauthMu.Unlock()
			oauth.WriteProblem(w, authErr)
			return
		}
		rec, ok := s.oauth.Tokens[h]
		if !ok {
			if rotated, wasRotated := s.oauth.RotatedRefresh[h]; wasRotated && rotated.ClientID == clientID && !now.After(rotated.ExpiresAt) {
				s.revokeFamilyLocked(rotated.Family)
				if err := s.saveOAuthStateLocked(r.Context()); err != nil && !oauth.IsUncertainDurability(err) {
					slog.Warn("hub: failed to persist refresh reuse revocation", "error", err)
				}
				s.oauthMu.Unlock()
				oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "Refresh token reuse detected; session revoked"))
				return
			}
			s.oauthMu.Unlock()
			oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "Refresh token is invalid or expired"))
			return
		}
		if rec.Kind != "refresh" || now.After(rec.ExpiresAt) || rec.ClientID != clientID {
			if now.After(rec.ExpiresAt) {
				delete(s.oauth.Tokens, h)
				if err := s.saveOAuthStateLocked(r.Context()); err != nil && !oauth.IsUncertainDurability(err) {
					slog.Warn("hub: failed to persist expired refresh cleanup", "error", err)
				}
			}
			s.oauthMu.Unlock()
			oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "Refresh token is invalid or expired"))
			return
		}
		family := rec.Family
		if family == "" {
			family = h
		}
		delete(s.oauth.Tokens, h)
		s.recordRotatedRefreshLocked(h, rotatedRefreshRecord{
			ClientID:  rec.ClientID,
			Username:  rec.Username,
			Family:    family,
			ExpiresAt: rec.ExpiresAt,
		})
		if err := s.saveOAuthStateLocked(r.Context()); err != nil && !oauth.IsUncertainDurability(err) {
			s.oauth.Tokens[h] = rec
			delete(s.oauth.RotatedRefresh, h)
			s.oauthMu.Unlock()
			oauth.WriteProblem(w, oauth.Problem{Status: http.StatusInternalServerError, Code: "server_error", Description: "Could not persist refresh token rotation"})
			return
		}
		s.oauthMu.Unlock()

		if err := s.AuthorizeUser(rec.Username); err != nil {
			oauth.WriteProblem(w, oauth.BadRequest("invalid_grant", "User is no longer authorized"))
			return
		}
		s.issueTokenPair(r.Context(), w, rec.Username, rec.ClientID, family)
	default:
		oauth.WriteProblem(w, oauth.BadRequest("unsupported_grant_type", "Grant type is unsupported"))
	}
}

func (s *Server) pruneExpiredTokensLocked(now time.Time) {
	for k, rec := range s.oauth.Tokens {
		if now.After(rec.ExpiresAt) {
			delete(s.oauth.Tokens, k)
		}
	}
	for k, rec := range s.oauth.RotatedRefresh {
		if now.After(rec.ExpiresAt) {
			delete(s.oauth.RotatedRefresh, k)
		}
	}
}

func (s *Server) revokeFamilyLocked(family string) {
	if family == "" {
		return
	}
	for k, rec := range s.oauth.Tokens {
		if rec.Family == family {
			delete(s.oauth.Tokens, k)
		}
	}
}

func (s *Server) recordRotatedRefreshLocked(hash string, rec rotatedRefreshRecord) {
	if s.oauth.RotatedRefresh == nil {
		s.oauth.RotatedRefresh = make(map[string]rotatedRefreshRecord)
	}
	for len(s.oauth.RotatedRefresh) >= maxRotatedRefresh {
		var victim string
		var victimExp time.Time
		for k, v := range s.oauth.RotatedRefresh {
			if victim == "" || v.ExpiresAt.Before(victimExp) || (v.ExpiresAt.Equal(victimExp) && k < victim) {
				victim = k
				victimExp = v.ExpiresAt
			}
		}
		if victim == "" {
			break
		}
		delete(s.oauth.RotatedRefresh, victim)
	}
	s.oauth.RotatedRefresh[hash] = rec
}

func (s *Server) issueTokenPair(ctx context.Context, w http.ResponseWriter, username, clientID, family string) {
	accessRaw := "ghub_" + oauth.RandomToken(32)
	refreshRaw := "ghubr_" + oauth.RandomToken(32)
	accessHash := HashToken(accessRaw)
	refreshHash := HashToken(refreshRaw)
	if family == "" {
		family = refreshHash
	}
	now := s.now()

	s.oauthMu.Lock()
	s.pruneExpiredTokensLocked(now)
	if len(s.oauth.Tokens)+2 > maxActiveTokens {
		s.oauthMu.Unlock()
		oauth.WriteProblem(w, oauth.Capacity("OAuth token capacity reached"))
		return
	}
	s.oauth.Tokens[accessHash] = oauthTokenRecord{
		TokenHash: accessHash, Username: username, ClientID: clientID, Kind: "access", Family: family, ExpiresAt: now.Add(accessTokenTTL),
	}
	s.oauth.Tokens[refreshHash] = oauthTokenRecord{
		TokenHash: refreshHash, Username: username, ClientID: clientID, Kind: "refresh", Family: family, ExpiresAt: now.Add(refreshTokenTTL),
	}
	if err := s.saveOAuthStateLocked(ctx); err != nil && !oauth.IsUncertainDurability(err) {
		delete(s.oauth.Tokens, accessHash)
		delete(s.oauth.Tokens, refreshHash)
		s.oauthMu.Unlock()
		oauth.WriteProblem(w, oauth.Problem{Status: http.StatusInternalServerError, Code: "server_error", Description: "Could not persist issued tokens"})
		return
	}
	s.oauthMu.Unlock()

	oauth.NoStore(w)
	oauth.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessRaw,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenTTL.Seconds()),
		"refresh_token": refreshRaw,
		"scope":         oauthScope,
	})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	params, err := oauth.ReadForm(w, r, oauth.MaxOAuthBody)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	tok := strings.TrimSpace(params.Get("token"))
	if tok == "" {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_request", "Token is required"))
		return
	}
	h := HashToken(tok)
	s.oauthMu.Lock()
	clientID, _, authErr := s.authenticateClientLocked(r, params)
	if authErr != nil {
		s.oauthMu.Unlock()
		oauth.WriteProblem(w, authErr)
		return
	}
	if rec, ok := s.oauth.Tokens[h]; ok && rec.ClientID == clientID {
		family := rec.Family
		removed := make(map[string]oauthTokenRecord, 2)
		for k, tokRec := range s.oauth.Tokens {
			if k == h || (family != "" && tokRec.Family == family) {
				removed[k] = tokRec
			}
		}
		delete(s.oauth.Tokens, h)
		if family != "" {
			s.revokeFamilyLocked(family)
		}
		if err := s.saveOAuthStateLocked(r.Context()); err != nil {
			if oauth.IsUncertainDurability(err) {
				s.oauthMu.Unlock()
				w.Header().Set("Retry-After", "1")
				oauth.WriteProblem(w, oauth.Capacity("Revocation durability could not be confirmed. Retry revocation."))
				return
			}
			for k, prev := range removed {
				s.oauth.Tokens[k] = prev
			}
			s.oauthMu.Unlock()
			oauth.WriteProblem(w, oauth.Problem{Status: http.StatusInternalServerError, Code: "server_error", Description: "Could not persist token revocation"})
			return
		}
	}
	s.oauthMu.Unlock()
	w.WriteHeader(http.StatusOK)
}
