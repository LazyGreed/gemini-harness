package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	mcpScope     = "mcp"
	grantCode    = "authorization_code"
	grantRefresh = "refresh_token"
	grantClient  = "client_credentials"
	authPost     = "client_secret_post"
	authBasic    = "client_secret_basic"
	authNone     = "none"
	accessTTL    = 3600
	refreshTTL   = 90 * 24 * 3600
	consentTTL   = 600
	codeTTL      = 300
	maxOAuthBody = 32 << 10

	maxDCRBody              = 8 << 10
	maxDCRRecord            = 4 << 10
	maxDynamicClients       = 512
	maxUnapprovedClients    = 128
	maxRegistrations        = 16
	maxRegistrationsPerPeer = 4
	registrationWindow      = 60
	registrationTTL         = 3600
	clientIdleTTL           = 30 * 24 * 3600
	revocationRetryTTL      = 60
	maxPendingConsents      = 128
	maxPendingStatic        = 8
	maxPendingPerClient     = 4
	maxPendingPerPeer       = 4
	maxActiveCodes          = 256
	maxActiveLinks          = 256
	maxAccessPerLink        = 16
	maxUnlinkedAccess       = 256
)

var (
	supportedGrants         = []string{grantCode, grantRefresh, grantClient}
	supportedMethods        = []string{authPost, authBasic, authNone}
	registrationRateLimited = oauthProblem{http.StatusTooManyRequests, "temporarily_unavailable", "Registration rate limit reached"}
	pendingRateLimited      = oauthProblem{http.StatusTooManyRequests, "temporarily_unavailable", "Pending consent limit reached for this peer"}
)

