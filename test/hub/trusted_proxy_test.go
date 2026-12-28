package hub_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hub"
)

func TestTrustedProxyHeaderStrippingTrimmingAndOmission(t *testing.T) {
	t.Run("strips spoofed headers and forwards trimmed token", func(t *testing.T) {
		sockDir := t.TempDir()
		aliceDir := filepath.Join(sockDir, "alice")
		if err := os.MkdirAll(aliceDir, 0o750); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(aliceDir, hub.SocketFilename))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var gotPrincipals, gotTokens []string
		var gotAuth string
		worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPrincipals = append([]string(nil), r.Header.Values(hub.PrincipalHeader)...)
			gotTokens = append([]string(nil), r.Header.Values(hub.ProxyTokenHeader)...)
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		})}
		go func() { _ = worker.Serve(ln) }()
		defer worker.Close()

		const hubToken = "hub_shared_secret_0123456789abcdef"
		cfg := hub.DefaultConfig()
		cfg.SocketDir = sockDir
		cfg.AllowUsers = []string{"alice"}
		cfg.Tokens = map[string]string{"tok-alice": "alice"}
		cfg.TrustedProxyToken = "  " + hubToken + " \t"
		cfg.LookupUID = func(string) (int, error) { return 1001, nil }
		cfg.DisableWake = true
		srv, err := hub.New(cfg)
		if err != nil {
			t.Fatalf("hub.New: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer tok-alice")
		req.Header.Add(hub.PrincipalHeader, "hub:root")
		req.Header.Add(hub.PrincipalHeader, "hub:bob")
		req.Header.Add(hub.ProxyTokenHeader, "spoofed-token-1")
		req.Header.Add(hub.ProxyTokenHeader, "spoofed-token-2")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		if len(gotPrincipals) != 1 || gotPrincipals[0] != "hub:alice" {
			t.Fatalf("principals = %v, want [hub:alice]", gotPrincipals)
		}
		if len(gotTokens) != 1 || gotTokens[0] != hubToken {
			t.Fatalf("proxy tokens = %v, want [%s]", gotTokens, hubToken)
		}
		if gotAuth != "" {
			t.Fatalf("Authorization leaked to worker: %q", gotAuth)
		}
	})

	t.Run("omits proxy token header when token unset", func(t *testing.T) {
		sockDir := t.TempDir()
		aliceDir := filepath.Join(sockDir, "alice")
		if err := os.MkdirAll(aliceDir, 0o750); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(aliceDir, hub.SocketFilename))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var gotTokens []string
		var headerPresent bool
		worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotTokens = append([]string(nil), r.Header.Values(hub.ProxyTokenHeader)...)
			_, headerPresent = r.Header[http.CanonicalHeaderKey(hub.ProxyTokenHeader)]
			w.WriteHeader(http.StatusOK)
		})}
		go func() { _ = worker.Serve(ln) }()
		defer worker.Close()

		cfg := hub.DefaultConfig()
		cfg.SocketDir = sockDir
		cfg.AllowUsers = []string{"alice"}
		cfg.Tokens = map[string]string{"tok-alice": "alice"}
		cfg.LookupUID = func(string) (int, error) { return 1001, nil }
		cfg.DisableWake = true
		srv, err := hub.New(cfg)
		if err != nil {
			t.Fatalf("hub.New: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer tok-alice")
		req.Header.Add(hub.ProxyTokenHeader, "spoofed-token")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		if headerPresent || len(gotTokens) != 0 {
			t.Fatalf("expected %s to be omitted, got present=%v values=%v", hub.ProxyTokenHeader, headerPresent, gotTokens)
		}
	})
}

func TestHubNewValidatesTrustedProxyToken(t *testing.T) {
	valid32 := "abcdefghijklmnopqrstuvwxyz012345"
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "spaces", raw: "   "},
		{name: "tabs and newline", raw: "\t\n "},
		{name: "31 bytes", raw: valid32[:31]},
		{name: "dot", raw: valid32[:15] + "." + valid32[16:]},
		{name: "comma", raw: valid32[:15] + "," + valid32[16:]},
		{name: "semicolon", raw: valid32[:15] + ";" + valid32[16:]},
		{name: "internal space", raw: valid32[:15] + " " + valid32[16:]},
		{name: "slash", raw: valid32[:15] + "/" + valid32[16:]},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			cfg := hub.DefaultConfig()
			cfg.SocketDir = t.TempDir()
			cfg.TrustedProxyToken = tc.raw
			if _, err := hub.New(cfg); err == nil {
				t.Fatalf("hub.New accepted invalid TrustedProxyToken %q", tc.raw)
			}
		})
	}

	t.Run("accepts exact 32 bytes", func(t *testing.T) {
		cfg := hub.DefaultConfig()
		cfg.SocketDir = t.TempDir()
		cfg.TrustedProxyToken = valid32
		if _, err := hub.New(cfg); err != nil {
			t.Fatalf("hub.New rejected valid 32-byte TrustedProxyToken: %v", err)
		}
	})
}

