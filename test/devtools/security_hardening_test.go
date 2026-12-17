package devtools_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestPortExposerRejectsDynamicallyBlockedLoopbackPort(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	port := upstream.Listener.Addr().(*net.TCPAddr).Port
	exposer := devtools.NewPortExposer(devtools.PortExposerOptions{})

	// Dynamically register the port as a blocked loopback port before Expose.
	netguard.RegisterBlockedLoopbackPort(uint16(port))
	if _, err := exposer.Expose(devtools.ExposePortRequest{Host: "127.0.0.1", Port: port}); !errors.Is(err, devtools.ErrExposeForbiddenPort) {
		netguard.UnregisterBlockedLoopbackPort(uint16(port))
		t.Fatalf("Expose(dynamically blocked port) = %v, want ErrExposeForbiddenPort", err)
	}
	netguard.UnregisterBlockedLoopbackPort(uint16(port))

	// Expose while unblocked, then dynamically block the port and verify dialer Control rejects proxy requests.
	route, err := exposer.Expose(devtools.ExposePortRequest{Host: "127.0.0.1", Port: port})
	if err != nil {
		t.Fatalf("Expose(unblocked port) failed: %v", err)
	}
	netguard.RegisterBlockedLoopbackPort(uint16(port))
	defer netguard.UnregisterBlockedLoopbackPort(uint16(port))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+route.ProxyPath, nil)
	exposer.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected SafeDialControl to block proxy request to newly-blocked loopback port %d, got 200", port)
	}
}

func TestRunTestsFallbackKillsProcessGroupAndBoundsOutput(t *testing.T) {
	root := t.TempDir()

	// Process-group teardown on timeout: background child should not hold stdout open past WaitDelay.
	start := time.Now()
	timeoutRes, err := devtools.RunTests(context.Background(), root, devtools.TestRunOptions{
		Command:    "(sleep 30) & sleep 30",
		TimeoutSec: 1,
	})
	if err == nil && timeoutRes.OK {
		t.Fatalf("expected non-OK result or error on timeout, got %+v", timeoutRes)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("RunTests fallback took %v; background child likely leaked", elapsed)
	}

	// Bounded output capture (>4 MiB) succeeds without OOM.
	res, err := devtools.RunTests(context.Background(), root, devtools.TestRunOptions{
		Command:    "head -c 5000000 /dev/zero | tr '\\000' 'A'",
		TimeoutSec: 10,
	})
	if err != nil {
		t.Fatalf("RunTests bounded output failed: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}
}
