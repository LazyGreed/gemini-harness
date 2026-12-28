package gateway_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestTrustedProxyRequiresUnixSocketProvenanceWhenNoToken(t *testing.T) {
	srv, err := gateway.New(gateway.Config{
		Root:         t.TempDir(),
		PublicURL:    "http://127.0.0.1:8080",
		TrustedProxy: true,
		UnixSocket:   "/tmp/test-mcp.sock",
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer srv.Close()

	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", bytes.NewBufferString(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Harness-Principal", "admin")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Unix-socket provenance, got %d: %s", rec.Code, rec.Body.String())
	}

	sock := filepath.Join(t.TempDir(), "mcp.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	httpSrv := &http.Server{Handler: srv, ConnContext: gateway.ConnContext}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
	unixReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	unixReq.Header.Set("Content-Type", "application/json")
	unixReq.Header.Set("Accept", "application/json, text/event-stream")
	unixReq.Header.Set("X-Harness-Principal", "hub:alice")
	resp, err := client.Do(unixReq)
	if err != nil {
		t.Fatalf("unix Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 over Unix socket with ConnContext, got %d", resp.StatusCode)
	}
}

func TestTrustedProxyTokenValidation(t *testing.T) {
	const proxyToken = "secret_proxy_token_0123456789abc"
	srv, err := gateway.New(gateway.Config{
		Root:              t.TempDir(),
		PublicURL:         "http://127.0.0.1:8080",
		TrustedProxy:      true,
		TrustedProxyToken: proxyToken,
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer srv.Close()

	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`

	for _, tc := range []struct {
		name       string
		tokens     []string
		principals []string
		want       int
	}{
		{name: "missing", want: http.StatusUnauthorized},
		{name: "wrong", tokens: []string{"wrong_proxy_token_0123456789abcd"}, want: http.StatusUnauthorized},
		{name: "short_mismatch", tokens: []string{"sec"}, want: http.StatusUnauthorized},
		{name: "long_mismatch", tokens: []string{proxyToken + "_extended_suffix"}, want: http.StatusUnauthorized},
		{name: "whitespace_padded", tokens: []string{" " + proxyToken + " "}, want: http.StatusUnauthorized},
		{name: "duplicate_valid_and_bad", tokens: []string{proxyToken, "wrong_proxy_token_0123456789abcd"}, want: http.StatusUnauthorized},
		{name: "duplicate_both_valid", tokens: []string{proxyToken, proxyToken}, want: http.StatusUnauthorized},
		{name: "duplicate_principal", tokens: []string{proxyToken}, principals: []string{"hub:alice", "hub:admin"}, want: http.StatusUnauthorized},
		{name: "duplicate_identical_principal", tokens: []string{proxyToken}, principals: []string{"hub:alice", "hub:alice"}, want: http.StatusUnauthorized},
		{name: "single_principal", tokens: []string{proxyToken}, principals: []string{"hub:alice"}, want: http.StatusOK},
		{name: "valid", tokens: []string{proxyToken}, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", bytes.NewBufferString(initBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			for _, tok := range tc.tokens {
				req.Header.Add("X-Harness-Proxy-Token", tok)
			}
			for _, p := range tc.principals {
				req.Header.Add("X-Harness-Principal", p)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestTrustedProxyDuplicatePrincipalRejectedOnUnixSocket(t *testing.T) {
	srv, err := gateway.New(gateway.Config{
		Root:         t.TempDir(),
		PublicURL:    "http://127.0.0.1:8080",
		TrustedProxy: true,
		UnixSocket:   "/tmp/test-mcp.sock",
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer srv.Close()

	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	req = req.WithContext(gateway.WithUnixSocketConn(req.Context()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Add("X-Harness-Principal", "hub:alice")
	req.Header.Add("X-Harness-Principal", "hub:admin")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for duplicate X-Harness-Principal, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestTrustedProxyInvalidTokenRejected(t *testing.T) {
	valid32 := "abcdefghijklmnopqrstuvwxyz012345"
	validHex64 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validBase64URL := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmn-_0"
	for _, tc := range []struct {
		name    string
		trusted bool
		sock    string
		token   string
		wantErr bool
	}{
		{name: "trusted_with_sock_spaces", trusted: true, sock: "/tmp/test-mcp.sock", token: "   ", wantErr: true},
		{name: "trusted_no_sock_tabs_newlines", trusted: true, token: "\t\n ", wantErr: true},
		{name: "untrusted_spaces", trusted: false, token: "   ", wantErr: true},
		{name: "short_single_char_rejected", trusted: true, token: "x", wantErr: true},
		{name: "short_31_bytes_rejected", trusted: true, token: valid32[:31], wantErr: true},
		{name: "dot_rejected", trusted: true, token: valid32[:15] + "." + valid32[16:], wantErr: true},
		{name: "comma_rejected", trusted: true, token: valid32[:15] + "," + valid32[16:], wantErr: true},
		{name: "semicolon_rejected", trusted: true, token: valid32[:15] + ";" + valid32[16:], wantErr: true},
		{name: "internal_space_rejected", trusted: true, token: valid32[:15] + " " + valid32[16:], wantErr: true},
		{name: "slash_rejected", trusted: true, token: valid32[:15] + "/" + valid32[16:], wantErr: true},
		{name: "empty_with_sock_allowed", trusted: true, sock: "/tmp/test-mcp.sock", token: "", wantErr: false},
		{name: "exact_32_bytes_allowed", trusted: true, token: valid32, wantErr: false},
		{name: "hex_64_bytes_allowed", trusted: true, token: validHex64, wantErr: false},
		{name: "base64url_allowed", trusted: true, token: validBase64URL, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := gateway.New(gateway.Config{
				Root:              t.TempDir(),
				PublicURL:         "http://127.0.0.1:8080",
				TrustedProxy:      tc.trusted,
				UnixSocket:        tc.sock,
				TrustedProxyToken: tc.token,
			})
			if srv != nil {
				defer srv.Close()
			}
			if tc.wantErr && err == nil {
				t.Fatalf("expected error from gateway.New, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error from gateway.New: %v", err)
			}
		})
	}
}

func TestTrustedProxyTokenOverridesUnixSocketFallback(t *testing.T) {
	const strictToken = "strict_proxy_token_0123456789abc"
	sock := filepath.Join(t.TempDir(), "mcp.sock")
	srv, err := gateway.New(gateway.Config{
		Root:              t.TempDir(),
		PublicURL:         "http://127.0.0.1:8080",
		TrustedProxy:      true,
		UnixSocket:        sock,
		TrustedProxyToken: strictToken,
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer srv.Close()

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	httpSrv := &http.Server{Handler: srv, ConnContext: gateway.ConnContext}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`

	noTokReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	noTokReq.Header.Set("Content-Type", "application/json")
	noTokReq.Header.Set("Accept", "application/json, text/event-stream")
	noTokResp, err := client.Do(noTokReq)
	if err != nil {
		t.Fatalf("unix Do without token: %v", err)
	}
	defer noTokResp.Body.Close()
	if noTokResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 over Unix socket without token, got %d", noTokResp.StatusCode)
	}

	withTokReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	withTokReq.Header.Set("Content-Type", "application/json")
	withTokReq.Header.Set("Accept", "application/json, text/event-stream")
	withTokReq.Header.Set("X-Harness-Proxy-Token", strictToken)
	withTokResp, err := client.Do(withTokReq)
	if err != nil {
		t.Fatalf("unix Do with token: %v", err)
	}
	defer withTokResp.Body.Close()
	if withTokResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 over Unix socket with matching token, got %d", withTokResp.StatusCode)
	}
}

func TestTrustedProxyHostEnforcedOnMCP(t *testing.T) {
	const proxyToken = "secret_proxy_token_0123456789abc"
	srv, err := gateway.New(gateway.Config{
		Root:              t.TempDir(),
		PublicURL:         "http://127.0.0.1:8080",
		TrustedProxy:      true,
		TrustedProxyToken: proxyToken,
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer srv.Close()

	for _, tc := range []struct {
		method string
		path   string
		host   string
		auth   bool
		origin string
	}{
		{http.MethodGet, "/healthz", "evil.example", true, ""},
		{http.MethodGet, "/healthz", "unix", true, ""},
		{http.MethodPost, "/register", "evil.example", true, ""},
		{http.MethodGet, "/authorize", "evil.example", true, ""},
		{http.MethodGet, "/oauth/consent", "evil.example", true, ""},
		{http.MethodPost, "/token", "evil.example", true, ""},
		{http.MethodPost, "/revoke", "evil.example", true, ""},
		{http.MethodPost, "/mcp/", "evil.example", true, ""},
		{http.MethodGet, "/mcp", "evil.example", false, ""},
		{http.MethodPost, "/mcp", "evil.example", false, ""},
		{http.MethodDelete, "/mcp", "evil.example", false, ""},
		{http.MethodOptions, "/mcp", "evil.example", false, "https://chatgpt.com"},
		{http.MethodPost, "/mcp", "unix", true, ""},
	} {
		name := tc.method + "_" + tc.path + "_" + tc.host
		if !tc.auth {
			name += "_unauth"
		}
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, nil)
			req.Host = tc.host
			if tc.auth {
				req.Header.Set("X-Harness-Proxy-Token", proxyToken)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
				req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for %s %s Host=%s, got %d: %s", tc.method, tc.path, tc.host, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("unexpected CORS header Access-Control-Allow-Origin=%q on rejected Host", got)
			}
		})
	}

	healthReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/healthz", nil)
	healthRec := httptest.NewRecorder()
	srv.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback /healthz, got %d: %s", healthRec.Code, healthRec.Body.String())
	}

	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`
	mcpReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpReq.Header.Set("X-Harness-Proxy-Token", proxyToken)
	mcpRec := httptest.NewRecorder()
	srv.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for trusted-proxy /mcp with Host=127.0.0.1, got %d: %s", mcpRec.Code, mcpRec.Body.String())
	}

	// Verify trusted-proxy /mcp ignores stateFile removal (no unauth or trusted-proxy disk stat).
	creds, err := srv.Credentials()
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	if err := os.Remove(creds["oauth_state_path"]); err != nil {
		t.Fatalf("remove oauth state file: %v", err)
	}
	unauthReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthReq.Header.Set("Accept", "application/json, text/event-stream")
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth /mcp with loopback Host, got %d: %s", unauthRec.Code, unauthRec.Body.String())
	}
	authedAfterRemove := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(initBody))
	authedAfterRemove.Header.Set("Content-Type", "application/json")
	authedAfterRemove.Header.Set("Accept", "application/json, text/event-stream")
	authedAfterRemove.Header.Set("X-Harness-Proxy-Token", proxyToken)
	authedAfterRemoveRec := httptest.NewRecorder()
	srv.ServeHTTP(authedAfterRemoveRec, authedAfterRemove)
	if authedAfterRemoveRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for trusted-proxy /mcp without oauth state file, got %d: %s", authedAfterRemoveRec.Code, authedAfterRemoveRec.Body.String())
	}
}