func TestHubToGatewayUnixSocketTrustedProxyEndToEnd(t *testing.T) {
	const (
		sharedToken = "shared_proxy_token_0123456789abc"
		workerToken = "worker_proxy_token_0123456789abc"
		hubToken    = "hub_proxy_token_0123456789abcdef"
	)
	cases := []struct {
		name        string
		hubToken    string
		workerToken string
		wantStatus  int
	}{
		{name: "matching tokens", hubToken: "  " + sharedToken + "  ", workerToken: sharedToken, wantStatus: http.StatusOK},
		{name: "neither set", hubToken: "", workerToken: "", wantStatus: http.StatusOK},
		{name: "worker token only", hubToken: "", workerToken: workerToken, wantStatus: http.StatusUnauthorized},
		{name: "mismatched tokens", hubToken: hubToken, workerToken: workerToken, wantStatus: http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sockDir := t.TempDir()
			aliceDir := filepath.Join(sockDir, "alice")
			if err := os.MkdirAll(aliceDir, 0o750); err != nil {
				t.Fatal(err)
			}
			sockPath := filepath.Join(aliceDir, hub.SocketFilename)

			gw, err := gateway.New(gateway.Config{
				Root:              t.TempDir(),
				PublicURL:         "http://127.0.0.1:8765",
				TrustedProxy:      true,
				UnixSocket:        sockPath,
				TrustedProxyToken: tc.workerToken,
			})
			if err != nil {
				t.Fatalf("gateway.New: %v", err)
			}
			defer gw.Close()

			ln, err := net.Listen("unix", sockPath)
			if err != nil {
				t.Fatalf("listen unix: %v", err)
			}
			defer ln.Close()

			worker := &http.Server{
				Handler:     gw,
				ConnContext: gateway.ConnContext,
			}
			go func() { _ = worker.Serve(ln) }()
			defer worker.Close()

			cfg := hub.DefaultConfig()
			cfg.SocketDir = sockDir
			cfg.AllowUsers = []string{"alice"}
			cfg.Tokens = map[string]string{"tok-alice": "alice"}
			cfg.TrustedProxyToken = tc.hubToken
			cfg.LookupUID = func(string) (int, error) { return 1001, nil }
			cfg.DisableWake = true
			srv, err := hub.New(cfg)
			if err != nil {
				t.Fatalf("hub.New: %v", err)
			}

			body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"hub-test","version":"1"}}}`
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer tok-alice")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(hub.PrincipalHeader, "hub:root")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestReloadConfigPreservesTrustedProxyTokenAndManageUserOmitsIt(t *testing.T) {
	dir := t.TempDir()
	sockDir := filepath.Join(dir, "socks")
	aliceDir := filepath.Join(sockDir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(aliceDir, hub.SocketFilename))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotToken string
	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get(hub.ProxyTokenHeader)
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = worker.Serve(ln) }()
	defer worker.Close()

	cfgPath := filepath.Join(dir, "hub.toml")
	initialTOML := `listen = "127.0.0.1:8765"
public_url = "https://hub.example.com"
socket_dir = ` + `"` + sockDir + `"` + `
state_path = ` + `"` + filepath.Join(dir, "state.json") + `"` + `
allow_users = ["alice"]
min_uid = 1000
wake_timeout_sec = 5

