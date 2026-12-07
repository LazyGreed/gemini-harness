package hub

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHubRoutesAndIsolatesPerUser(t *testing.T) {
	sockDir := t.TempDir()
	aliceDir := filepath.Join(sockDir, "alice")
	if err := os.MkdirAll(aliceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	aliceSock := filepath.Join(aliceDir, socketFilename)
	ln, err := net.Listen("unix", aliceSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotPrincipal string
	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPrincipal = r.Header.Get(principalHeader)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"worker":"alice"}`))
	})}
	go func() { _ = worker.Serve(ln) }()
	defer worker.Close()

	cfg := DefaultConfig()
	cfg.SocketDir = sockDir
	cfg.AllowUsers = []string{"alice", "bob"}
	cfg.Tokens = map[string]string{
		"tok-alice": "alice",
		"tok-bob":   "bob",
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.lookupUID = func(username string) (int, error) {
		if username == "alice" {
			return 1001, nil
		}
		if username == "bob" {
			return 500, nil // below min_uid
		}
		return 0, nil
	}
	srv.wakeUser = nil

	// 1. Health check
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d", rec.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || health["ok"] != true {
		t.Fatalf("unexpected healthz: %s", rec.Body.String())
	}

	// 2. Unauthenticated rejected
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 3. Alice routed cleanly with hub:alice principal
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set(principalHeader, "spoofed:root")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"worker":"alice"`) {
		t.Fatalf("unexpected alice response: %d %s", rec.Code, rec.Body.String())
	}
	if gotPrincipal != "hub:alice" {
		t.Fatalf("expected hub:alice principal, got %q", gotPrincipal)
	}

	// 4. Bob below min_uid rejected
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer tok-bob")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for uid<1000, got %d", rec.Code)
	}
}

func TestHubRejectsRootInConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AllowUsers = []string{"root"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected root in allow_users to be rejected")
	}
}

func TestInstallSystemWritesHardenedUnits(t *testing.T) {
	prefix := t.TempDir()
	res, err := InstallSystem(SystemInstallOptions{
		Prefix:     prefix,
		AllowUsers: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	workerBytes, err := os.ReadFile(res.WorkerUnit)
	if err != nil {
		t.Fatal(err)
	}
	worker := string(workerBytes)
	for _, want := range []string{"User=%i", "ProtectHome=tmpfs", "BindPaths=/home/%i", "--unix-socket", "--trusted-proxy"} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker unit missing %q:\n%s", want, worker)
		}
	}
	_ = context.Background()
}
