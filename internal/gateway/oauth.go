package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	mcpScope     = oauth.ScopeMCP
	GrantCode    = oauth.GrantCode
	GrantRefresh = oauth.GrantRefresh
	GrantClient  = oauth.GrantClient
	AuthPost     = oauth.AuthPost
	AuthBasic    = oauth.AuthBasic
	AuthNone     = oauth.AuthNone

	accessTTL                = 3600
	RefreshTTL               = 90 * 24 * 3600
	PublicRefreshMaxLifetime = 30 * 24 * 3600
	ConsentTTL               = 600
	codeTTL                  = 300
	RevocationRetryTTL       = 60

	maxDCRRecord            = 4 << 10
	maxDynamicClients       = 512
	MaxUnapprovedClients    = 128
	MaxRegistrations        = 16
	MaxRegistrationsPerPeer = 4
	registrationWindow      = 60
	registrationTTL         = 3600
	clientIdleTTL           = 30 * 24 * 3600
	MaxPendingConsents      = 128
	maxPendingStatic        = 8
	maxPendingPerClient     = 4
	MaxPendingPerPeer       = 4
	maxActiveCodes          = 256
	MaxActiveLinks          = 256
	maxAccessPerLink        = 16
	maxUnlinkedAccess       = 256
	maxRotatedRefresh       = 4096
)

var (
	registrationRateLimited = oauth.Problem{Status: http.StatusTooManyRequests, Code: "temporarily_unavailable", Description: "Registration rate limit reached"}
	pendingRateLimited      = oauth.Problem{Status: http.StatusTooManyRequests, Code: "temporarily_unavailable", Description: "Pending consent limit reached for this peer"}
	errRefreshReuse         = errors.New("refresh token reuse detected")
)

func (s *Server) authorityMetadata(w http.ResponseWriter) {
	oauth.WriteJSON(w, http.StatusOK, oauth.AuthorizationServerMetadata(s.publicURL, oauth.SupportedGrants))
}

func (s *Server) googleMetadata(w http.ResponseWriter) {
	var body json.RawMessage
	err := oauth.ReadJSONRoot(s.store.root, "google-verification.json", &body, false, 64<<10)
	switch {
	case errors.Is(err, os.ErrNotExist):
		oauth.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not_configured"})
	case err != nil:
		oauth.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "invalid_verification_file"})
	default:
		oauth.WriteJSON(w, http.StatusOK, body)
	}
}

func (s *Server) requestedResource(raw string) bool {
	return raw == "" || raw == s.resource
}

// Registration describes a dynamic OAuth 2.0 client registration request (RFC 7591).
type Registration struct {
	Name          string   `json:"client_name,omitempty"`
	Redirects     []string `json:"redirect_uris"`
	Grants        []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
	AuthMethod    string   `json:"token_endpoint_auth_method"`
	Scope         string   `json:"scope"`
}

// RegisteredClient is the response returned by /register.
type RegisteredClient struct {
	Registration
	ID            string `json:"client_id"`
	IssuedAt      int64  `json:"client_id_issued_at"`
	Secret        string `json:"client_secret,omitempty"`
	SecretExpires *int64 `json:"client_secret_expires_at,omitempty"`
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	if !oauth.HasContentType(r, "application/json") {
		oauth.WriteProblem(w, oauth.Problem{Status: http.StatusUnsupportedMediaType, Code: "invalid_request", Description: "Expected application/json"})
		return
	}
	body, status := oauth.ReadBody(w, r, oauth.MaxDCRBody)
	if status != 0 {
		oauth.WriteProblem(w, oauth.Problem{Status: status, Code: "invalid_request", Description: "Could not read registration body"})
		return
	}
	var req *Registration
	if err := json.Unmarshal(body, &req); err != nil || req == nil {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_client_metadata", "Expected a registration object"))
		return
	}
	if err := req.validate(); err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	result := RegisteredClient{Registration: *req, ID: "gemini-client-" + oauth.RandomToken(24), IssuedAt: time.Now().Unix()}
	c := ClientRecord{Name: req.Name, Redirects: req.Redirects, Grants: req.Grants, AuthMethod: req.AuthMethod,
		InactiveAfter: result.IssuedAt + registrationTTL}
	if req.AuthMethod != AuthNone {
		result.Secret = oauth.RandomToken(32)
		result.SecretExpires = new(int64)
		c.SecretHash = oauth.SHA256Hex(result.Secret)
	}
	record, err := json.Marshal(c)
	if err != nil || len(record) > maxDCRRecord {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_client_metadata", "Registration metadata exceeds the stored size limit"))
		return
	}
	peer := s.RequestIP(r)
	if err := s.store.update(r.Context(), func(data *OAuthState) error {
		return data.admitRegistration(result.ID, c, peer, time.Now().Unix())
	}); err != nil && !oauth.IsUncertainDurability(err) {
		if errors.Is(err, registrationRateLimited) {
			w.Header().Set("Retry-After", "60")
		}
		oauth.WriteProblem(w, err)
		return
	}
	oauth.WriteJSON(w, http.StatusCreated, result)
}

