package harness_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestListenMCPAndDashboardRegisterBlockedLoopbackPorts(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		open func() (net.Listener, func(), error)
		path string
	}{
		{
			name: "listenMCP loopback",
			open: func() (net.Listener, func(), error) {
				return harness.ListenMCP(config.Config{Host: "127.0.0.1", Port: 0})
			},
			path: "/mcp",
		},
		{
			name: "listenMCP unspecified",
			open: func() (net.Listener, func(), error) {
				return harness.ListenMCP(config.Config{Host: "0.0.0.0", Port: 0})
			},
			path: "/mcp",
		},
		{
			name: "listenDashboard loopback",
			open: func() (net.Listener, func(), error) {
				return harness.ListenDashboard(config.Config{DashboardPort: 0})
			},
			path: "/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, cleanup, err := tc.open()
			if err != nil {
				t.Fatalf("open listener: %v", err)
			}
			if cleanup == nil {
				_ = ln.Close()
				t.Fatalf("expected non-nil cleanup for loopback listener")
			}
			defer func() {
				_ = ln.Close()
				cleanup()
			}()

			tcpAddr, ok := ln.Addr().(*net.TCPAddr)
			if !ok || tcpAddr.Port == 0 {
				t.Fatalf("expected TCP listener addr with non-zero port, got %T (%v)", ln.Addr(), ln.Addr())
			}

			targetURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d%s", tcpAddr.Port, tc.path))
			if err != nil {
				t.Fatalf("parse target URL: %v", err)
			}

			if err := netguard.DefaultFetchPolicy.ValidateURL(ctx, targetURL); !errors.Is(err, netguard.ErrBlockedPort) {
				t.Fatalf("ValidateURL(%q) while registered = %v, want ErrBlockedPort", targetURL, err)
			}

			_ = ln.Close()
			cleanup()

			if err := netguard.DefaultFetchPolicy.ValidateURL(ctx, targetURL); err != nil {
				t.Fatalf("ValidateURL(%q) after unregister = %v, want nil", targetURL, err)
			}
		})
	}
}
