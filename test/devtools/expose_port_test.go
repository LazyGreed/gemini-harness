package devtools_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func upstreamPort(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return port
}

func TestPortExposerProxyLifecycleAndTTL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Path", r.URL.Path)
		w.Header().Set("X-Upstream-Query", r.URL.RawQuery)
		_, _ = w.Write([]byte("hello-loopback"))
	}))
	defer upstream.Close()
	port := upstreamPort(t, upstream)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	exposer := devtools.NewPortExposer(devtools.PortExposerOptions{
		BaseURL: "http://127.0.0.1:9000",
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})
	defer exposer.Close()

	route, err := exposer.Expose(devtools.ExposePortRequest{
		Port:  port,
		TTL:   2 * time.Minute,
		Label: "dev-ui",
	})
	if err != nil {
		t.Fatalf("Expose failed: %v", err)
	}
	if route.Token == "" || route.Port != port || route.ProxyURL == "" {
		t.Fatalf("unexpected route: %+v", route)
	}

	proxySrv := httptest.NewServer(exposer)
	defer proxySrv.Close()

	// Valid token proxies subpath and query to loopback upstream.
	resp, err := http.Get(proxySrv.URL + route.ProxyPath + "api/status?v=ok")
	if err != nil {
		t.Fatalf("proxy GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello-loopback" {
		t.Fatalf("unexpected proxy response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if resp.Header.Get("X-Upstream-Path") != "/api/status" || resp.Header.Get("X-Upstream-Query") != "v=ok" {
		t.Fatalf("unexpected upstream path/query: path=%q query=%q", resp.Header.Get("X-Upstream-Path"), resp.Header.Get("X-Upstream-Query"))
	}

	// Unknown token returns 404.
	resp404, err := http.Get(proxySrv.URL + "/proxy/nonexistent-token/")
	if err != nil {
		t.Fatalf("unknown token GET failed: %v", err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown token, got %d", resp404.StatusCode)
	}

	// Advance clock past TTL -> route expires and returns 404.
	clockMu.Lock()
	now = now.Add(3 * time.Minute)
	clockMu.Unlock()

	respExp, err := http.Get(proxySrv.URL + route.ProxyPath)
	if err != nil {
		t.Fatalf("expired token GET failed: %v", err)
	}
	_ = respExp.Body.Close()
	if respExp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after TTL expiry, got %d", respExp.StatusCode)
	}
	if _, ok := exposer.Get(route.Token); ok {
		t.Fatal("expected expired route to be absent from Get")
	}
	if len(exposer.List()) != 0 {
		t.Fatalf("expected 0 active routes after expiry, got %d", len(exposer.List()))
	}
}

func TestPortExposerRevokeAndEmergencyStop(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	port := upstreamPort(t, upstream)

	exposer := devtools.NewPortExposer(devtools.PortExposerOptions{MaxRoutes: 2})
	defer exposer.Close()

	r1, err := exposer.Expose(devtools.ExposePortRequest{Port: port, Label: "first"})
	if err != nil {
		t.Fatalf("Expose r1: %v", err)
	}
	r2, err := exposer.Expose(devtools.ExposePortRequest{Port: port, Label: "second"})
	if err != nil {
		t.Fatalf("Expose r2: %v", err)
	}
	if _, err := exposer.Expose(devtools.ExposePortRequest{Port: port}); !errors.Is(err, devtools.ErrExposeLimitReached) {
		t.Fatalf("expected ErrExposeLimitReached, got %v", err)
	}

	// Revoke r1 explicitly.
	if err := exposer.Revoke(r1.Token); err != nil {
		t.Fatalf("Revoke r1: %v", err)
	}
	if err := exposer.Revoke(r1.Token); !errors.Is(err, devtools.ErrExposeRouteNotFound) {
		t.Fatalf("expected ErrExposeRouteNotFound on second revoke, got %v", err)
	}

	// EmergencyStop tears down remaining routes and blocks new exposures.
	tornDown := exposer.EmergencyStop()
	if tornDown != 1 {
		t.Fatalf("expected 1 route torn down by EmergencyStop, got %d", tornDown)
	}
	if !exposer.IsStopped() {
		t.Fatal("expected IsStopped()=true after EmergencyStop")
	}
	if _, err := exposer.Expose(devtools.ExposePortRequest{Port: port}); !errors.Is(err, devtools.ErrExposeEmergencyStopped) {
		t.Fatalf("expected ErrExposeEmergencyStopped, got %v", err)
	}

	proxySrv := httptest.NewServer(exposer)
	defer proxySrv.Close()
	resp, err := http.Get(proxySrv.URL + r2.ProxyPath)
	if err != nil {
		t.Fatalf("GET during EmergencyStop failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 during EmergencyStop, got %d", resp.StatusCode)
	}

	// ResetEmergencyStop allows new exposures again.
	exposer.ResetEmergencyStop()
	if exposer.IsStopped() {
		t.Fatal("expected IsStopped()=false after ResetEmergencyStop")
	}
	if _, err := exposer.Expose(devtools.ExposePortRequest{Port: port}); err != nil {
		t.Fatalf("Expose after ResetEmergencyStop failed: %v", err)
	}
}

func TestPortExposerRejectsHarnessPortsAndNonLoopback(t *testing.T) {
	exposer := devtools.NewPortExposer(devtools.PortExposerOptions{})
	defer exposer.Close()

	// Harness control-plane loopback ports 8765-8768 must always be rejected.
	for _, port := range []int{8765, 8766, 8767, 8768} {
		if _, err := exposer.Expose(devtools.ExposePortRequest{Port: port}); !errors.Is(err, devtools.ErrExposeForbiddenPort) {
			t.Fatalf("port %d: expected ErrExposeForbiddenPort, got %v", port, err)
		}
	}

	// Non-loopback targets must be rejected via netguard.
	for _, host := range []string{"example.com", "10.0.0.5", "169.254.169.254", "0.0.0.0", "192.168.1.1"} {
		_, err := exposer.Expose(devtools.ExposePortRequest{Host: host, Port: 3000})
		if !errors.Is(err, devtools.ErrExposeInvalidTarget) || !errors.Is(err, netguard.ErrNonLoopback) {
			t.Fatalf("host %q: expected ErrExposeInvalidTarget+ErrNonLoopback, got %v", host, err)
		}
	}

	// Invalid ports and TTLs.
	for _, port := range []int{0, -1, 65536} {
		if _, err := exposer.Expose(devtools.ExposePortRequest{Port: port}); !errors.Is(err, devtools.ErrExposeInvalidTarget) {
			t.Fatalf("port %d: expected ErrExposeInvalidTarget, got %v", port, err)
		}
	}
	if _, err := exposer.Expose(devtools.ExposePortRequest{Port: 3000, TTL: 2 * time.Hour}); !errors.Is(err, devtools.ErrExposeInvalidTarget) {
		t.Fatalf("expected error for TTL exceeding MaxTTL, got %v", err)
	}
}