func (data *OAuthState) admitRegistration(id string, c ClientRecord, peer string, now int64) error {
	global := data.DCR.Next(now, registrationWindow)
	byPeer := data.DCRPeer[peer].Next(now, registrationWindow)
	if global.Count > MaxRegistrations || byPeer.Count > MaxRegistrationsPerPeer {
		return registrationRateLimited
	}
	unapproved := 0
	for _, registered := range data.Clients {
		if !registered.Approved {
			unapproved++
		}
	}
	if len(data.Clients) >= maxDynamicClients || unapproved >= MaxUnapprovedClients {
		return oauth.Capacity("Registration capacity reached")
	}
	data.DCR = global
	data.DCRPeer[peer] = byPeer
	data.Clients[id] = c
	return nil
}

func (data *OAuthState) markApproved(id string, now int64) {
	if c, ok := data.Clients[id]; ok {
		c.Approved = true
		c.InactiveAfter = now + clientIdleTTL
		data.Clients[id] = c
	}
}

func (r *Registration) validate() error {
	if len(r.Redirects) == 0 || len(r.Redirects) > 8 {
		return oauth.BadRequest("invalid_redirect_uri", "One to eight trusted callback URLs are required")
	}
	for _, redirect := range r.Redirects {
		if _, ok := oauth.TrustedRedirect(redirect); !ok {
			return oauth.BadRequest("invalid_redirect_uri", "Callback URL is outside the trusted allowlist")
		}
	}
	if r.AuthMethod == "" {
		r.AuthMethod = AuthBasic
	}
	if r.Grants == nil {
		r.Grants = []string{GrantCode}
		if r.AuthMethod != AuthNone {
			r.Grants = append(r.Grants, GrantRefresh)
		}
	}
	if r.ResponseTypes == nil {
		r.ResponseTypes = []string{"code"}
	}
	if !slices.Contains(oauth.SupportedMethods, r.AuthMethod) || !oauth.RequestedScope(r.Scope) || len(r.Name) > 256 ||
		len(r.ResponseTypes) != 1 || r.ResponseTypes[0] != "code" || !slices.Contains(r.Grants, GrantCode) || len(r.Grants) > 2 {
		return oauth.BadRequest("invalid_client_metadata", "Unsupported registration options")
	}
	for _, item := range r.Grants {
		if item != GrantCode && item != GrantRefresh {
			return oauth.BadRequest("invalid_client_metadata", "Dynamic clients require operator consent and cannot use client credentials")
		}
	}
	r.Scope = mcpScope
	return nil
}

func (c ClientRecord) allowsRedirect(uri string) bool {
	_, ok := oauth.TrustedRedirect(uri)
	return ok && slices.Contains(c.Redirects, uri)
}

