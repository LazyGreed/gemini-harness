package oauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCSRFStoreBoundedCapAndTTLEviction(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	store := NewBoundedCSRFStore(5*time.Minute, 3)
	store.now = func() time.Time { return now }

	issue := func() (string, *http.Cookie) {
		rec := httptest.NewRecorder()
		tok := store.Issue(rec, "oauth:", "csrf", "/", false)
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected 1 cookie, got %d", len(cookies))
		}
		return tok, cookies[0]
	}

	verify := func(tok string, c *http.Cookie) bool {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.AddCookie(c)
		return store.Verify(req, "oauth:", "csrf", tok)
	}

	t1, c1 := issue()
	t2, c2 := issue()
	t3, c3 := issue()
	t4, c4 := issue()
	t5, c5 := issue()

	if got := store.Len(); got != 3 {
		t.Fatalf("expected CSRFStore bounded at 3, got %d", got)
	}
	if verify(t1, c1) || verify(t2, c2) {
		t.Fatal("expected oldest evicted CSRF tokens to fail verification")
	}
	if !verify(t3, c3) {
		t.Fatal("expected retained token t3 to verify")
	}
	if verify(t3, c3) {
		t.Fatal("expected single-use token t3 to fail replay")
	}
	if got := store.Len(); got != 2 {
		t.Fatalf("expected 2 tokens remaining, got %d", got)
	}

	// Advance past TTL: expired tokens must fail Verify and be pruned on next Issue.
	now = now.Add(6 * time.Minute)
	if verify(t4, c4) {
		t.Fatal("expected expired token t4 to fail verification")
	}
	t6, c6 := issue()
	if got := store.Len(); got != 1 {
		t.Fatalf("expected expired t5 pruned on Issue, leaving 1 token, got %d", got)
	}
	if verify(t5, c5) {
		t.Fatal("expected expired token t5 to fail verification")
	}
	if !verify(t6, c6) {
		t.Fatal("expected fresh token t6 to verify")
	}
}

func TestTrustedProxyClientIPAndRateLimiter(t *testing.T) {
	prefixes, err := ParseTrustedProxyCIDRs([]string{"127.0.0.1", "10.0.0.0/8", "::1/128"})
	if err != nil {
		t.Fatalf("ParseTrustedProxyCIDRs failed: %v", err)
	}
	if _, err := ParseTrustedProxyCIDRs([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected error for invalid CIDR")
	}

	ipFn := TrustedProxyClientIP(prefixes, true)
	limiter := NewRateLimiterWithClientIP(5*time.Minute, 2, ipFn)

	// 1. Trusted proxy with CF-Connecting-IP isolates external clients behind 127.0.0.1.
	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/register", nil)
		req.RemoteAddr = "127.0.0.1:41000"
		req.Header.Set("CF-Connecting-IP", "198.51.100.10")
		if !limiter.Allow(req, "register") {
			t.Fatalf("caller A request %d unexpectedly rate-limited", i+1)
		}
	}
	reqABlocked := httptest.NewRequest(http.MethodPost, "/register", nil)
	reqABlocked.RemoteAddr = "127.0.0.1:41001"
	reqABlocked.Header.Set("CF-Connecting-IP", "198.51.100.10")
	if limiter.Allow(reqABlocked, "register") {
		t.Fatal("caller A 3rd request should be rate-limited")
	}

	reqB := httptest.NewRequest(http.MethodPost, "/register", nil)
	reqB.RemoteAddr = "127.0.0.1:41002"
	reqB.Header.Set("CF-Connecting-IP", "203.0.113.20")
	if !limiter.Allow(reqB, "register") {
		t.Fatal("caller B behind same loopback proxy must not be locked out by caller A")
	}

	// 2. X-Forwarded-For selects rightmost untrusted hop when CF-Connecting-IP is absent.
	reqXFF := httptest.NewRequest(http.MethodGet, "/authorize", nil)
	reqXFF.RemoteAddr = "127.0.0.1:41003"
	reqXFF.Header.Set("X-Forwarded-For", "192.0.2.1, 203.0.113.77, 10.1.2.3")
	if got := ipFn(reqXFF); got != "203.0.113.77" {
		t.Fatalf("expected rightmost untrusted XFF hop 203.0.113.77, got %q", got)
	}

	// 3. Untrusted direct peer cannot spoof forwarded headers to evade rate limits.
	for i, spoof := range []string{"198.51.100.1", "198.51.100.2"} {
		req := httptest.NewRequest(http.MethodPost, "/register", nil)
		req.RemoteAddr = "192.0.2.55:50000"
		req.Header.Set("CF-Connecting-IP", spoof)
		req.Header.Set("X-Forwarded-For", spoof)
		if !limiter.Allow(req, "register") {
			t.Fatalf("untrusted peer request %d unexpectedly blocked", i+1)
		}
	}
	reqSpoof3 := httptest.NewRequest(http.MethodPost, "/register", nil)
	reqSpoof3.RemoteAddr = "192.0.2.55:50001"
	reqSpoof3.Header.Set("CF-Connecting-IP", "198.51.100.3")
	reqSpoof3.Header.Set("X-Forwarded-For", "198.51.100.3")
	if limiter.Allow(reqSpoof3, "register") {
		t.Fatal("untrusted peer spoofed headers to bypass rate limit")
	}
}

func TestEncodedJSONSize(t *testing.T) {
	sz, err := EncodedJSONSize(map[string]string{"k": "v"})
	if err != nil {
		t.Fatalf("EncodedJSONSize error: %v", err)
	}
	// {"k":"v"}\n => 10 bytes
	if sz != 10 {
		t.Fatalf("expected 10 bytes, got %d", sz)
	}
}
