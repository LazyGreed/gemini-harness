package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

const (
	maxSSEClients       = 16
	maxRequestBodyBytes = 64 << 10 // 64 KiB
)

// ServerOptions configures the Team Board UI HTTP server.
type ServerOptions struct {
	Host             string
	AllowNonLoopback bool
	AuthToken        string
}

// Server serves the dedicated Team Board dashboard UI, JSON endpoints, and SSE stream.
type Server struct {
	host             string
	allowNonLoopback bool
	requireAuth      bool
	authTokenHash    [32]byte
	token            string
	provider         Provider
	poster           PostActions
	operator         OperatorActions
	sseClients       atomic.Int32
}

// NewServer constructs a UIServer backed by provider.
func NewServer(provider Provider, opts ServerOptions) (*Server, error) {
	if provider == nil {
		return nil, errors.New("teamboard ui: provider is required")
	}
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		return nil, errors.New("teamboard ui: host is required")
	}
	authToken := strings.TrimSpace(opts.AuthToken)
	if opts.AllowNonLoopback && authToken == "" {
		return nil, errors.New("teamboard ui: AuthToken is required when AllowNonLoopback is enabled")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate csrf token: %w", err)
	}
	var poster PostActions
	if v, ok := provider.(PostActions); ok {
		poster = v
	}
	var op OperatorActions
	if v, ok := provider.(OperatorActions); ok {
		op = v
	}
	s := &Server{
		host:             host,
		allowNonLoopback: opts.AllowNonLoopback,
		token:            hex.EncodeToString(raw),
		provider:         provider,
		poster:           poster,
		operator:         op,
	}
	if authToken != "" {
		s.requireAuth = true
		s.authTokenHash = sha256.Sum256([]byte(authToken))
	}
	return s, nil
}

// NewLocalServer creates a local operator UIServer backed by mgr.
func NewLocalServer(mgr *teamboard.Manager, opts ServerOptions) (*Server, error) {
	prov, err := NewLocalProvider(mgr)
	if err != nil {
		return nil, err
	}
	return NewServer(prov, opts)
}

// NewRemoteServer creates a read-only remote viewer UIServer backed by store.
func NewRemoteServer(store *teamboard.ProfileStore, remoteOpts RemoteOptions, opts ServerOptions) (*Server, error) {
	prov, err := NewRemoteProvider(store, remoteOpts)
	if err != nil {
		return nil, err
	}
	return NewServer(prov, opts)
}

// Token returns the per-instance CSRF token required by UI POST endpoints.
func (s *Server) Token() string {
	return s.token
}

