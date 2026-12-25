package gateway_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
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
	unixReq, err := http.NewRequest(http.MethodPost, "http://unix/mcp", bytes.NewBufferString(initBody))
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
	srv, err := gateway.New(gateway.Config{
		Root:              t.TempDir(),
		PublicURL:         "http://127.0.0.1:8080",
		TrustedProxy:      true,
		TrustedProxyToken: "secret-proxy-token",
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer srv.Close()

	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`

	for _, tc := range []struct {
		name string
		tok  string
		want int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"wrong", "bad-token", http.StatusUnauthorized},
		{"valid", "secret-proxy-token", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", bytes.NewBufferString(initBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.tok != "" {
				req.Header.Set("X-Harness-Proxy-Token", tc.tok)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, rec.Code, rec.Body.String())
			}
		})
	}
}