func (s *Server) lookupClient(data OAuthState, id string) (ClientRecord, bool) {
	if id == s.creds.Static.ID {
		return ClientRecord{Name: "Pre-Registered OAuth Client", Grants: oauth.SupportedGrants, Redirects: s.cfg.StaticRedirectURIs,
			AuthMethod: AuthPost, SecretHash: oauth.SHA256Hex(s.creds.Static.Secret)}, true
	}
	result, ok := data.Clients[id]
	return result, ok
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	w.Header().Set("Referrer-Policy", "no-referrer")
	if len(r.URL.RawQuery) > oauth.MaxOAuthBody {
		oauth.WriteProblem(w, oauth.Problem{Status: http.StatusRequestURITooLong, Code: "invalid_request", Description: "Authorization query too long"})
		return
	}
	params, err := oauth.UniqueParams(r.URL.RawQuery)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	if params.Get("response_type") != "code" {
		oauth.WriteProblem(w, oauth.BadRequest("unsupported_response_type", "Only authorization code is supported"))
		return
	}
	challenge := params.Get("code_challenge")
	if params.Get("code_challenge_method") != "S256" || !oauth.ValidRandomToken(challenge, 32) || len(params.Get("state")) > 4096 {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_request", "An S256 PKCE challenge is required and state is limited to 4096 bytes"))
		return
	}
	if !oauth.RequestedScope(params.Get("scope")) {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_scope", "Only the mcp scope is supported"))
		return
	}
	if !s.requestedResource(params.Get("resource")) {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_target", "Requested resource is not this MCP endpoint"))
		return
	}
	id := params.Get("client_id")
	peer := s.RequestIP(r)
	req := oauth.RandomToken(32)
	err = s.store.update(r.Context(), func(data *OAuthState) error {
		c, ok := s.lookupClient(*data, id)
		if !ok || !slices.Contains(c.Grants, GrantCode) {
			return oauth.BadRequest("unauthorized_client", "Client is not registered for authorization code")
		}
		redirect := params.Get("redirect_uri")
		explicit := params.Has("redirect_uri")
		if !explicit && len(c.Redirects) == 1 {
			redirect = c.Redirects[0]
		}
		if !c.allowsRedirect(redirect) {
			return oauth.BadRequest("invalid_request", "Invalid or unregistered callback URL")
		}
		if err := data.admitConsent(id, s.creds.Static.ID, peer); err != nil {
			return err
		}
		data.Pending[oauth.SHA256Hex(req)] = ConsentGrantRecord{
			CodeGrantRecord: CodeGrantRecord{
				GrantRecord: GrantRecord{ClientID: id, Principal: "link:" + oauth.RandomToken(24), Scope: mcpScope, Resource: s.resource,
					Redirect: redirect, Expires: time.Now().Unix() + ConsentTTL},
				RedirectExplicit: explicit, Challenge: challenge,
			},
			State: params.Get("state"), Peer: peer,
		}
		return nil
	})
	if err != nil && !oauth.IsUncertainDurability(err) {
		if errors.Is(err, pendingRateLimited) {
			w.Header().Set("Retry-After", "600")
		}
		oauth.WriteProblem(w, err)
		return
	}
	http.Redirect(w, r, s.publicURL+"/oauth/consent?req="+req, http.StatusFound)
}

func (data *OAuthState) admitConsent(id, staticID, peer string) error {
	static := id == staticID
	capacity, clientCapacity := MaxPendingConsents, maxPendingPerClient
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
	if byPeer >= MaxPendingPerPeer {
		return pendingRateLimited
	}
	if total >= capacity || byClient >= clientCapacity {
		return oauth.Capacity("Pending consent capacity reached")
	}
	return nil
}

func (s *Server) authenticateClient(r *http.Request, params url.Values, data OAuthState, revocationDigest string) (string, ClientRecord, error) {
	id, secret, basic, err := oauth.ExtractClientCredentials(r, params)
	if err != nil {
		return "", ClientRecord{}, err
	}
	c, ok := s.lookupClient(data, id)
	if !ok && revocationDigest != "" {
		if retry, exists := data.RevocationRetries[id]; exists && oauth.SameSecret(retry.TokenDigest, revocationDigest) {
			c, ok = ClientRecord{AuthMethod: retry.AuthMethod, SecretHash: retry.SecretHash}, true
		}
	}
	if !ok {
		return "", ClientRecord{}, oauth.Unauthorized("invalid_client", "Client authentication failed")
	}
	if err := oauth.VerifyClientSecret(c.AuthMethod, c.SecretHash, secret, basic, params.Has("client_secret")); err != nil {
		return "", ClientRecord{}, err
	}
	return id, c, nil
}

