package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	rateLimitWindow    = 300
	maxConsentFailures = 10
	maxConsentAttempts = 120
	globalConsentLimit = "global"
)

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Authorize Gemini connection</title></head>
<body><main>
<h1>Authorize Gemini connection</h1>
<p>{{.Client}} requests MCP access to this workspace.</p>
<p>Callback <code>{{.Host}}</code></p>
<p>Scope <code>mcp</code></p>
{{if .Error}}<p role="alert">{{.Error}}</p>{{end}}
<form method="post" action="/oauth/consent">
<input type="hidden" name="req" value="{{.Request}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Operator passphrase <input type="password" name="passphrase" autocomplete="current-password" required></label>
<button type="submit" name="decision" value="approve">Approve</button>
<button type="submit" name="decision" value="deny" formnovalidate>Deny</button>
</form>
</main></body></html>`))

var (
	consentExpired = oauthBad("invalid_request", "Authorization request expired or not found")
	consentLimited = oauthProblem{http.StatusTooManyRequests, "access_denied", "Too many failed attempts. Try again later."}
)

func (s *Server) csrfToken(request string) string {
	mac := hmac.New(sha256.New, []byte(s.creds.ConsentKey))
	_, _ = mac.Write([]byte(request))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func consentCookieName(request string) string { return "gemini_consent_" + sha256Hex(request)[:24] }

func (s *Server) consentCookie(w http.ResponseWriter, request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: consentCookieName(request), Value: token, Path: "/oauth/consent", MaxAge: maxAge,
		HttpOnly: true, Secure: strings.HasPrefix(s.publicURL, "https://"), SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	if r.Method == http.MethodGet {
		s.showConsent(w, r)
		return
	}
	params, err := oauthForm(w, r)
	if err != nil {
		writeOAuthProblem(w, err)
		return
	}
	request := params.Get("req")
	if !validRandomToken(request, 32) {
		writeOAuthProblem(w, consentExpired)
		return
	}
	csrf := s.csrfToken(request)
	cookies := r.CookiesNamed(consentCookieName(request))
	if len(cookies) != 1 || !sameSecret(cookies[0].Value, csrf) || !sameSecret(params.Get("csrf"), csrf) {
		http.Error(w, "Invalid CSRF token", http.StatusForbidden)
		return
	}
	decision := params.Get("decision")
	if decision == "" {
		decision = "approve"
	}
	if decision != "approve" && decision != "deny" {
		writeOAuthProblem(w, oauthBad("invalid_request", "Unknown consent decision"))
		return
	}
	key := sha256Hex(request)
	ip := s.requestIP(r)
	if decision == "approve" {
		pending, c, err := s.reserveConsentAttempt(r, key, ip)
		if err != nil && !uncertainDurability(err) {
			if errors.Is(err, consentLimited) {
				w.Header().Set("Retry-After", "300")
			}
			writeOAuthProblem(w, err)
			return
		}
		if !s.creds.verifyPassphrase(params.Get("passphrase")) {
			renderConsent(w, http.StatusUnauthorized, request, csrf, pending, c, "Invalid operator passphrase.")
			return
		}
	}
	var redirect string
	err = s.store.update(r.Context(), func(data *state) error {
		p := data.Pending[key]
		c, registered := s.lookupClient(*data, p.ClientID)
		if !registered || !s.validGrant(p.grant, p.ClientID) || !c.allowsRedirect(p.Redirect) {
			return consentExpired
		}
		u, _ := url.Parse(p.Redirect)
		delete(data.Pending, key)
		query := u.Query()
		for _, name := range []string{"code", "error", "error_description", "error_uri", "state"} {
			query.Del(name)
		}
		if p.State != "" {
			query.Set("state", p.State)
		}
		if decision == "deny" {
			query.Set("error", "access_denied")
			query.Set("error_description", "Authorization request denied by operator")
		} else {
			if len(data.Codes) >= maxActiveCodes {
				return oauthCapacity("Authorization code capacity reached")
			}
			delete(data.Limits, ip)
			code := randomToken(32)
			now := time.Now().Unix()
			p.Expires = now + codeTTL
			data.Codes[sha256Hex(code)] = p.codeGrant
			data.markApproved(p.ClientID, now)
			query.Set("code", code)
		}
		u.RawQuery = query.Encode()
		redirect = u.String()
		return nil
	})
	if err != nil && !uncertainDurability(err) {
		writeOAuthProblem(w, err)
		return
	}
	s.consentCookie(w, request, "", -1)
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *Server) showConsent(w http.ResponseWriter, r *http.Request) {
	request := r.URL.Query().Get("req")
	if !validRandomToken(request, 32) {
		writeOAuthProblem(w, consentExpired)
		return
	}
	data, err := s.store.load()
	if err != nil {
		writeOAuthProblem(w, err)
		return
	}
	p := data.Pending[sha256Hex(request)]
	c, ok := s.lookupClient(data, p.ClientID)
	if !ok || !s.validGrant(p.grant, p.ClientID) || !c.allowsRedirect(p.Redirect) {
		writeOAuthProblem(w, consentExpired)
		return
	}
	csrf := s.csrfToken(request)
	s.consentCookie(w, request, csrf, consentTTL)
	renderConsent(w, http.StatusOK, request, csrf, p, c, "")
}

func (s *Server) reserveConsentAttempt(r *http.Request, key, ip string) (consentGrant, client, error) {
	var pending consentGrant
	var c client
	err := s.store.update(r.Context(), func(data *state) error {
		pending = data.Pending[key]
		var ok bool
		c, ok = s.lookupClient(*data, pending.ClientID)
		if !ok || !s.validGrant(pending.grant, pending.ClientID) || !c.allowsRedirect(pending.Redirect) {
			return consentExpired
		}
		now := time.Now().Unix()
		global := data.Limits[globalConsentLimit]
		peer := data.Limits[ip]
		if global.Count >= maxConsentAttempts || peer.Count >= maxConsentFailures {
			return consentLimited
		}
		data.Limits[globalConsentLimit] = global.next(now, rateLimitWindow)
		data.Limits[ip] = peer.next(now, rateLimitWindow)
		return nil
	})
	return pending, c, err
}

func renderConsent(w http.ResponseWriter, status int, request, csrf string, p consentGrant, c client, message string) {
	u, _ := url.Parse(p.Redirect)
	label := p.ClientID
	if c.Name != "" {
		label = c.Name + " (" + label + ")"
	}
	// Browsers send Origin: null on form POSTs from a no-referrer document.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = consentPage.Execute(w, struct{ Request, CSRF, Client, Host, Error string }{request, csrf, label, u.Host, message})
}

func (s *Server) requestIP(r *http.Request) string {
	peer := requestPeer(r)
	if s.cfg.TrustCloudflare && peer.IsLoopback() && strings.EqualFold(r.Host, s.authority) {
		if visitor := cloudflareVisitor(r.Header); visitor.IsValid() {
			return visitor.String()
		}
	}
	if !peer.IsValid() {
		return "unknown"
	}
	return peer.String()
}

func cloudflareVisitor(header http.Header) netip.Addr {
	proto := header.Values("X-Forwarded-Proto")
	ray := header.Values("CF-Ray")
	connecting := header.Values("CF-Connecting-IP")
	if len(proto) != 1 || proto[0] != "https" || len(ray) != 1 || len(connecting) != 1 {
		return netip.Addr{}
	}
	id, pop, ok := strings.Cut(ray[0], "-")
	if !ok || len(id) != 16 || len(pop) != 3 || strings.IndexFunc(pop, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
		return netip.Addr{}
	}
	if _, err := hex.DecodeString(id); err != nil {
		return netip.Addr{}
	}
	visitor, err := netip.ParseAddr(connecting[0])
	visitor = visitor.Unmap()
	if err != nil || visitor.Zone() != "" || !visitor.IsGlobalUnicast() || visitor.IsPrivate() {
		return netip.Addr{}
	}
	return visitor
}

func verifyPKCE(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, r := range verifier {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	digest := sha256.Sum256([]byte(verifier))
	return sameSecret(base64.RawURLEncoding.EncodeToString(digest[:]), challenge)
}
