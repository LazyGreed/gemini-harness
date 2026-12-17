package ui_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
	"github.com/LazyGreed/gemini-harness/internal/teamboard/ui"
)

func TestNewServerRejectsAllowNonLoopbackWithoutAuthToken(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	_, err = ui.NewLocalServer(mgr, ui.ServerOptions{
		Host:             "0.0.0.0:8768",
		AllowNonLoopback: true,
	})
	if err == nil {
		t.Fatal("expected NewLocalServer to reject AllowNonLoopback without AuthToken")
	}
}

func TestAllowNonLoopbackRequiresAuthOnUIAndAPI(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	const opToken = "operator-secret-token-xyz"
	const host = "10.0.0.5:8768"

	srv, err := ui.NewLocalServer(mgr, ui.ServerOptions{
		Host:             host,
		AllowNonLoopback: true,
		AuthToken:        opToken,
	})
	if err != nil {
		t.Fatalf("NewLocalServer: %v", err)
	}

	// 1. Unauthenticated GET / must return 401 and MUST NOT expose CSRF token.
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	req.RemoteAddr = "198.51.100.42:54321"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated GET /, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), srv.Token()) || strings.Contains(rec.Body.String(), "csrf-token") {
		t.Fatal("unauthenticated GET / leaked CSRF token")
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatal("expected WWW-Authenticate header on 401")
	}

	// 2. Unauthenticated GET /api/meta and POST /api/member/add (even with valid CSRF + Origin) must return 401.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/meta", ""},
		{http.MethodGet, "/api/board", ""},
		{http.MethodPost, "/api/member/add", `{"board":"default","principal":"attacker@evil"}`},
	} {
		r := httptest.NewRequest(tc.method, "http://"+host+tc.path, bytes.NewBufferString(tc.body))
		r.RemoteAddr = "198.51.100.42:54321"
		r.Header.Set("Origin", "http://"+host)
		r.Header.Set("X-CSRF-Token", srv.Token())
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: expected 401, got %d", tc.method, tc.path, w.Code)
		}
	}

	// 3. Wrong Bearer token must return 401.
	badReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/meta", nil)
	badReq.RemoteAddr = "198.51.100.42:54321"
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong bearer token, got %d", badRec.Code)
	}

	// 4. Valid Bearer token succeeds on GET / and POST /api/member/add.
	okIdx := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	okIdx.RemoteAddr = "198.51.100.42:54321"
	okIdx.Header.Set("Authorization", "Bearer "+opToken)
	okIdxRec := httptest.NewRecorder()
	srv.ServeHTTP(okIdxRec, okIdx)
	if okIdxRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized GET /, got %d", okIdxRec.Code)
	}
	if !strings.Contains(okIdxRec.Body.String(), srv.Token()) {
		t.Fatal("authorized GET / did not render CSRF token")
	}

	okPost := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/member/add", bytes.NewBufferString(`{"board":"default","principal":"alice@team"}`))
	okPost.RemoteAddr = "198.51.100.42:54321"
	okPost.Header.Set("Authorization", "Bearer "+opToken)
	okPost.Header.Set("Origin", "http://"+host)
	okPost.Header.Set("X-CSRF-Token", srv.Token())
	okPostRec := httptest.NewRecorder()
	srv.ServeHTTP(okPostRec, okPost)
	if okPostRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized POST /api/member/add, got %d: %s", okPostRec.Code, okPostRec.Body.String())
	}

	// 5. Valid Basic Auth succeeds on GET /api/meta.
	basicReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/meta", nil)
	basicReq.RemoteAddr = "198.51.100.42:54321"
	basicReq.SetBasicAuth("operator", opToken)
	basicRec := httptest.NewRecorder()
	srv.ServeHTTP(basicRec, basicReq)
	if basicRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Basic Auth GET /api/meta, got %d", basicRec.Code)
	}
}
