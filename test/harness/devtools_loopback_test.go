package harness_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestWebFetchAllowNetworkFalseBlocksRedirectBypass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("loopback-allowed-body"))
		case "/to-loopback":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/to-public":
			http.Redirect(w, r, "https://example.com/exfil", http.StatusFound)
		case "/to-ip":
			http.Redirect(w, r, "http://192.0.2.1/exfil", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.AllowNetwork = false
	app := runtimeFixture(t, cfg)

	ctx := context.Background()
	callWebFetch := func(target string) (any, error) {
		return app.Dispatch().Call(ctx, "inspect", map[string]any{
			"name": "web_fetch",
			"args": map[string]any{"url": target},
		})
	}

	// Direct non-loopback target must be rejected.
	if _, err := callWebFetch("https://example.com/direct"); err == nil || !strings.Contains(err.Error(), "allow_network=false") {
		t.Fatalf("expected allow_network=false error for direct non-loopback URL, got %v", err)
	}

	// Loopback -> non-loopback redirects must be blocked.
	for _, path := range []string{"/to-public", "/to-ip"} {
		_, err := callWebFetch(srv.URL + path)
		if err == nil {
			t.Fatalf("expected redirect %s to be blocked when AllowNetwork=false", path)
		}
		if !strings.Contains(err.Error(), "allow_network=false") {
			t.Fatalf("expected allow_network=false error for redirect %s, got %v", path, err)
		}
		if !errors.Is(err, netguard.ErrNonLoopback) {
			t.Fatalf("expected ErrNonLoopback for redirect %s, got %v", path, err)
		}
	}

	// Loopback -> loopback redirect remains allowed.
	res, err := callWebFetch(srv.URL + "/to-loopback")
	if err != nil {
		t.Fatalf("expected loopback->loopback redirect to succeed, got %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("expected map result from web_fetch, got %T (%#v)", res, res)
	}
	body, _ := m["body"].(string)
	if !strings.Contains(body, "loopback-allowed-body") {
		t.Fatalf("expected loopback body content, got %q", body)
	}
}
