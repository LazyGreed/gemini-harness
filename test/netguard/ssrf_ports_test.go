package netguard_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestRegisterAndUnregisterBlockedLoopbackPort(t *testing.T) {
	const port uint16 = 49322
	defer netguard.UnregisterBlockedLoopbackPort(port)

	ctx := context.Background()
	targets := []string{
		fmt.Sprintf("http://127.0.0.1:%d/json/version", port),
		fmt.Sprintf("http://localhost:%d/json/version", port),
		fmt.Sprintf("http://[::1]:%d/json/version", port),
	}

	for _, raw := range targets {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := netguard.ValidateFetchURL(ctx, u); err != nil {
			t.Fatalf("expected %s allowed before registration, got %v", raw, err)
		}
	}

	netguard.RegisterBlockedLoopbackPort(port)
	for _, raw := range targets {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := netguard.ValidateFetchURL(ctx, u); !errors.Is(err, netguard.ErrBlockedPort) {
			t.Fatalf("expected %s blocked with ErrBlockedPort, got %v", raw, err)
		}
	}
	if err := netguard.SafeDialControl("tcp", fmt.Sprintf("127.0.0.1:%d", port), nil); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected SafeDialControl ErrBlockedPort, got %v", err)
	}

	netguard.UnregisterBlockedLoopbackPort(port)
	for _, raw := range targets {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := netguard.ValidateFetchURL(ctx, u); err != nil {
			t.Fatalf("expected %s allowed after unregistration, got %v", raw, err)
		}
	}
}
