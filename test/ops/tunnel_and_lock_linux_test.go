//go:build linux

package ops_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/ops"
)

func TestInstanceLockPreventsDuplicateDaemon(t *testing.T) {
	dir := t.TempDir()
	lock1, err := ops.AcquireInstanceLock(dir, "tunnel", 8765)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	defer lock1.Release()

	if _, err := ops.AcquireInstanceLock(dir, "tunnel", 8765); !errors.Is(err, ops.ErrInstanceAlreadyRunning) {
		t.Fatalf("expected ErrInstanceAlreadyRunning, got %v", err)
	}
	if err := lock1.Release(); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	lock2, err := ops.AcquireInstanceLock(dir, "local", 8765)
	if err != nil {
		t.Fatalf("re-acquire after release failed: %v", err)
	}
	defer lock2.Release()
}

func TestFindAvailablePortBackoff(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	busyPort := ln.Addr().(*net.TCPAddr).Port

	got, err := ops.FindAvailablePort("127.0.0.1", busyPort, 16)
	if err != nil {
		t.Fatalf("FindAvailablePort: %v", err)
	}
	if got == busyPort || got < busyPort {
		t.Fatalf("expected backoff port > %d, got %d", busyPort, got)
	}
}

func TestFilterFakeIPsAndResolveDoH(t *testing.T) {
	in := []net.IP{
		net.ParseIP("198.18.0.1"),
		net.ParseIP("198.19.255.254"),
		net.ParseIP("203.0.113.10"),
	}
	filtered := ops.FilterFakeIPs(in)
	if len(filtered) != 1 || filtered[0].String() != "203.0.113.10" {
		t.Fatalf("unexpected filtered IPs: %v", filtered)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Answer": []map[string]any{
				{"type": 1, "data": "198.18.1.5"},
				{"type": 1, "data": "198.51.100.42"},
			},
		})
	}))
	defer srv.Close()

	ips, err := ops.ResolveDoH(context.Background(), srv.URL, "example.ts.net", srv.Client())
	if err != nil {
		t.Fatalf("ResolveDoH: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "198.51.100.42" {
		t.Fatalf("expected [198.51.100.42], got %v", ips)
	}
}

func TestResolveDoHNilTransportClientPinsDialer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Answer": []map[string]any{{"type": 1, "data": "198.51.100.42"}},
		})
	}))
	defer srv.Close()

	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port)
	netguard.RegisterBlockedLoopbackPort(port)
	defer netguard.UnregisterBlockedLoopbackPort(port)

	// Non-nil client with nil Transport must receive netguard's dial-time IP/port guard.
	_, err := ops.ResolveDoH(context.Background(), srv.URL, "example.ts.net", &http.Client{Timeout: 2 * time.Second})
	if !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected dial-time netguard.ErrBlockedPort for nil-transport client, got %v", err)
	}
}