// TokenResponse represents the JSON payload returned by /token.
type TokenResponse struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token,omitempty"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
	Scope   string `json:"scope"`
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	params, err := oauth.ReadForm(w, r, oauth.MaxOAuthBody)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	var result TokenResponse
	var reuseErr error
	err = s.store.update(r.Context(), func(data *OAuthState) error {
		id, c, err := s.authenticateClient(r, params, *data, "")
		if err != nil {
			return err
		}
		kind := params.Get("grant_type")
		if !slices.Contains(oauth.SupportedGrants, kind) {
			return oauth.BadRequest("unsupported_grant_type", "Grant type is unsupported")
		}
		if !slices.Contains(c.Grants, kind) {
			return oauth.BadRequest("unauthorized_client", "Client is not registered for this grant")
		}
		if !oauth.RequestedScope(params.Get("scope")) {
			return oauth.BadRequest("invalid_scope", "Only the mcp scope is supported")
		}
		if !s.requestedResource(params.Get("resource")) {
			return oauth.BadRequest("invalid_target", "Requested resource is not this MCP endpoint")
		}
		g, err := s.consumeGrant(data, params, id, c, kind)
		if errors.Is(err, errRefreshReuse) {
			reuseErr = oauth.BadRequest("invalid_grant", "Grant is invalid, expired, or already used")
			return nil
		}
		if err != nil {
			return err
		}
		rotate := c.AuthMethod == AuthNone
		refresh := ""
		switch kind {
		case GrantRefresh:
			if rotate {
				refresh = oauth.RandomToken(48)
			} else {
				refresh = params.Get("refresh_token")
			}
		case GrantCode:
			if slices.Contains(c.Grants, GrantRefresh) {
				refresh = oauth.RandomToken(48)
			}
		}
		result, err = data.issue(g, refresh, rotate)
		return err
	})
	// After rename the grant is visible and the code consumed. Return the
	// issued tokens even if their survival across a crash is unconfirmed.
	if err != nil && !oauth.IsUncertainDurability(err) {
		oauth.WriteProblem(w, err)
		return
	}
	if reuseErr != nil {
		oauth.WriteProblem(w, reuseErr)
		return
	}
	oauth.WriteJSON(w, http.StatusOK, result)
}

func (s *Server) consumeGrant(data *OAuthState, params url.Values, id string, c ClientRecord, kind string) (GrantRecord, error) {
	invalid := oauth.BadRequest("invalid_grant", "Grant is invalid, expired, or already used")
	switch kind {
	case GrantCode:
		key := oauth.SHA256Hex(params.Get("code"))
		code := data.Codes[key]
		redirect := params.Get("redirect_uri")
		if !s.validGrant(code.GrantRecord, id) || !c.allowsRedirect(code.Redirect) || (code.RedirectExplicit && !params.Has("redirect_uri")) ||
			(params.Has("redirect_uri") && redirect != code.Redirect) || !oauth.VerifyPKCE(params.Get("code_verifier"), code.Challenge) {
			return GrantRecord{}, invalid
		}
		delete(data.Codes, key)
		return code.GrantRecord, nil
	case GrantRefresh:
		key := oauth.SHA256Hex(params.Get("refresh_token"))
		refresh, ok := data.Refresh[key]
		if !ok {
			if rotated, wasRotated := data.RotatedRefresh[key]; wasRotated && rotated.ClientID == id && rotated.Expires > time.Now().Unix() {
				data.revokeFamily(rotated.Family)
				return GrantRecord{}, errRefreshReuse
			}
			return GrantRecord{}, invalid
		}
		if !s.validGrant(refresh, id) || !c.allowsRedirect(refresh.Redirect) {
			return GrantRecord{}, invalid
		}
		if c.AuthMethod == AuthNone {
			family := refresh.Family
			if family == "" {
				family = key
			}
			refresh.Family = family
			if refresh.MaxExpires == 0 {
				refresh.MaxExpires = refresh.Expires
			}
			delete(data.Refresh, key)
			data.recordRotatedRefresh(key, RotatedRefreshRecord{
				ClientID: id,
				Family:   family,
				Expires:  refresh.MaxExpires,
			})
		}
		return refresh, nil
	case GrantClient:
		if c.AuthMethod == AuthNone || c.SecretHash == "" {
			return GrantRecord{}, oauth.BadRequest("unauthorized_client", "Client credentials require a confidential client")
		}
		return GrantRecord{ClientID: id, Principal: "client:" + id, Scope: mcpScope, Resource: s.resource}, nil
	default:
		return GrantRecord{}, invalid
	}
}

func (s *Server) validGrant(g GrantRecord, id string) bool {
	now := time.Now().Unix()
	if g.MaxExpires > 0 && g.MaxExpires <= now {
		return false
	}
	return g.ClientID == id && g.Resource == s.resource && g.Scope == mcpScope &&
		g.Principal != "" && g.Expires > now
}

