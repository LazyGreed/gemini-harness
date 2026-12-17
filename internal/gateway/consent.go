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

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	rateLimitWindow    = 300
	MaxConsentFailures = 10
	MaxConsentAttempts = 120
	GlobalConsentLimit = "global"
	consentPolicy      = "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
)

const consentStyles = `
:root {
  color-scheme: light dark;
  font-family: system-ui, sans-serif;
  --canvas: #f6f4ee;
  --panel: #fffefa;
  --ink: #202822;
  --secondary: #4a564d;
  --line: #d7dcd3;
  --control-line: #747f74;
  --primary: #235840;
  --primary-hover: #194c36;
  --primary-active: #143c2b;
  --primary-text: #fffefa;
  --neutral-hover: #eef0e8;
  --neutral-active: #e2e7dc;
  --error: #8d2d28;
}
@media (prefers-color-scheme: dark) {
  :root {
    --canvas: #181c18;
    --panel: #212722;
    --ink: #eef1e9;
    --secondary: #bdc9bd;
    --line: #3a463e;
    --control-line: #78897b;
    --primary: #9bd4b3;
    --primary-hover: #b3e5c7;
    --primary-active: #87c6a2;
    --primary-text: #14251c;
    --neutral-hover: #303a32;
    --neutral-active: #3b473d;
    --error: #f2a6a0;
  }
}
*, *::before, *::after { box-sizing: border-box; }
body {
  margin: 0;
  color: var(--ink);
  background: var(--canvas);
  line-height: 1.5;
}
.masthead {
  padding-inline: 1rem;
  border-block-end: 1px solid var(--line);
}
.brand {
  max-inline-size: 38rem;
  margin: 0 auto;
  padding-block: .9rem;
  font-weight: 700;
  letter-spacing: -.02em;
}
main {
  max-inline-size: 38rem;
  margin: clamp(1.25rem, 5vw, 3rem) auto;
  inline-size: calc(100% - 2rem);
  padding: clamp(1.125rem, 4vw, 2rem);
  border: 1px solid var(--line);
  border-radius: .75rem;
  background: var(--panel);
}
h1 {
  margin: 0;
  font-size: clamp(1.5rem, 4vw, 2rem);
  line-height: 1.2;
  letter-spacing: -.035em;
}
.intro { margin: .5rem 0 0; color: var(--secondary); }
.review { margin: 1.5rem 0; border-block: 1px solid var(--line); }
.review > div { display: grid; gap: .125rem; padding-block: .625rem; }
.review > div + div { border-block-start: 1px solid var(--line); }
dt, .client-id, .help { color: var(--secondary); font-size: .875rem; }
dt { font-weight: 600; }
dd { margin: 0; overflow-wrap: anywhere; }
.client-id { display: block; }
code { font: .875rem ui-monospace, monospace; }
label { display: block; margin-block-end: .375rem; font-weight: 650; }
#passphrase, button {
  min-block-size: 3rem;
  padding: .625rem .875rem;
  border: 1px solid var(--control-line);
  border-radius: .375rem;
  background: var(--panel);
  color: var(--ink);
  font: inherit;
}
#passphrase { inline-size: 100%; }
#passphrase[aria-invalid="true"] { border-color: var(--error); }
.help, .error { margin: .375rem 0 0; }
.error { color: var(--error); font-weight: 600; }
.actions { display: flex; flex-wrap: wrap; gap: .625rem; margin-block-start: 1.25rem; }
button { flex: 1; cursor: pointer; font-weight: 650; }
button:hover { background: var(--neutral-hover); }
button:active { background: var(--neutral-active); }
.approve { border-color: var(--primary); background: var(--primary); color: var(--primary-text); }
.approve:hover { border-color: var(--primary-hover); background: var(--primary-hover); }
.approve:active { border-color: var(--primary-active); background: var(--primary-active); }
:focus-visible { outline: 3px solid var(--primary); outline-offset: 3px; }
@media (min-width: 34rem) {
  .review > div { grid-template-columns: 7rem minmax(0, 1fr); gap: 1rem; }
  .actions { justify-content: flex-end; }
  button { flex: none; min-inline-size: 5.75rem; }
}
`