type oauthProblem struct {
	Status      int    `json:"-"`
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

func (p oauthProblem) Error() string { return p.Code }

func oauthBad(code, description string) oauthProblem {
	return oauthProblem{http.StatusBadRequest, code, description}
}

func oauthCapacity(detail string) oauthProblem {
	return oauthProblem{http.StatusServiceUnavailable, "temporarily_unavailable", detail}
}

func writeOAuthProblem(w http.ResponseWriter, err error) {
	var problem oauthProblem
	if !errors.As(err, &problem) {
		problem = oauthProblem{http.StatusInternalServerError, "server_error", "OAuth operation failed"}
	}
	noStore(w)
	if problem.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="gemini-harness"`)
	}
	writeJSON(w, problem.Status, problem)
}

func (s *Server) authorityMetadata(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": s.publicURL, "authorization_endpoint": s.publicURL + "/authorize",
		"token_endpoint": s.publicURL + "/token", "registration_endpoint": s.publicURL + "/register",
		"revocation_endpoint": s.publicURL + "/revoke", "scopes_supported": []string{mcpScope},
		"response_types_supported": []string{"code"}, "grant_types_supported": supportedGrants,
		"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": supportedMethods,
		"revocation_endpoint_auth_methods_supported": supportedMethods,
	})
}

func (s *Server) googleMetadata(w http.ResponseWriter) {
	var body json.RawMessage
	err := s.store.readJSON("google-verification.json", &body, false, 64<<10)
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_configured"})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "invalid_verification_file"})
	default:
		writeJSON(w, http.StatusOK, body)
	}
}

func googleRedirect(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "#\\ \t\r\n") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return nil, false
	}
	switch strings.ToLower(u.Host) {
	case "oauth-redirect.googleusercontent.com", "oauth-redirect-sandbox.googleusercontent.com", "oauth-redirect-test.googleusercontent.com":
	default:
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

func requestedScope(raw string) bool {
	fields := strings.Fields(raw)
	return len(fields) == 0 || (len(fields) == 1 && fields[0] == mcpScope)
}

func (s *Server) requestedResource(raw string) bool {
	return raw == "" || raw == s.resource
}

type registration struct {
	Name          string   `json:"client_name,omitempty"`
	Redirects     []string `json:"redirect_uris"`
	Grants        []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
	AuthMethod    string   `json:"token_endpoint_auth_method"`
	Scope         string   `json:"scope"`
}

type registeredClient struct {
	registration
	ID            string `json:"client_id"`
	IssuedAt      int64  `json:"client_id_issued_at"`
	Secret        string `json:"client_secret,omitempty"`
	SecretExpires *int64 `json:"client_secret_expires_at,omitempty"`
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !contentType(r, "application/json") {
		writeOAuthProblem(w, oauthProblem{http.StatusUnsupportedMediaType, "invalid_request", "Expected application/json"})
		return
	}
	body, status := readBody(w, r, maxDCRBody)
	if status != 0 {
		writeOAuthProblem(w, oauthProblem{status, "invalid_request", "Could not read registration body"})
		return
	}
	var req *registration
	if err := json.Unmarshal(body, &req); err != nil || req == nil {
		writeOAuthProblem(w, oauthBad("invalid_client_metadata", "Expected a registration object"))
		return
	}
	if err := req.validate(); err != nil {
		writeOAuthProblem(w, err)
		return
	}
	result := registeredClient{registration: *req, ID: "gemini-client-" + randomToken(24), IssuedAt: time.Now().Unix()}
	client := client{Name: req.Name, Redirects: req.Redirects, Grants: req.Grants, AuthMethod: req.AuthMethod,
		InactiveAfter: result.IssuedAt + registrationTTL}
	if req.AuthMethod != authNone {
		result.Secret = randomToken(32)
		result.SecretExpires = new(int64)
		client.SecretHash = sha256Hex(result.Secret)
	}
	record, err := json.Marshal(client)
	if err != nil || len(record) > maxDCRRecord {
		writeOAuthProblem(w, oauthBad("invalid_client_metadata", "Registration metadata exceeds the stored size limit"))
		return
	}
	peer := s.requestIP(r)
	if err := s.store.update(r.Context(), func(data *state) error {
		return data.admitRegistration(result.ID, client, peer, time.Now().Unix())
	}); err != nil && !uncertainDurability(err) {
		if errors.Is(err, registrationRateLimited) {
			w.Header().Set("Retry-After", "60")
		}
		writeOAuthProblem(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (data *state) admitRegistration(id string, c client, peer string, now int64) error {
	global := data.DCR.next(now, registrationWindow)
	byPeer := data.DCRPeer[peer].next(now, registrationWindow)
	if global.Count > maxRegistrations || byPeer.Count > maxRegistrationsPerPeer {
		return registrationRateLimited
	}
	unapproved := 0
	for _, registered := range data.Clients {
		if !registered.Approved {
			unapproved++
		}
	}
	if len(data.Clients) >= maxDynamicClients || unapproved >= maxUnapprovedClients {
		return oauthCapacity("Registration capacity reached")
	}
	data.DCR = global
	data.DCRPeer[peer] = byPeer
	data.Clients[id] = c
	return nil
}

func (data *state) markApproved(id string, now int64) {
	if c, ok := data.Clients[id]; ok {
		c.Approved = true
		c.InactiveAfter = now + clientIdleTTL
		data.Clients[id] = c
	}
}

func (r *registration) validate() error {
	if len(r.Redirects) == 0 || len(r.Redirects) > 8 {
		return oauthBad("invalid_redirect_uri", "One to eight Google callback URLs are required")
	}
	for _, redirect := range r.Redirects {
		if _, ok := googleRedirect(redirect); !ok {
			return oauthBad("invalid_redirect_uri", "Callback URL is outside the Google allowlist")
		}
	}
	if r.AuthMethod == "" {
		r.AuthMethod = authBasic
	}
	if r.Grants == nil {
		r.Grants = []string{grantCode}
		if r.AuthMethod != authNone {
			r.Grants = append(r.Grants, grantRefresh)
		}
	}
	if r.ResponseTypes == nil {
		r.ResponseTypes = []string{"code"}
	}
	if !slices.Contains(supportedMethods, r.AuthMethod) || !requestedScope(r.Scope) || len(r.Name) > 256 ||
		len(r.ResponseTypes) != 1 || r.ResponseTypes[0] != "code" || !slices.Contains(r.Grants, grantCode) || len(r.Grants) > 2 {
		return oauthBad("invalid_client_metadata", "Unsupported registration options")
	}
	for _, item := range r.Grants {
		if item != grantCode && item != grantRefresh {
			return oauthBad("invalid_client_metadata", "Dynamic clients require operator consent and cannot use client credentials")
		}
		if item == grantRefresh && r.AuthMethod == authNone {
			return oauthBad("invalid_client_metadata", "Persistent linking requires confidential client authentication")
		}
	}
	r.Scope = mcpScope
	return nil
}

func (c client) allowsRedirect(uri string) bool {
	_, ok := googleRedirect(uri)
	return ok && slices.Contains(c.Redirects, uri)
}

func (s *Server) lookupClient(data state, id string) (client, bool) {
	if id == s.creds.Static.ID {
		return client{Name: "Gemini Pre-Registered Client", Grants: supportedGrants, Redirects: s.cfg.StaticRedirectURIs,
			AuthMethod: authPost, SecretHash: sha256Hex(s.creds.Static.Secret)}, true
	}
	result, ok := data.Clients[id]
	return result, ok
}

func uniqueParams(raw string) (url.Values, error) {
	params, err := url.ParseQuery(raw)
	if err != nil {
		return nil, oauthBad("invalid_request", "Invalid URL-encoded parameters")
	}
	for _, values := range params {
		if len(values) != 1 {
			return nil, oauthBad("invalid_request", "Repeated parameters are invalid")
		}
	}
	return params, nil
}

func oauthForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	if !contentType(r, "application/x-www-form-urlencoded") {
		return nil, oauthProblem{http.StatusUnsupportedMediaType, "invalid_request", "Expected a URL-encoded form"}
	}
	body, status := readBody(w, r, maxOAuthBody)
	if status != 0 {
		return nil, oauthProblem{status, "invalid_request", "Could not read form body"}
	}
	return uniqueParams(string(body))
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	w.Header().Set("Referrer-Policy", "no-referrer")
	if len(r.URL.RawQuery) > maxOAuthBody {
		writeOAuthProblem(w, oauthProblem{http.StatusRequestURITooLong, "invalid_request", "Authorization query too long"})
		return
	}
	params, err := uniqueParams(r.URL.RawQuery)
	if err != nil {
		writeOAuthProblem(w, err)
		return
	}
	if params.Get("response_type") != "code" {
		writeOAuthProblem(w, oauthBad("unsupported_response_type", "Only authorization code is supported"))
		return
	}
	challenge := params.Get("code_challenge")
	if params.Get("code_challenge_method") != "S256" || !validRandomToken(challenge, 32) || len(params.Get("state")) > 4096 {
		writeOAuthProblem(w, oauthBad("invalid_request", "An S256 PKCE challenge is required and state is limited to 4096 bytes"))
		return
	}
	if !requestedScope(params.Get("scope")) {
		writeOAuthProblem(w, oauthBad("invalid_scope", "Only the mcp scope is supported"))
		return
	}
	if !s.requestedResource(params.Get("resource")) {
		writeOAuthProblem(w, oauthBad("invalid_target", "Requested resource is not this MCP endpoint"))
		return
	}
	id := params.Get("client_id")
	peer := s.requestIP(r)
	req := randomToken(32)
	err = s.store.update(r.Context(), func(data *state) error {
		client, ok := s.lookupClient(*data, id)
		if !ok || !slices.Contains(client.Grants, grantCode) {
			return oauthBad("unauthorized_client", "Client is not registered for authorization code")
		}
		redirect := params.Get("redirect_uri")
		explicit := params.Has("redirect_uri")
		if !explicit && len(client.Redirects) == 1 {
			redirect = client.Redirects[0]
		}
		if !client.allowsRedirect(redirect) {
			return oauthBad("invalid_request", "Invalid or unregistered Google callback URL")
		}
		if err := data.admitConsent(id, s.creds.Static.ID, peer); err != nil {
			return err
		}
		data.Pending[sha256Hex(req)] = consentGrant{
			codeGrant: codeGrant{
				grant: grant{ClientID: id, Principal: "link:" + randomToken(24), Scope: mcpScope, Resource: s.resource,
					Redirect: redirect, Expires: time.Now().Unix() + consentTTL},
				RedirectExplicit: explicit, Challenge: challenge,
			},
			State: params.Get("state"), Peer: peer,
		}
		return nil
	})
	if err != nil && !uncertainDurability(err) {
		if errors.Is(err, pendingRateLimited) {
			w.Header().Set("Retry-After", "600")
		}
		writeOAuthProblem(w, err)
		return
	}
	http.Redirect(w, r, s.publicURL+"/oauth/consent?req="+req, http.StatusFound)
}

func (data *state) admitConsent(id, staticID, peer string) error {
	static := id == staticID
	capacity, clientCapacity := maxPendingConsents, maxPendingPerClient
	if static {
		capacity, clientCapacity = maxPendingStatic, maxPendingStatic
	}
	total, byClient, byPeer := 0, 0, 0
	for _, pending := range data.Pending {
		if (pending.ClientID == staticID) != static {
			continue
		}
		total++
		if pending.ClientID == id {
			byClient++
		}
		if pending.Peer == peer {
			byPeer++
		}
	}
	if byPeer >= maxPendingPerPeer {
		return pendingRateLimited
	}
	if total >= capacity || byClient >= clientCapacity {
		return oauthCapacity("Pending consent capacity reached")
	}
	return nil
}

func (s *Server) authenticateClient(r *http.Request, params url.Values, data state, revocationDigest string) (string, client, error) {
	invalid := oauthProblem{http.StatusUnauthorized, "invalid_client", "Client authentication failed"}
	id, secret := params.Get("client_id"), params.Get("client_secret")
	headers := r.Header.Values("Authorization")
	basic := len(headers) != 0
	if basic {
		user, pass, ok := r.BasicAuth()
		user, userErr := url.QueryUnescape(user)
		pass, passErr := url.QueryUnescape(pass)
		if len(headers) != 1 || !ok || userErr != nil || passErr != nil ||
			(params.Has("client_id") && user != id) || params.Has("client_secret") {
			return "", client{}, invalid
		}
		id, secret = user, pass
	}
	c, ok := s.lookupClient(data, id)
	if !ok && revocationDigest != "" {
		if retry, exists := data.RevocationRetries[id]; exists && sameSecret(retry.TokenDigest, revocationDigest) {
			c, ok = client{AuthMethod: retry.AuthMethod, SecretHash: retry.SecretHash}, true
		}
	}
	if !ok {
		return "", client{}, invalid
	}
	if c.AuthMethod == authNone {
		if basic || params.Has("client_secret") {
			return "", client{}, invalid
		}
	} else if (c.AuthMethod == authBasic && !basic) || secret == "" || !sameSecret(c.SecretHash, sha256Hex(secret)) {
		return "", client{}, invalid
	}
	return id, c, nil
}

type tokenResponse struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token,omitempty"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
	Scope   string `json:"scope"`
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	params, err := oauthForm(w, r)
	if err != nil {
		writeOAuthProblem(w, err)
		return
	}
	var result tokenResponse
	err = s.store.update(r.Context(), func(data *state) error {
		id, c, err := s.authenticateClient(r, params, *data, "")
		if err != nil {
			return err
		}
		kind := params.Get("grant_type")
		if !slices.Contains(supportedGrants, kind) {
			return oauthBad("unsupported_grant_type", "Grant type is unsupported")
		}
		if !slices.Contains(c.Grants, kind) {
			return oauthBad("unauthorized_client", "Client is not registered for this grant")
		}
		if !requestedScope(params.Get("scope")) {
			return oauthBad("invalid_scope", "Only the mcp scope is supported")
		}
		if !s.requestedResource(params.Get("resource")) {
			return oauthBad("invalid_target", "Requested resource is not this MCP endpoint")
		}
		g, err := s.consumeGrant(data, params, id, c, kind)
		if err != nil {
			return err
		}
		refresh := params.Get("refresh_token")
		if kind != grantRefresh {
			refresh = ""
			if kind == grantCode && slices.Contains(c.Grants, grantRefresh) {
				refresh = randomToken(48)
			}
		}
		result, err = data.issue(g, refresh)
		return err
	})
	// After rename the grant is visible and the code consumed. Return the
	// issued tokens even if their survival across a crash is unconfirmed.
	if err != nil && !uncertainDurability(err) {
		writeOAuthProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) consumeGrant(data *state, params url.Values, id string, c client, kind string) (grant, error) {
	invalid := oauthBad("invalid_grant", "Grant is invalid, expired, or already used")
	switch kind {
	case grantCode:
		key := sha256Hex(params.Get("code"))
		code := data.Codes[key]
		redirect := params.Get("redirect_uri")
		if !s.validGrant(code.grant, id) || !c.allowsRedirect(code.Redirect) || (code.RedirectExplicit && !params.Has("redirect_uri")) ||
			(params.Has("redirect_uri") && redirect != code.Redirect) || !verifyPKCE(params.Get("code_verifier"), code.Challenge) {
			return grant{}, invalid
		}
		delete(data.Codes, key)
		return code.grant, nil
	case grantRefresh:
		key := sha256Hex(params.Get("refresh_token"))
		refresh := data.Refresh[key]
		if !s.validGrant(refresh, id) || !c.allowsRedirect(refresh.Redirect) {
			return grant{}, invalid
		}
		return refresh, nil
	case grantClient:
		if c.AuthMethod == authNone || c.SecretHash == "" {
			return grant{}, oauthBad("unauthorized_client", "Client credentials require a confidential client")
		}
		return grant{ClientID: id, Principal: "client:" + id, Scope: mcpScope, Resource: s.resource}, nil
	default:
		return grant{}, invalid
	}
}

func (s *Server) validGrant(g grant, id string) bool {
	return g.ClientID == id && g.Resource == s.resource && g.Scope == mcpScope &&
		g.Principal != "" && g.Expires > time.Now().Unix()
}

func (data *state) issue(g grant, refresh string) (tokenResponse, error) {
	limit := maxUnlinkedAccess
	if refresh != "" {
		g.Family = sha256Hex(refresh)
		if _, exists := data.Refresh[g.Family]; !exists && len(data.Refresh) >= maxActiveLinks {
			return tokenResponse{}, oauthCapacity("OAuth link capacity reached")
		}
		limit = maxAccessPerLink
	}
	count := 0
	for _, access := range data.Access {
		if access.Family == g.Family {
			count++
		}
	}
	if count >= limit {
		return tokenResponse{}, oauthCapacity("Active access token capacity reached")
	}

	now := time.Now().Unix()
	result := tokenResponse{Access: randomToken(32), Refresh: refresh, Type: "Bearer", Expires: accessTTL, Scope: g.Scope}
	if refresh != "" {
		// Google Persistent Linking keeps one refresh token for the lifetime of the grant.
		g.Expires = max(data.Refresh[g.Family].Expires, now+refreshTTL)
		data.Refresh[g.Family] = g
	}
	g.Expires = now + accessTTL
	data.Access[sha256Hex(result.Access)] = g
	data.markApproved(g.ClientID, now)
	return result, nil
}

func (data *state) revokeFamily(key string) {
	if key == "" {
		return
	}
	delete(data.Refresh, key)
	for access, g := range data.Access {
		if g.Family == key {
			delete(data.Access, access)
		}
	}
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	params, err := oauthForm(w, r)
	if err != nil {
		writeOAuthProblem(w, err)
		return
	}
	token := params.Get("token")
	if token == "" {
		writeOAuthProblem(w, oauthBad("invalid_request", "Token is required"))
		return
	}
	key := sha256Hex(token)
	err = s.store.update(r.Context(), func(data *state) error {
		id, _, err := s.authenticateClient(r, params, *data, key)
		if err != nil {
			return err
		}
		if access := data.Access[key]; access.ClientID == id {
			delete(data.Access, key)
			data.revokeFamily(access.Family)
		} else if data.Refresh[key].ClientID == id {
			data.revokeFamily(key)
		} else {
			return confirmState
		}
		// Pruning may remove the registration after this grant is revoked.
		until := time.Now().Unix() + revocationRetryTTL
		if c, ok := data.Clients[id]; ok && c.InactiveAfter < until {
			if data.RevocationRetries == nil {
				data.RevocationRetries = make(map[string]revocationRetry)
			}
			data.RevocationRetries[id] = revocationRetry{
				AuthMethod: c.AuthMethod, SecretHash: c.SecretHash, TokenDigest: key, Until: until,
			}
		}
		return nil
	})
	if err != nil {
		if uncertainDurability(err) {
			w.Header().Set("Retry-After", "1")
			err = oauthCapacity("Revocation durability could not be confirmed. Retry revocation.")
		}
		writeOAuthProblem(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
