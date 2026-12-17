package netguard_test

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestValidateAddrBlocksZeroAndReservedRanges(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.0.0.1",
		"0.255.255.255",
		"240.0.0.1",
		"255.255.255.255",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if err := netguard.DefaultFetchPolicy.ValidateAddr(addr); !errors.Is(err, netguard.ErrBlockedAddress) {
			t.Fatalf("DefaultFetchPolicy.ValidateAddr(%s) = %v, want ErrBlockedAddress", raw, err)
		}
		if err := netguard.StrictPublicPolicy.ValidateAddr(addr); !errors.Is(err, netguard.ErrBlockedAddress) {
			t.Fatalf("StrictPublicPolicy.ValidateAddr(%s) = %v, want ErrBlockedAddress", raw, err)
		}
	}
}

func TestNewHTTPTransportDisablesProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	tr := netguard.NewSafeHTTPTransport(time.Second)
	if tr.Proxy != nil {
		t.Fatal("expected NewSafeHTTPTransport to set Proxy = nil")
	}
}

func TestIsBlockedLoopbackPort(t *testing.T) {
	if !netguard.IsBlockedLoopbackPort(8765) || !netguard.IsBlockedLoopbackPort(8766) {
		t.Fatal("expected static harness loopback ports 8765 and 8766 to be blocked")
	}
	const ephemeralPort = 49153
	netguard.RegisterBlockedLoopbackPort(ephemeralPort)
	defer netguard.UnregisterBlockedLoopbackPort(ephemeralPort)
	if !netguard.IsBlockedLoopbackPort(ephemeralPort) {
		t.Fatalf("expected dynamically registered port %d to be blocked", ephemeralPort)
	}
	netguard.UnregisterBlockedLoopbackPort(ephemeralPort)
	if netguard.IsBlockedLoopbackPort(ephemeralPort) {
		t.Fatalf("expected unregistered port %d to no longer be blocked", ephemeralPort)
	}
}