// IsLoopbackAddr reports whether addr (host:port) binds to a loopback IP or localhost.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ServeHTTP enforces loopback/same-origin/CSRF checks and routes Team Board UI endpoints.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")

	if !s.allowNonLoopback {
		peer, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(peer).IsLoopback() || r.Host != s.host || hasForwardingHeaders(r.Header) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}

	if s.requireAuth && r.URL.Path != "/healthz" {
		if !s.isAuthorized(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Team Board UI", charset="UTF-8"`)
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			} else {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
			}
			return
		}
	}

	origins := r.Header.Values("Origin")
	sameOrigin := len(origins) == 1 && (origins[0] == "http://"+s.host || (s.allowNonLoopback && origins[0] == "https://"+s.host))
	if len(origins) != 0 && !sameOrigin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	switch r.URL.Path {
	case "/":
		if requireMethod(w, r, http.MethodGet) {
			s.handleIndex(w)
		}
	case "/styles.css":
		if requireMethod(w, r, http.MethodGet) {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write(uiCSS)
		}
	case "/app.js":
		if requireMethod(w, r, http.MethodGet) {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write(uiJS)
		}
	case "/healthz":
		if requireMethod(w, r, http.MethodGet) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"service": "teamboard-ui",
				"mode":    s.provider.Mode(),
			})
		}
	case "/api/meta":
		if requireMethod(w, r, http.MethodGet) {
			s.handleMeta(w)
		}
	case "/api/board":
		if requireMethod(w, r, http.MethodGet) {
			s.handleBoard(w, r)
		}
	case "/api/events":
		if requireMethod(w, r, http.MethodGet) {
			s.handleEvents(w, r)
		}
	case "/api/post":
		s.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if s.poster == nil {
				return http.StatusForbidden, map[string]any{"ok": false, "error": "posting is disabled"}
			}
			var replyTo int64
			switch v := body["reply_to"].(type) {
			case float64:
				replyTo = int64(v)
			case json.Number:
				if n, err := v.Int64(); err == nil {
					replyTo = n
				}
			}
			req := PostRequest{
				Profile: strField(body, "profile"),
				Board:   strField(body, "board"),
				Handle:  strField(body, "handle"),
				Body:    strField(body, "body"),
				Kind:    strField(body, "kind"),
				To:      strField(body, "to"),
				ReplyTo: replyTo,
			}
			msg, err := s.poster.Post(ctx, req)
			if err != nil {
				return mapStatus(err), map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "message": msg}
		})
	case "/api/revoke-claim":
		s.handleOperatorPost(w, r, sameOrigin, func(body map[string]any) (int, any) {
			board, _ := body["board"].(string)
			scope, _ := body["scope"].(string)
			if err := s.operator.RevokeClaim(board, scope); err != nil {
				return mapStatus(err), map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "board": board, "scope": scope}
		})
	case "/api/revoke-member":
		s.handleOperatorPost(w, r, sameOrigin, func(body map[string]any) (int, any) {
			board, _ := body["board"].(string)
			target, _ := body["target"].(string)
			if err := s.operator.RevokeMember(board, target); err != nil {
				return mapStatus(err), map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "board": board, "target": target}
		})
	case "/api/member/add":
		s.handleOperatorPost(w, r, sameOrigin, func(body map[string]any) (int, any) {
			board, _ := body["board"].(string)
			principal, _ := body["principal"].(string)
			label, _ := body["label"].(string)
			mem, rawTok, err := s.operator.AddMember(board, principal, label)
			if err != nil {
				return mapStatus(err), map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{
				"ok":        true,
				"board":     mem.Board,
				"principal": mem.Principal,
				"label":     mem.Label,
				"token":     rawTok,
			}
		})
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) isAuthorized(r *http.Request) bool {
	if !s.requireAuth {
		return true
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			if tok := strings.TrimSpace(parts[1]); tok != "" {
				sum := sha256.Sum256([]byte(tok))
				if subtle.ConstantTimeCompare(sum[:], s.authTokenHash[:]) == 1 {
					return true
				}
			}
		}
	}
	if user, pass, ok := r.BasicAuth(); ok {
		cand := strings.TrimSpace(pass)
		if cand == "" {
			cand = strings.TrimSpace(user)
		}
		if cand != "" {
			sum := sha256.Sum256([]byte(cand))
			if subtle.ConstantTimeCompare(sum[:], s.authTokenHash[:]) == 1 {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleIndex(w http.ResponseWriter) {
	var out bytes.Buffer
	if err := uiPage.Execute(&out, map[string]string{"Token": s.token}); err != nil {
		http.Error(w, "UI unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(out.Bytes())
}

func (s *Server) handleMeta(w http.ResponseWriter) {
	hasOp := s.operator != nil
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"mode":            s.provider.Mode(),
		"default_profile": s.provider.DefaultProfile(),
		"default_board":   s.provider.DefaultBoard(),
		"profiles":        s.provider.Profiles(),
		"capabilities": Capabilities{
			Post:         s.poster != nil,
			RevokeClaim:  hasOp,
			RevokeMember: hasOp,
			AddMember:    hasOp,
		},
	})
}

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	view, err := s.provider.Snapshot(ctx, q.Get("profile"), q.Get("board"))
	if err != nil {
		writeJSON(w, mapStatus(err), map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}
	if s.sseClients.Add(1) > maxSSEClients {
		s.sseClients.Add(-1)
		http.Error(w, "Too many event streams", http.StatusTooManyRequests)
		return
	}
	defer s.sseClients.Add(-1)

	q := r.URL.Query()
	updates, unsub := s.provider.Subscribe(r.Context(), q.Get("profile"), q.Get("board"))
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(kind string) bool {
		payload, _ := json.Marshal(map[string]any{
			"ts":   time.Now().UTC().Format(time.RFC3339),
			"kind": kind,
		})
		if _, err := fmt.Fprintf(w, "event: update\ndata: %s\n\n", payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !send("connected") {
		return
	}

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case _, open := <-updates:
			if !open {
				return
			}
			if !send("change") {
				return
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleJSONPost(w http.ResponseWriter, r *http.Request, sameOrigin bool, fn func(context.Context, map[string]any) (int, any)) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if !sameOrigin {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "same-origin Origin header required"})
		return
	}
	csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if subtle.ConstantTimeCompare([]byte(csrf), []byte(s.token)) != 1 {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "invalid CSRF token"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer func() { _ = r.Body.Close() }()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	if body == nil {
		body = map[string]any{}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	status, payload := fn(ctx, body)
	writeJSON(w, status, payload)
}

func (s *Server) handleOperatorPost(w http.ResponseWriter, r *http.Request, sameOrigin bool, fn func(map[string]any) (int, any)) {
	s.handleJSONPost(w, r, sameOrigin, func(_ context.Context, body map[string]any) (int, any) {
		if s.operator == nil {
			return http.StatusForbidden, map[string]any{"ok": false, "error": "operator mutations are disabled in remote viewer mode"}
		}
		return fn(body)
	})
}

func strField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

func hasForwardingHeaders(headers http.Header) bool {
	for name := range headers {
		lower := strings.ToLower(name)
		if lower == "forwarded" || lower == "via" || lower == "cf-connecting-ip" || strings.HasPrefix(lower, "x-forwarded-") {
			return true
		}
	}
	return false
}

func mapStatus(err error) int {
	switch {
	case errors.Is(err, teamboard.ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, teamboard.ErrRevoked), errors.Is(err, teamboard.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, teamboard.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, teamboard.ErrInvalidArgument):
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		body = []byte(`{"ok":false,"error":"internal JSON encoding error"}`)
		status = http.StatusInternalServerError
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

var uiPage = template.Must(template.New("teamboard-ui").Parse(uiHTML))
