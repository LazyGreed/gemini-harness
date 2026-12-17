package oauth

import (
	"container/list"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxCSRFTokens     = 1024
	defaultMaxRateLimitKeys  = 4096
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

// ParseTrustedProxyCIDRs parses a list of IPv4/IPv6 CIDR blocks or bare IP addresses.
func ParseTrustedProxyCIDRs(cidrs []string) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", raw, err)
			}
			prefixes = append(prefixes, p.Masked())
			continue
		}
		ip, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q: %w", raw, err)
		}
		ip = ip.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return prefixes, nil
}

func remoteAddrIP(r *http.Request) string {
	if peer := RequestPeer(r); peer.IsValid() {
		return peer.String()
	}
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		return host
	}
	return ip
}

func addrInPrefixes(addr netip.Addr, prefixes []netip.Prefix) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// TrustedProxyClientIP returns a client IP extractor that honors forwarded headers
// only when the immediate TCP peer is within trusted proxy CIDRs.
// When trustCloudflare is true, CF-Connecting-IP takes precedence for trusted peers;
// otherwise the rightmost untrusted hop in X-Forwarded-For (or X-Real-IP) is used.
func TrustedProxyClientIP(trusted []netip.Prefix, trustCloudflare bool) func(*http.Request) string {
	trustedCopy := append([]netip.Prefix(nil), trusted...)
	return func(r *http.Request) string {
		peer := RequestPeer(r)
		if !peer.IsValid() || !addrInPrefixes(peer, trustedCopy) {
			return remoteAddrIP(r)
		}
		if trustCloudflare {
			if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
				if ip, err := netip.ParseAddr(cf); err == nil {
					return ip.Unmap().WithZone("").String()
				}
			}
		}
		if xffValues := r.Header.Values("X-Forwarded-For"); len(xffValues) > 0 {
			var hops []netip.Addr
			for _, v := range xffValues {
				for part := range strings.SplitSeq(v, ",") {
					s := strings.TrimSpace(part)
					if s == "" {
						continue
					}
					if ip, err := netip.ParseAddr(s); err == nil {
						hops = append(hops, ip.Unmap().WithZone(""))
					}
				}
			}
			for i := len(hops) - 1; i >= 0; i-- {
				if !addrInPrefixes(hops[i], trustedCopy) {
					return hops[i].String()
				}
			}
			if len(hops) > 0 {
				return hops[0].String()
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip, err := netip.ParseAddr(xri); err == nil {
				return ip.Unmap().WithZone("").String()
			}
		}
		return peer.String()
	}
}

// RateLimiter provides thread-safe per-key sliding-window rate limiting.
type RateLimiter struct {
	mu       sync.Mutex
	window   time.Duration
	maxHits  int
	maxKeys  int
	hits     map[string][]time.Time
	clientIP func(*http.Request) string
	now      func() time.Time
}

// NewRateLimiter constructs a RateLimiter allowing maxHits per window keyed by RemoteAddr.
func NewRateLimiter(window time.Duration, maxHits int) *RateLimiter {
	return NewRateLimiterWithClientIP(window, maxHits, nil)
}

// NewRateLimiterWithClientIP constructs a RateLimiter using an optional clientIP resolver.
func NewRateLimiterWithClientIP(window time.Duration, maxHits int, clientIP func(*http.Request) string) *RateLimiter {
	if clientIP == nil {
		clientIP = remoteAddrIP
	}
	return &RateLimiter{
		window:   window,
		maxHits:  maxHits,
		maxKeys:  defaultMaxRateLimitKeys,
		hits:     make(map[string][]time.Time),
		clientIP: clientIP,
		now:      time.Now,
	}
}

// SetClientIP atomically updates the client IP resolver used by Allow.
func (l *RateLimiter) SetClientIP(clientIP func(*http.Request) string) {
	if clientIP == nil {
		clientIP = remoteAddrIP
	}
	l.mu.Lock()
	l.clientIP = clientIP
	l.mu.Unlock()
}

