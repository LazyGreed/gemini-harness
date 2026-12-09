package hub

import (
	"context"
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

// DashboardHandler serves the loopback-only Hub Admin Control Center.
func (s *Server) DashboardHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		oauth.NoStore(w)
		oauth.WriteJSON(w, http.StatusOK, s.dashboardSnapshot())
	})
	mux.HandleFunc("/action/reload", func(w http.ResponseWriter, r *http.Request) {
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
		if !s.csrf.Verify(r, "dash:", DashboardCSRFCookieName, r.FormValue("csrf_token")) {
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
		if !s.csrf.Verify(r, "dash:", DashboardCSRFCookieName, r.FormValue("csrf_token")) {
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
		csrfTok := html.EscapeString(s.csrf.Issue(w, "dash:", DashboardCSRFCookieName, "/", false))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		var rows strings.Builder
		for _, u := range snap.Users {
			status := "idle"
			if u.Active {
				status = "running"
			}
			eu := html.EscapeString(u.Username)
			rows.WriteString(fmt.Sprintf(
				`<tr><td>%s</td><td>%s</td><td>%s</td><td>%d</td><td><form method="POST" action="/action/stop" style="margin:0"><input type="hidden" name="csrf_token" value="%s"><input type="hidden" name="username" value="%s"><button type="submit">Stop</button></form></td></tr>`,
				eu, status, html.EscapeString(u.LastActive), u.OAuthGrants, csrfTok, eu,
			))
		}
		fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>Gemini Harness Hub — Admin</title>
<style>body{font-family:system-ui,sans-serif;max-width:780px;margin:32px auto;padding:0 16px;background:#0f1419;color:#e6edf3}
table{width:100%%;border-collapse:collapse;margin-top:16px}th,td{padding:8px 10px;border-bottom:1px solid #26303a;text-align:left}
button{background:#1d5c42;color:#fff;border:0;border-radius:4px;padding:6px 12px;cursor:pointer}
.bar{display:flex;gap:12px;align-items:center;margin-top:12px}</style></head><body>
<h1>Gemini Harness Hub</h1>
<p>Listen: <code>%s</code> · Socket Dir: <code>%s</code> · Idle Timeout: <code>%dm</code></p>
<div class="bar"><form method="POST" action="/action/reload"><input type="hidden" name="csrf_token" value="%s"><button type="submit">Reload hub.toml</button></form>
<a href="/api/status" style="color:#58a6ff">JSON Status</a></div>
<table><thead><tr><th>User</th><th>Worker</th><th>Last Active</th><th>OAuth Grants</th><th>Action</th></tr></thead><tbody>%s</tbody></table>
</body></html>`,
			html.EscapeString(snap.Listen),
			html.EscapeString(snap.SocketDir),
			snap.IdleTimeoutMin,
			csrfTok,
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
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: listen dashboard %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           s.DashboardHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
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