var consentStyleDirective = func() string {
	digest := sha256.Sum256([]byte(consentStyles))
	return "; style-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
}()

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>Authorize Gemini connection</title>
<style>` + consentStyles + `</style>
</head>
<body>
<header class="masthead"><p class="brand">Gemini Harness</p></header>
<main>
<h1>Authorize Gemini connection</h1>
<p class="intro">An app is requesting MCP access to this workspace.</p>
<dl class="review">
<div>
<dt>Registered app</dt>
<dd>{{if .ClientName}}<strong><bdi>{{.ClientName}}</bdi></strong>
<bdi class="client-id">{{.ClientID}}</bdi>{{else}}<strong><bdi>{{.ClientID}}</bdi></strong>{{end}}</dd>
</div>
<div>
<dt>Callback URL</dt>
<dd><code dir="ltr">{{.Callback}}</code></dd>
</div>
<div>
<dt>Scope</dt>
<dd><code>{{.Scope}}</code></dd>
</div>
</dl>
<form method="post" action="/oauth/consent">
<input type="hidden" name="req" value="{{.Request}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label for="passphrase">Operator passphrase</label>
<input id="passphrase" type="password" name="passphrase" autocomplete="current-password" required
  {{if .Error}}aria-invalid="true" aria-describedby="passphrase-error passphrase-help" autofocus{{else}}aria-invalid="false" aria-describedby="passphrase-help"{{end}}>
{{if .Error}}<p id="passphrase-error" class="error">{{.Error}}</p>{{end}}
<p id="passphrase-help" class="help">Required to approve.</p>
<div class="actions">
<button type="submit" name="decision" value="approve" class="approve">Approve</button>
<button type="submit" name="decision" value="deny" formnovalidate>Deny</button>
</div>
</form>
</main>
</body>
</html>`))

var (
	consentExpired = oauth.BadRequest("invalid_request", "Authorization request expired or not found")
	consentLimited = oauth.Problem{Status: http.StatusTooManyRequests, Code: "access_denied", Description: "Too many failed attempts. Try again later."}
)

func (s *Server) csrfToken(request string) string {
	mac := hmac.New(sha256.New, []byte(s.creds.ConsentKey))
	_, _ = mac.Write([]byte(request))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func consentCookieName(request string) string {
	return "gemini_consent_" + oauth.SHA256Hex(request)[:24]
}

func (s *Server) consentCookie(w http.ResponseWriter, request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: consentCookieName(request), Value: token, Path: "/oauth/consent", MaxAge: maxAge,
		HttpOnly: true, Secure: strings.HasPrefix(s.publicURL, "https://"), SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", consentPolicy)
	if r.Method == http.MethodGet {
		s.showConsent(w, r)
		return
	}
	params, err := oauth.ReadForm(w, r, oauth.MaxOAuthBody)
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	request := params.Get("req")
	if !oauth.ValidRandomToken(request, 32) {
		oauth.WriteProblem(w, consentExpired)
		return
	}
	csrf := s.csrfToken(request)
	cookies := r.CookiesNamed(consentCookieName(request))
	if len(cookies) != 1 || !oauth.SameSecret(cookies[0].Value, csrf) || !oauth.SameSecret(params.Get("csrf"), csrf) {
		http.Error(w, "Invalid CSRF token", http.StatusForbidden)
		return
	}
	decision := params.Get("decision")
	if decision == "" {
		decision = "approve"
	}
	if decision != "approve" && decision != "deny" {
		oauth.WriteProblem(w, oauth.BadRequest("invalid_request", "Unknown consent decision"))
		return
	}
	key := oauth.SHA256Hex(request)
	ip := s.RequestIP(r)
	if decision == "approve" {
		pending, c, err := s.reserveConsentAttempt(r, key, ip)
		if err != nil && !oauth.IsUncertainDurability(err) {
			if errors.Is(err, consentLimited) {
				w.Header().Set("Retry-After", "300")
			}
			oauth.WriteProblem(w, err)
			return
		}
		if !s.creds.verifyPassphrase(params.Get("passphrase")) {
			RenderConsent(w, http.StatusUnauthorized, request, csrf, pending, c, "Invalid operator passphrase.")
			return
		}
	}
	var redirect string
	err = s.store.update(r.Context(), func(data *OAuthState) error {
		p := data.Pending[key]
		c, registered := s.lookupClient(*data, p.ClientID)
		if !registered || !s.validGrant(p.GrantRecord, p.ClientID) || !c.allowsRedirect(p.Redirect) {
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
				return oauth.Capacity("Authorization code capacity reached")
			}
			delete(data.Limits, ip)
			code := oauth.RandomToken(32)
			now := time.Now().Unix()
			p.Expires = now + codeTTL
			data.Codes[oauth.SHA256Hex(code)] = p.CodeGrantRecord
			data.markApproved(p.ClientID, now)
			query.Set("code", code)
		}
		u.RawQuery = query.Encode()
		redirect = u.String()
		return nil
	})
	if err != nil && !oauth.IsUncertainDurability(err) {
		oauth.WriteProblem(w, err)
		return
	}
	s.consentCookie(w, request, "", -1)
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *Server) showConsent(w http.ResponseWriter, r *http.Request) {
	request := r.URL.Query().Get("req")
	if !oauth.ValidRandomToken(request, 32) {
		oauth.WriteProblem(w, consentExpired)
		return
	}
	data, err := s.store.load()
	if err != nil {
		oauth.WriteProblem(w, err)
		return
	}
	p := data.Pending[oauth.SHA256Hex(request)]
	c, ok := s.lookupClient(data, p.ClientID)
	if !ok || !s.validGrant(p.GrantRecord, p.ClientID) || !c.allowsRedirect(p.Redirect) {
		oauth.WriteProblem(w, consentExpired)
		return
	}
	csrf := s.csrfToken(request)
	s.consentCookie(w, request, csrf, ConsentTTL)
	RenderConsent(w, http.StatusOK, request, csrf, p, c, "")
}

func (s *Server) reserveConsentAttempt(r *http.Request, key, ip string) (ConsentGrantRecord, ClientRecord, error) {
	var pending ConsentGrantRecord
	var c ClientRecord
	err := s.store.update(r.Context(), func(data *OAuthState) error {
		pending = data.Pending[key]
		var ok bool
		c, ok = s.lookupClient(*data, pending.ClientID)
		if !ok || !s.validGrant(pending.GrantRecord, pending.ClientID) || !c.allowsRedirect(pending.Redirect) {
			return consentExpired
		}
		now := time.Now().Unix()
		global := data.Limits[GlobalConsentLimit]
		peer := data.Limits[ip]
		if global.Count >= MaxConsentAttempts || peer.Count >= MaxConsentFailures {
			return consentLimited
		}
		data.Limits[GlobalConsentLimit] = global.Next(now, rateLimitWindow)
		data.Limits[ip] = peer.Next(now, rateLimitWindow)
		return nil
	})
	return pending, c, err
}

// RenderConsent renders the OAuth operator consent HTML page with validated form-action CSP.
func RenderConsent(w http.ResponseWriter, status int, request, csrf string, p ConsentGrantRecord, c ClientRecord, message string) {
	policy := consentPolicy
	if oauth.IsTrustedRedirectURI(p.Redirect, true, false) {
		if callback, err := url.Parse(p.Redirect); err == nil && callback.Scheme != "" && callback.Host != "" {
			if origin, ok := oauth.ParseOrigin(strings.ToLower(callback.Scheme) + "://" + strings.ToLower(callback.Host)); ok {
				// Chromium applies form-action to the callback reached after the form POST redirects.
				policy += " " + origin.String()
			}
		}
	}
	// Browsers send Origin: null on form POSTs from a no-referrer document.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Security-Policy", policy+consentStyleDirective)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = consentPage.Execute(w, struct {
		Request, CSRF, ClientName, ClientID, Callback, Scope, Error string
	}{
		Request: request, CSRF: csrf,
		ClientName: c.Name, ClientID: p.ClientID, Callback: p.Redirect, Scope: p.Scope,
		Error: message,
	})
}

// RequestIP extracts the peer IP address, honoring Cloudflare visitor headers when TrustCloudflare is enabled.
func (s *Server) RequestIP(r *http.Request) string {
	peer := oauth.RequestPeer(r)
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
