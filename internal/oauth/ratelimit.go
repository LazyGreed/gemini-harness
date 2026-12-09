package oauth

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AttemptWindow tracks a fixed-duration counter for persisted rate limits.
type AttemptWindow struct {
	Count int   `json:"count"`
	Until int64 `json:"until"`
}

// Next increments the attempt window, resetting if it has expired at now.
func (w AttemptWindow) Next(now, seconds int64) AttemptWindow {
	if w.Until <= now {
		w = AttemptWindow{Until: now + seconds}
	}
	w.Count++
	return w
}

// RateLimiter provides thread-safe per-key sliding-window rate limiting.
type RateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	maxHits int
	hits    map[string][]time.Time
}

// NewRateLimiter constructs a RateLimiter allowing maxHits per window.
func NewRateLimiter(window time.Duration, maxHits int) *RateLimiter {
	return &RateLimiter{
		window:  window,
		maxHits: maxHits,
		hits:    make(map[string][]time.Time),
	}
}

// Allow checks and records a request against bucket keyed by the peer IP.
func (l *RateLimiter) Allow(r *http.Request, bucket string) bool {
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	key := bucket + ":" + ip
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.hits[key][:0]
	for _, ts := range l.hits[key] {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= l.maxHits {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}

// CSRFStore manages single-use timed CSRF tokens paired with Strict SameSite cookies.
type CSRFStore struct {
	mu     sync.Mutex
	ttl    time.Duration
	tokens map[string]time.Time
}

// NewCSRFStore constructs a CSRFStore whose tokens expire after ttl.
func NewCSRFStore(ttl time.Duration) *CSRFStore {
	return &CSRFStore{
		ttl:    ttl,
		tokens: make(map[string]time.Time),
	}
}

// Issue generates a random CSRF token, sets an HttpOnly SameSite=Strict cookie, and records its expiry.
func (c *CSRFStore) Issue(w http.ResponseWriter, namespace, cookieName, cookiePath string, secure bool) string {
	tok := RandomToken(24)
	key := namespace + tok
	now := time.Now()

	c.mu.Lock()
	for k, exp := range c.tokens {
		if now.After(exp) {
			delete(c.tokens, k)
		}
	}
	c.tokens[key] = now.Add(c.ttl)
	c.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    tok,
		Path:     cookiePath,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(c.ttl.Seconds()),
	})
	return tok
}

// Verify checks formTok against the cookie and consumes the single-use server-side token.
func (c *CSRFStore) Verify(r *http.Request, namespace, cookieName, formTok string) bool {
	formTok = strings.TrimSpace(formTok)
	if formTok == "" {
		return false
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil || !SameSecret(cookie.Value, formTok) {
		return false
	}
	key := namespace + formTok
	c.mu.Lock()
	exp, ok := c.tokens[key]
	if ok {
		delete(c.tokens, key)
	}
	c.mu.Unlock()
	return ok && time.Now().Before(exp)
}