[tokens]
tok-alice = "alice"
`
	if err := os.WriteFile(cfgPath, []byte(initialTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	hcfg, err := hub.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	const immutableToken = "immutable_proxy_token_0123456789"
	hcfg.TrustedProxyToken = immutableToken
	hcfg.LookupUID = func(string) (int, error) { return 1001, nil }
	hcfg.DisableWake = true
	srv, err := hub.New(hcfg)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	// Reload with updated wake_timeout_sec and still no token in TOML; token must remain intact.
	reloadedTOML := strings.Replace(initialTOML, "wake_timeout_sec = 5", "wake_timeout_sec = 9", 1)
	if err := os.WriteFile(cfgPath, []byte(reloadedTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if gotToken != immutableToken {
		t.Fatalf("proxy token after ReloadConfig = %q, want %q", gotToken, immutableToken)
	}

	// Confirm TOML encoding omits TrustedProxyToken and ManageUser never persists it to hub.toml.
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(hcfg); err != nil {
		t.Fatalf("encode config: %v", err)
	}
	if strings.Contains(strings.ToLower(encoded.String()), "trusted_proxy_token") || strings.Contains(encoded.String(), immutableToken) {
		t.Fatalf("TrustedProxyToken leaked into TOML encoding:\n%s", encoded.String())
	}
	if _, err := hub.ManageUser(cfgPath, "add-user", "bob"); err != nil {
		t.Fatalf("ManageUser(add-user): %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "trusted_proxy_token") || strings.Contains(string(raw), immutableToken) {
		t.Fatalf("TrustedProxyToken leaked into hub.toml after ManageUser:\n%s", string(raw))
	}
	// Verify ReloadConfig also works cleanly after ManageUser rewrite.
	if err := srv.ReloadConfig(cfgPath); err != nil {
		t.Fatalf("ReloadConfig after ManageUser: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotToken != immutableToken {
		t.Fatalf("after ManageUser reload: status=%d token=%q", rec.Code, gotToken)
	}
}

func TestReapIdleHealthCheckSetsLoopbackHostAndRequiresOK(t *testing.T) {
	t.Run("reaps idle worker when gateway healthz returns 200 for Host 127.0.0.1", func(t *testing.T) {
		sockDir := t.TempDir()
		aliceDir := filepath.Join(sockDir, "alice")
		if err := os.MkdirAll(aliceDir, 0o750); err != nil {
			t.Fatal(err)
		}
		sockPath := filepath.Join(aliceDir, hub.SocketFilename)

		gw, err := gateway.New(gateway.Config{
			Root:         t.TempDir(),
			PublicURL:    "https://hub.example.com",
			TrustedProxy: true,
			UnixSocket:   sockPath,
			Health: func(context.Context) (any, error) {
				return map[string]any{"ok": true, "pty_active": 0}, nil
			},
		})
		if err != nil {
			t.Fatalf("gateway.New: %v", err)
		}
		defer gw.Close()

		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		defer ln.Close()

		var gotHost atomic.Value
		worker := &http.Server{
			ConnContext: gateway.ConnContext,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/healthz" {
					gotHost.Store(r.Host)
					if r.Host != "127.0.0.1" {
						http.Error(w, "Invalid Host", http.StatusForbidden)
						return
					}
				}
				gw.ServeHTTP(w, r)
			}),
		}
		go func() { _ = worker.Serve(ln) }()
		defer worker.Close()

		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		var stopped []string
		cfg := hub.DefaultConfig()
		cfg.SocketDir = sockDir
		cfg.AllowUsers = []string{"alice"}
		cfg.Tokens = map[string]string{"tok-alice": "alice"}
		cfg.IdleTimeoutMin = 1
		cfg.LookupUID = func(string) (int, error) { return 1001, nil }
		cfg.DisableWake = true
		cfg.Now = func() time.Time { return now }
		cfg.StopUser = func(_ context.Context, username string) error {
			stopped = append(stopped, username)
			return nil
		}
		srv, err := hub.New(cfg)
		if err != nil {
			t.Fatalf("hub.New: %v", err)
		}

		// Trigger proxyFor via an authenticated /mcp request to record lastActive["alice"].
		mcpReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"hub-test","version":"1"}}}`))
		mcpReq.Header.Set("Authorization", "Bearer tok-alice")
		mcpReq.Header.Set("Content-Type", "application/json")
		mcpReq.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, mcpReq)
		if rec.Code != http.StatusOK {
			t.Fatalf("mcp status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}

		now = now.Add(2 * time.Minute)
		reaped := srv.ReapIdle(context.Background())
		if got, _ := gotHost.Load().(string); got != "127.0.0.1" {
			t.Fatalf("healthz Host = %q, want %q", got, "127.0.0.1")
		}
		if len(reaped) != 1 || reaped[0] != "alice" || len(stopped) != 1 || stopped[0] != "alice" {
			t.Fatalf("reaped=%v stopped=%v, want [alice]", reaped, stopped)
		}
	})

	t.Run("does not reap worker when healthz returns non-200 even with zero pty_active", func(t *testing.T) {
		sockDir := t.TempDir()
		aliceDir := filepath.Join(sockDir, "alice")
		if err := os.MkdirAll(aliceDir, 0o750); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(aliceDir, hub.SocketFilename))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"pty_active":0}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		})}
		go func() { _ = worker.Serve(ln) }()
		defer worker.Close()

		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		var stopped []string
		cfg := hub.DefaultConfig()
		cfg.SocketDir = sockDir
		cfg.AllowUsers = []string{"alice"}
		cfg.Tokens = map[string]string{"tok-alice": "alice"}
		cfg.IdleTimeoutMin = 1
		cfg.LookupUID = func(string) (int, error) { return 1001, nil }
		cfg.DisableWake = true
		cfg.Now = func() time.Time { return now }
		cfg.StopUser = func(_ context.Context, username string) error {
			stopped = append(stopped, username)
			return nil
		}
		srv, err := hub.New(cfg)
		if err != nil {
			t.Fatalf("hub.New: %v", err)
		}

		mcpReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(`{}`))
		mcpReq.Header.Set("Authorization", "Bearer tok-alice")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, mcpReq)
		if rec.Code != http.StatusOK {
			t.Fatalf("mcp status = %d, want 200", rec.Code)
		}

		now = now.Add(2 * time.Minute)
		reaped := srv.ReapIdle(context.Background())
		if len(reaped) != 0 || len(stopped) != 0 {
			t.Fatalf("expected non-200 healthz to skip reap, got reaped=%v stopped=%v", reaped, stopped)
		}
	})
}
