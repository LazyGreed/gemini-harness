package piext_test

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/piext"
)

func TestManagerRegistersAndUnregistersLoopbackPort(t *testing.T) {
	ctx := context.Background()

	m, err := piext.New(piext.Config{WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	defer func() { _ = m.Close() }()

	u, err := url.Parse(m.RPCURL())
	if err != nil {
		t.Fatalf("parse manager RPCURL %q: %v", m.RPCURL(), err)
	}

	if err := netguard.DefaultFetchPolicy.ValidateURL(ctx, u); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("ValidateURL(%q) while registered = %v, want ErrBlockedPort", u, err)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close manager: %v", err)
	}

	if err := netguard.DefaultFetchPolicy.ValidateURL(ctx, u); err != nil {
		t.Fatalf("ValidateURL(%q) after Close = %v, want nil", u, err)
	}
}
