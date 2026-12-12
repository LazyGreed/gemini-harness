package teamboard

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

const maxRequestBodyBytes = 64 << 10 // 64 KiB

// ServerConfig configures authentication for the standalone Team Board HTTPServer.
type ServerConfig struct {
	// Tokens maps raw bearer tokens to authenticated principal names.
	// Raw tokens are hashed with SHA-256 at server initialization for constant-time comparison.
	Tokens map[string]string
	// TokenHashes maps pre-computed lowercase SHA-256 hex digests to authenticated principal names.
	TokenHashes map[string]string
}

type hashedTokenEntry struct {
	hashBytes []byte
	principal string
}

// HTTPServer exposes a Manager over stdlib net/http at /healthz and /v1/teamboard/call
// with constant-time SHA-256 bearer token authentication and immediate revocation enforcement.
type HTTPServer struct {
	mgr         *Manager
	mu          sync.RWMutex
	staticEntry []hashedTokenEntry
	mux         *http.ServeMux
}

// NewHTTPServer builds an HTTPServer wrapping mgr with the given authentication configuration.
func NewHTTPServer(mgr *Manager, cfg ServerConfig) *HTTPServer {
	entries := make([]hashedTokenEntry, 0, len(cfg.Tokens)+len(cfg.TokenHashes))
	for rawTok, principal := range cfg.Tokens {
		tok := strings.TrimSpace(rawTok)
		prin := strings.TrimSpace(principal)
		if tok == "" || prin == "" {
			continue
		}
		entries = append(entries, hashedTokenEntry{
			hashBytes: []byte(HashToken(tok)),
			principal: prin,
		})
	}
	for hashHex, principal := range cfg.TokenHashes {
		h := strings.ToLower(strings.TrimSpace(hashHex))
		prin := strings.TrimSpace(principal)
		if h == "" || prin == "" {
			continue
		}
		entries = append(entries, hashedTokenEntry{
			hashBytes: []byte(h),
			principal: prin,
		})
	}

	s := &HTTPServer{
		mgr:         mgr,
		staticEntry: entries,
		mux:         http.NewServeMux(),
	}
	s.mux.HandleFunc(remoteHealthPath, s.handleHealth)
	s.mux.HandleFunc(remoteCallPath, s.handleCall)
	return s
}

// Handler returns the http.Handler for the Team Board server.
func (s *HTTPServer) Handler() http.Handler {
	return s.mux
}

// ServeHTTP implements http.Handler.
func (s *HTTPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *HTTPServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "teamboard",
	})
}

func (s *HTTPServer) handleCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	if s.mgr == nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "teamboard manager is not initialized")
		return
	}

	rawToken, ok := extractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid Authorization bearer token")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer func() { _ = r.Body.Close() }()

	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	var req callRequest
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if req.Args == nil {
		req.Args = make(map[string]any)
	}
	if strings.TrimSpace(req.Action) != "" {
		req.Args["action"] = strings.TrimSpace(req.Action)
	}
	boardName := strings.ToLower(strings.TrimSpace(argutil.Str(req.Args, "board", DefaultBoardName)))
	if boardName == "" {
		boardName = DefaultBoardName
	}

	principal, authenticated, revoked := s.authenticate(boardName, rawToken)
	if !authenticated {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid bearer token")
		return
	}
	if revoked {
		writeJSONError(w, http.StatusForbidden, "revoked", "member credentials have been revoked")
		return
	}

	for k := range req.Args {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "url", "credential_profile":
			writeJSONError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("remote routing field %q is not allowed on HTTP server calls", k))
			return
		}
	}

	res, err := s.mgr.Call(r.Context(), principal, req.IdempotencyKey, req.Args)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *HTTPServer) authenticate(boardName, rawToken string) (string, bool, bool) {
	candidate := []byte(HashToken(rawToken))

	s.mu.RLock()
	entries := s.staticEntry
	s.mu.RUnlock()

	var matchedPrincipal string
	matched := false
	for _, entry := range entries {
		if subtle.ConstantTimeCompare(candidate, entry.hashBytes) == 1 {
			matchedPrincipal = entry.principal
			matched = true
		}
	}
	if matched {
		// Check immediate revocation in Manager for this principal on the target board.
		s.mgr.mu.Lock()
		err := s.mgr.checkPrincipalAllowedLocked(boardName, matchedPrincipal)
		s.mgr.mu.Unlock()
		if err != nil {
			if errors.Is(err, ErrRevoked) {
				return matchedPrincipal, true, true
			}
			return "", false, false
		}
		return matchedPrincipal, true, false
	}

	// Fallback to board-level Member token hashes stored in Manager.
	return s.mgr.authenticateMemberToken(boardName, rawToken)
}

func extractBearerToken(header string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func writeMappedError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnauthorized):
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", err.Error())
	case errors.Is(err, ErrRevoked):
		writeJSONError(w, http.StatusForbidden, "revoked", err.Error())
	case errors.Is(err, ErrForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrInvalidArgument):
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", err.Error())
	case errors.Is(err, context.Canceled):
		writeJSONError(w, http.StatusRequestTimeout, "canceled", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusGatewayTimeout, "deadline_exceeded", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorEnvelope{
		OK:    false,
		Code:  code,
		Error: msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