// Allow checks and records a request against bucket keyed by the resolved client IP.
func (l *RateLimiter) Allow(r *http.Request, bucket string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	ipFn := l.clientIP
	if ipFn == nil {
		ipFn = remoteAddrIP
	}
	nowFn := l.now
	if nowFn == nil {
		nowFn = time.Now
	}

	ip := ipFn(r)
	key := bucket + ":" + ip
	now := nowFn()
	cutoff := now.Add(-l.window)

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
	if _, exists := l.hits[key]; !exists && l.maxKeys > 0 && len(l.hits) >= l.maxKeys {
		// Evict expired buckets first to bound memory under IP-rotation floods.
		for k, times := range l.hits {
			active := false
			for _, ts := range times {
				if ts.After(cutoff) {
					active = true
					break
				}
			}
			if !active {
				delete(l.hits, k)
			}
		}
		if len(l.hits) >= l.maxKeys {
			var oldestKey string
			var oldestTime time.Time
			for k, times := range l.hits {
				var last time.Time
				if len(times) > 0 {
					last = times[len(times)-1]
				}
				if oldestKey == "" || last.Before(oldestTime) {
					oldestKey = k
					oldestTime = last
				}
			}
			if oldestKey != "" {
				delete(l.hits, oldestKey)
			}
		}
	}
	l.hits[key] = append(kept, now)
	return true
}

type csrfEntry struct {
	key       string
	expiresAt time.Time
}

// CSRFStore manages bounded single-use timed CSRF tokens paired with Strict SameSite cookies.
type CSRFStore struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	tokens     map[string]*list.Element
	order      *list.List
	now        func() time.Time
}

// NewCSRFStore constructs a bounded CSRFStore whose tokens expire after ttl.
func NewCSRFStore(ttl time.Duration) *CSRFStore {
	return NewBoundedCSRFStore(ttl, defaultMaxCSRFTokens)
}

// NewBoundedCSRFStore constructs a CSRFStore capped at maxEntries with O(1) TTL and FIFO eviction.
func NewBoundedCSRFStore(ttl time.Duration, maxEntries int) *CSRFStore {
	if maxEntries <= 0 {
		maxEntries = defaultMaxCSRFTokens
	}
	return &CSRFStore{
		ttl:        ttl,
		maxEntries: maxEntries,
		tokens:     make(map[string]*list.Element),
		order:      list.New(),
		now:        time.Now,
	}
}

// Len returns the current number of stored CSRF tokens.
func (c *CSRFStore) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tokens)
}

// SetClock overrides the clock used for token expiry checks (defaults to time.Now when nil).
func (c *CSRFStore) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

// Issue generates a random CSRF token, sets an HttpOnly SameSite=Strict cookie, and records its expiry.
func (c *CSRFStore) Issue(w http.ResponseWriter, namespace, cookieName, cookiePath string, secure bool) string {
	tok := RandomToken(24)
	key := namespace + tok

	c.mu.Lock()
	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	// Entries share a fixed TTL so c.order is sorted by expiresAt; evict expired from front in O(1) amortized.
	for front := c.order.Front(); front != nil; {
		entry := front.Value.(csrfEntry)
		if now.Before(entry.expiresAt) {
			break
		}
		next := front.Next()
		delete(c.tokens, entry.key)
		c.order.Remove(front)
		front = next
	}

	// Enforce hard capacity cap by evicting oldest entries first.
	for len(c.tokens) >= c.maxEntries {
		front := c.order.Front()
		if front == nil {
			break
		}
		entry := front.Value.(csrfEntry)
		delete(c.tokens, entry.key)
		c.order.Remove(front)
	}

	elem := c.order.PushBack(csrfEntry{key: key, expiresAt: now.Add(c.ttl)})
	c.tokens[key] = elem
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
	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	elem, ok := c.tokens[key]
	var exp time.Time
	if ok {
		exp = elem.Value.(csrfEntry).expiresAt
		delete(c.tokens, key)
		c.order.Remove(elem)
	}
	c.mu.Unlock()
	return ok && now.Before(exp)
}