func (data *OAuthState) recordRotatedRefresh(key string, rec RotatedRefreshRecord) {
	if data.RotatedRefresh == nil {
		data.RotatedRefresh = make(map[string]RotatedRefreshRecord)
	}
	for len(data.RotatedRefresh) >= maxRotatedRefresh {
		var victim string
		var victimExp int64
		for k, v := range data.RotatedRefresh {
			if victim == "" || v.Expires < victimExp || (v.Expires == victimExp && k < victim) {
				victim = k
				victimExp = v.Expires
			}
		}
		if victim == "" {
			break
		}
		delete(data.RotatedRefresh, victim)
	}
	data.RotatedRefresh[key] = rec
}

func (data *OAuthState) issue(g GrantRecord, refresh string, rotate bool) (TokenResponse, error) {
	limit := maxUnlinkedAccess
	var refreshKey string
	if refresh != "" {
		refreshKey = oauth.SHA256Hex(refresh)
		if g.Family == "" {
			g.Family = refreshKey
		}
		if _, exists := data.Refresh[refreshKey]; !exists && len(data.Refresh) >= MaxActiveLinks {
			return TokenResponse{}, oauth.Capacity("OAuth link capacity reached")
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
		return TokenResponse{}, oauth.Capacity("Active access token capacity reached")
	}

	now := time.Now().Unix()
	result := TokenResponse{Access: oauth.RandomToken(32), Refresh: refresh, Type: "Bearer", Expires: accessTTL, Scope: g.Scope}
	if refresh != "" {
		refreshGrant := g
		if rotate {
			if refreshGrant.MaxExpires == 0 {
				refreshGrant.MaxExpires = now + PublicRefreshMaxLifetime
			}
			refreshGrant.Expires = min(now+RefreshTTL, refreshGrant.MaxExpires)
			g.MaxExpires = refreshGrant.MaxExpires
		} else {
			// Google Persistent Linking keeps one refresh token for the lifetime of the grant.
			refreshGrant.Expires = max(data.Refresh[refreshKey].Expires, now+RefreshTTL)
		}
		data.Refresh[refreshKey] = refreshGrant
	}
	accessGrant := g
	accessGrant.Expires = now + accessTTL
	data.Access[oauth.SHA256Hex(result.Access)] = accessGrant
	data.markApproved(g.ClientID, now)
	return result, nil
}

func (data *OAuthState) revokeFamily(family string) {
	if family == "" {
		return
	}
	delete(data.Refresh, family)
	for k, g := range data.Refresh {
		if g.Family == family {
			delete(data.Refresh, k)
		}
	}
	for access, g := range data.Access {
		if g.Family == family {
			delete(data.Access, access)
		}
	}
	for k, rotated := range data.RotatedRefresh {
		if rotated.Family == family {
			delete(data.RotatedRefresh, k)
		}
	}
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	params, err := oauth.ReadForm(w, r, oauth.MaxOAuthBody)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	token := params.Get("token")
	if token == "" {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_request", "Token is required"))
		return
	}
	key := oauth.SHA256Hex(token)
	err = s.store.update(r.Context(), func(data *OAuthState) error {
		id, _, err := s.authenticateClient(r, params, *data, key)
		if err != nil {
			return err
		}
		if access, ok := data.Access[key]; ok && access.ClientID == id {
			delete(data.Access, key)
			data.revokeFamily(access.Family)
		} else if refresh, ok := data.Refresh[key]; ok && refresh.ClientID == id {
			family := refresh.Family
			if family == "" {
				family = key
			}
			data.revokeFamily(family)
		} else if rotated, ok := data.RotatedRefresh[key]; ok && rotated.ClientID == id {
			data.revokeFamily(rotated.Family)
		} else {
			return confirmState
		}
		// Pruning may remove the registration after this grant is revoked.
		until := time.Now().Unix() + RevocationRetryTTL
		if c, ok := data.Clients[id]; ok && c.InactiveAfter < until {
			if data.RevocationRetries == nil {
				data.RevocationRetries = make(map[string]RevocationRetry)
			}
			data.RevocationRetries[id] = RevocationRetry{
				AuthMethod: c.AuthMethod, SecretHash: c.SecretHash, TokenDigest: key, Until: until,
			}
		}
		return nil
	})
	if err != nil {
		if oauth.IsUncertainDurability(err) {
			w.Header().Set("Retry-After", "1")
			err = oauth.Capacity("Revocation durability could not be confirmed. Retry revocation.")
		}
		oauth.WriteProblem(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
