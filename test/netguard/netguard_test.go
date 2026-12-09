package netguard_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestLoopbackHostAndRequestValidation(t *testing.T) {
	loopbackHosts := []string{
		"localhost",
		"LOCALHOST",
		"localhost:8080",
		"127.0.0.1",
		"127.0.0.1:9222",
		"127.0.0.42:80",
		"::1",
		"[::1]",
		"[::1]:9222",
		"[::ffff:127.0.0.1]:8080",
	}
	for _, h := range loopbackHosts {
		if !netguard.IsLoopbackHost(h) {
			t.Errorf("IsLoopbackHost(%q) = false, want true", h)
		}
	}

	nonLoopbackHosts := []string{
		"",
		"0.0.0.0",
		"10.0.0.1",
		"169.254.169.254",
		"192.168.1.1:8080",
		"example.com",
		"localhost.evil.com",
		"user@localhost",
		"localhost:0",
		"[::1%eth0]",
	}
	for _, h := range nonLoopbackHosts {
		if netguard.IsLoopbackHost(h) {
			t.Errorf("IsLoopbackHost(%q) = true, want false", h)
		}
	}

	// IsLoopbackRequest must validate RemoteAddr + Host + absence of proxy headers.
	validReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/status", nil)
	validReq.RemoteAddr = "127.0.0.1:54321"
	validReq.Host = "localhost:8080"
	if !netguard.IsLoopbackRequest(validReq) {
		t.Fatal("expected valid loopback request to pass")
	}

	spoofedHost := httptest.NewRequest(http.MethodGet, "http://localhost:8080/status", nil)
	spoofedHost.RemoteAddr = "203.0.113.10:54321"
	spoofedHost.Host = "localhost:8080"
	if netguard.IsLoopbackRequest(spoofedHost) {
		t.Fatal("expected non-loopback RemoteAddr to fail IsLoopbackRequest")
	}

	badHostHeader := httptest.NewRequest(http.MethodGet, "http://evil.example/status", nil)
	badHostHeader.RemoteAddr = "127.0.0.1:54321"
	badHostHeader.Host = "evil.example"
	if netguard.IsLoopbackRequest(badHostHeader) {
		t.Fatal("expected non-loopback Host header to fail IsLoopbackRequest")
	}

	for _, hdr := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP", "X-Forwarded-Host"} {
		proxied := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/status", nil)
		proxied.RemoteAddr = "127.0.0.1:54321"
		proxied.Host = "127.0.0.1:8080"
		proxied.Header.Set(hdr, "203.0.113.9")
		if netguard.IsLoopbackRequest(proxied) {
			t.Errorf("expected request with %s header to fail IsLoopbackRequest", hdr)
		}
	}
}

func TestValidateLoopbackURLAndListen(t *testing.T) {
	for _, u := range []string{
		"http://127.0.0.1:9222/json/version",
		"https://localhost:8443",
		"http://[::1]:8080",
	} {
		if err := netguard.ValidateLoopbackURL(u); err != nil {
			t.Errorf("ValidateLoopbackURL(%q) unexpected error: %v", u, err)
		}
	}

	for _, bad := range []string{
		"",
		"ws://127.0.0.1:9222",
		"http://user@127.0.0.1:9222",
		"http://169.254.169.254/latest/meta-data",
		"http://example.com:8080",
		"ftp://localhost/file",
	} {
		if err := netguard.ValidateLoopbackURL(bad); err == nil {
			t.Errorf("ValidateLoopbackURL(%q) expected error, got nil", bad)
		}
	}

	if err := netguard.ValidateLoopbackWSURL("ws://127.0.0.1:9222/devtools/browser/1"); err != nil {
		t.Fatalf("ValidateLoopbackWSURL valid error: %v", err)
	}
	if err := netguard.ValidateLoopbackWSURL("http://127.0.0.1:9222"); err == nil {
		t.Fatal("ValidateLoopbackWSURL expected error for http scheme")
	}

	if err := netguard.ValidateLoopbackListen("127.0.0.1:0"); err != nil {
		t.Fatalf("ValidateLoopbackListen(127.0.0.1:0): %v", err)
	}
	if err := netguard.ValidateLoopbackListen("0.0.0.0:8080"); err == nil {
		t.Fatal("ValidateLoopbackListen(0.0.0.0:8080) expected error")
	}
}

func TestSSRFPoliciesAndDialControl(t *testing.T) {
	ctx := context.Background()

	blockedHosts := []string{
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"0.0.0.0",
		"::",
		"::ffff:0.0.0.0",
		"100.64.0.1",
		"100.100.100.200",
		"::ffff:100.64.0.1",
		"fd00:ec2::254",
		"fe80::1",
		"224.0.0.1",
		"metadata.google.internal",
		"metadata.google.internal.",
		"sub.metadata.google.internal",
		"metadata",
		"metadata.goog",
		"instance-data",
	}
	for _, host := range blockedHosts {
		if err := netguard.ValidateFetchHost(ctx, host); err == nil {
			t.Errorf("ValidateFetchHost(%q) expected block, got nil", host)
		}
	}

	for _, host := range []string{"127.0.0.1", "::1", "localhost", "93.184.216.34"} {
		if err := netguard.ValidateFetchHost(ctx, host); err != nil {
			t.Errorf("ValidateFetchHost(%q) unexpected error: %v", host, err)
		}
	}

	for _, addr := range []string{
		"169.254.169.254:80",
		"[::ffff:169.254.169.254]:80",
		"100.64.0.1:80",
		"100.100.100.200:80",
		"0.0.0.0:80",
		"[fd00:ec2::254]:80",
	} {
		if err := netguard.SafeDialControl("tcp", addr, nil); err == nil {
			t.Errorf("SafeDialControl(%q) expected error, got nil", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080"} {
		if err := netguard.SafeDialControl("tcp", addr, nil); err != nil {
			t.Errorf("SafeDialControl(%q) unexpected error: %v", addr, err)
		}
	}

	// StrictPublicPolicy additionally blocks loopback and RFC1918/ULA private addresses.
	for _, ip := range []string{"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "fd12:3456::1"} {
		addr := netip.MustParseAddr(ip)
		if err := netguard.StrictPublicPolicy.ValidateAddr(addr); !errors.Is(err, netguard.ErrBlockedAddress) {
			t.Errorf("StrictPublicPolicy.ValidateAddr(%s) = %v, want ErrBlockedAddress", ip, err)
		}
	}
	if err := netguard.StrictPublicPolicy.ValidateAddr(netip.MustParseAddr("93.184.216.34")); err != nil {
		t.Fatalf("StrictPublicPolicy public IP error: %v", err)
	}
}

func TestSafeHTTPClientBlocksRedirectSSRF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-imds" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		if r.URL.Path == "/redirect-file" {
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	fetchClient := netguard.NewSafeHTTPClient(5*time.Second, 2*time.Second)
	resp, err := fetchClient.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("safe fetch loopback GET: %v", err)
	}
	_ = resp.Body.Close()

	if _, err := fetchClient.Get(srv.URL + "/redirect-imds"); err == nil {
		t.Fatal("expected redirect to IMDS to be blocked")
	}
	if _, err := fetchClient.Get(srv.URL + "/redirect-file"); err == nil {
		t.Fatal("expected redirect to file:// scheme to be blocked")
	}

	strictClient := netguard.StrictPublicPolicy.NewHTTPClient(5*time.Second, 2*time.Second)
	if _, err := strictClient.Get(srv.URL + "/ok"); err == nil {
		t.Fatal("expected StrictPublicPolicy client to block loopback dial")
	}
}
