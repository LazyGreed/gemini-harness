package hub

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

// HubUserStatus summarizes one allowed user for the admin dashboard.
type HubUserStatus struct {
	Username    string `json:"username"`
	Active      bool   `json:"active"`
	LastActive  string `json:"last_active,omitempty"`
	OAuthGrants int    `json:"oauth_grants"`
}

func (s *Server) authenticateDashboard(r *http.Request) (configured bool, ok bool) {
	s.mu.Lock()
	wantHash := s.dashboardTokenHash
	s.mu.Unlock()
	if len(wantHash) == 0 {
		return false, false
	}
	var candidate string
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if bearer, isBearer := strings.CutPrefix(authz, "Bearer "); isBearer {
		candidate = strings.TrimSpace(bearer)
	} else if _, pass, isBasic := r.BasicAuth(); isBasic {
		candidate = strings.TrimSpace(pass)
	}
	if candidate == "" {
		return true, false
	}
	sum := sha256.Sum256([]byte(candidate))
	return true, subtle.ConstantTimeCompare(wantHash, sum[:]) == 1
}

// DashboardHandler serves the loopback-only Hub Admin Control Center.
// When dashboard_token is configured, all endpoints require admin authentication
// (Bearer token or HTTP Basic password). When dashboard_token is unset, mutating
// actions (/action/reload, /action/stop) are disabled to prevent cross-user control.
func (s *Server) DashboardHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		oauth.NoStore(w)
		oauth.WriteJSON(w, http.StatusOK, s.dashboardSnapshot())
	})
	mux.HandleFunc("/action/reload", func(w http.ResponseWriter, r *http.Request) {
		if configured, ok := s.authenticateDashboard(r); !configured || !ok {
			http.Error(w, "Forbidden: admin authentication required", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, oauth.MaxOAuthBody)
		if err := r.ParseForm(); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "Payload Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if !s.dashCSRF.Verify(r, "dash:", DashboardCSRFCookieName, r.FormValue("csrf_token")) {
			http.Error(w, "Forbidden: invalid CSRF token", http.StatusForbidden)
			return
		}
		s.mu.Lock()
		path := s.configPath
		s.mu.Unlock()
		if path == "" {
			http.Error(w, "hub config path not set", http.StatusBadRequest)
			return
		}
		if err := s.ReloadConfig(path); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/action/stop", func(w http.ResponseWriter, r *http.Request) {
		if configured, ok := s.authenticateDashboard(r); !configured || !ok {
			http.Error(w, "Forbidden: admin authentication required", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, oauth.MaxOAuthBody)
		if err := r.ParseForm(); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "Payload Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if !s.dashCSRF.Verify(r, "dash:", DashboardCSRFCookieName, r.FormValue("csrf_token")) {
			http.Error(w, "Forbidden: invalid CSRF token", http.StatusForbidden)
			return
		}
		user := strings.TrimSpace(r.FormValue("username"))
		if err := s.AuthorizeUser(user); err != nil {
			http.Error(w, "Forbidden: "+err.Error(), http.StatusForbidden)
			return
		}
		if s.stopUser != nil {
			if err := s.stopUser(r.Context(), user); err != nil {
				slog.Warn("hub: dashboard stop user failed", "user", user, "error", err)
			}
		}
		s.mu.Lock()
		delete(s.proxies, user)
		delete(s.lastActive, user)
		s.mu.Unlock()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		snap := s.dashboardSnapshot()
		configured, authed := s.authenticateDashboard(r)
		canMutate := configured && authed
		var csrfTok string
		if canMutate {
			csrfTok = html.EscapeString(s.dashCSRF.Issue(w, "dash:", DashboardCSRFCookieName, "/", false))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		var rows strings.Builder
		for _, u := range snap.Users {
			status := "idle"
			if u.Active {
				status = "running"
			}
			eu := html.EscapeString(u.Username)
			actionCell := `<span style="color:var(--muted)">read-only</span>`
			if canMutate {
				actionCell = fmt.Sprintf(
					`<form method="POST" action="/action/stop" style="margin:0"><input type="hidden" name="csrf_token" value="%s"><input type="hidden" name="username" value="%s"><button type="submit">Stop</button></form>`,
					csrfTok, eu,
				)
			}
			rows.WriteString(fmt.Sprintf(
				`<tr><td>%s</td><td>%s</td><td>%s</td><td>%d</td><td>%s</td></tr>`,
				eu, status, html.EscapeString(u.LastActive), u.OAuthGrants, actionCell,
			))
		}
		reloadBar := `<span style="color:var(--muted)">Mutations disabled (set dashboard_token)</span>`
		if canMutate {
			reloadBar = fmt.Sprintf(`<form method="POST" action="/action/reload"><input type="hidden" name="csrf_token" value="%s"><button type="submit">Reload hub.toml</button></form>`, csrfTok)
		}
		fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Gemini Harness Hub — Admin</title>
<style>
:root{--bg:#F5F6F3;--surface:#FFFFFF;--subtle:#EDF0EC;--ink:#18221D;--muted:#59665E;--line:#DCE2DB;--accent:#246447;--link:#1D5C42;color-scheme:light}
@media (prefers-color-scheme:dark){:root{--bg:#0F1412;--surface:#161D1A;--subtle:#1E2723;--ink:#E8F0EB;--muted:#9AA9A0;--line:#28352F;--accent:#38B07B;--link:#58D19A;color-scheme:dark}}
:root:has(#theme-light:checked){--bg:#F5F6F3;--surface:#FFFFFF;--subtle:#EDF0EC;--ink:#18221D;--muted:#59665E;--line:#DCE2DB;--accent:#246447;--link:#1D5C42;color-scheme:light}
:root:has(#theme-dark:checked){--bg:#0F1412;--surface:#161D1A;--subtle:#1E2723;--ink:#E8F0EB;--muted:#9AA9A0;--line:#28352F;--accent:#38B07B;--link:#58D19A;color-scheme:dark}
body{font-family:system-ui,sans-serif;max-width:820px;margin:32px auto;padding:0 16px;background:var(--bg);color:var(--ink)}
.head{display:flex;justify-content:space-between;align-items:center;gap:12px;flex-wrap:wrap}
.theme-switch{display:inline-flex;background:var(--subtle);border:1px solid var(--line);border-radius:6px;padding:2px;gap:2px}
.theme-switch input{position:absolute;opacity:0;pointer-events:none}
.theme-switch label{font-size:12px;padding:4px 9px;border-radius:4px;cursor:pointer;color:var(--muted)}
.theme-switch input:checked+label{background:var(--surface);color:var(--ink);font-weight:600}
table{width:100%%;border-collapse:collapse;margin-top:16px;background:var(--surface);border:1px solid var(--line);border-radius:8px;overflow:hidden}
th,td{padding:10px 12px;border-bottom:1px solid var(--line);text-align:left}
th{font-size:12px;text-transform:uppercase;color:var(--muted)}
button{background:var(--accent);color:#fff;border:0;border-radius:5px;padding:6px 12px;cursor:pointer;font-weight:500}
.bar{display:flex;gap:12px;align-items:center;margin-top:12px}
a{color:var(--link)}
code{background:var(--subtle);padding:2px 5px;border-radius:4px}
</style></head><body>
<div class="head"><h1>Gemini Harness Hub</h1>
<div class="theme-switch" role="group" aria-label="Color theme">
<input type="radio" name="theme" id="theme-sys" checked><label for="theme-sys">System</label>
<input type="radio" name="theme" id="theme-light"><label for="theme-light">Light</label>
<input type="radio" name="theme" id="theme-dark"><label for="theme-dark">Dark</label>
</div></div>
<p>Listen: <code>%s</code> · Socket Dir: <code>%s</code> · Idle Timeout: <code>%dm</code></p>
<div class="bar">%s
<a href="/api/status">JSON Status</a></div>
<table><thead><tr><th>User</th><th>Worker</th><th>Last Active</th><th>OAuth Grants</th><th>Action</th></tr></thead><tbody>%s</tbody></table>
</body></html>`,
			html.EscapeString(snap.Listen),
			html.EscapeString(snap.SocketDir),
			snap.IdleTimeoutMin,
			reloadBar,
			rows.String(),
		)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'")
		if !oauth.IsLoopbackRequest(r) {
			http.Error(w, "Forbidden: loopback request required", http.StatusForbidden)
			return
		}
		if configured, ok := s.authenticateDashboard(r); configured && !ok {
			oauth.NoStore(w)
			w.Header().Set("WWW-Authenticate", `Basic realm="Gemini Harness Hub Admin", charset="UTF-8"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type dashboardStatus struct {
	OK             bool            `json:"ok"`
	Listen         string          `json:"listen"`
	SocketDir      string          `json:"socket_dir"`
	IdleTimeoutMin int             `json:"idle_timeout_min"`
	Users          []HubUserStatus `json:"users"`
}

func (s *Server) dashboardSnapshot() dashboardStatus {
	s.mu.Lock()
	allow := append([]string(nil), s.cfg.AllowUsers...)
	lastCopy := make(map[string]time.Time, len(s.lastActive))
	for k, v := range s.lastActive {
		lastCopy[k] = v
	}
	idleMin := s.cfg.IdleTimeoutMin
	listen := s.cfg.Listen
	sockDir := s.cfg.SocketDir
	s.mu.Unlock()

	grantCounts := map[string]int{}
	s.oauthMu.Lock()
	for _, tok := range s.oauth.Tokens {
		if tok.Kind == "access" {
			grantCounts[tok.Username]++
		}
	}
	s.oauthMu.Unlock()

	users := make([]HubUserStatus, 0, len(allow))
	for _, u := range allow {
		_, err := os.Stat(s.SocketPath(u))
		last := ""
		if t, ok := lastCopy[u]; ok {
			last = t.UTC().Format(time.RFC3339)
		}
		users = append(users, HubUserStatus{
			Username:    u,
			Active:      err == nil,
			LastActive:  last,
			OAuthGrants: grantCounts[u],
		})
	}
	return dashboardStatus{
		OK:             true,
		Listen:         listen,
		SocketDir:      sockDir,
		IdleTimeoutMin: idleMin,
		Users:          users,
	}
}

func (s *Server) startDashboard(ctx context.Context) (*http.Server, <-chan error, error) {
	errCh := make(chan error, 1)
	addr := strings.TrimSpace(s.cfg.DashboardListen)
	if addr == "" {
		return nil, errCh, nil
	}
	if err := oauth.ValidateLoopbackListen(addr); err != nil {
		return nil, nil, fmt.Errorf("hub: %w", err)
	}
	s.mu.Lock()
	hasAdminToken := len(s.dashboardTokenHash) > 0
	s.mu.Unlock()
	if !hasAdminToken {
		return nil, nil, errors.New("hub: dashboard_token is required when dashboard_listen is set")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: listen dashboard %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           s.DashboardHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("hub: dashboard server exited unexpectedly", "addr", addr, "error", err)
			errCh <- fmt.Errorf("hub: dashboard serve %s: %w", addr, err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	return srv, errCh, nil
}
