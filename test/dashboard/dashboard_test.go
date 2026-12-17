package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/dashboard"
)

type fakeController struct {
	mu      sync.Mutex
	stopped bool
	ch      chan struct{}
}

func newFakeController() *fakeController {
	return &fakeController{ch: make(chan struct{})}
}

func (f *fakeController) EmergencyStop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.stopped {
		f.stopped = true
		close(f.ch)
	}
}

func (f *fakeController) ClearEmergencyStop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped {
		f.stopped = false
		f.ch = make(chan struct{})
	}
}

func (f *fakeController) IsStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

func (f *fakeController) StoppedChan() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ch
}

func TestControlCenterSPASubpaths(t *testing.T) {
	const host = "127.0.0.1:8765"
	ctrl := newFakeController()
	dash, err := dashboard.NewWithActions(host, ctrl, func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test", WorkspaceRoot: "/tmp/ws"}
	}, &dashboard.Actions{})
	if err != nil {
		t.Fatalf("NewWithActions: %v", err)
	}

	subpaths := []string{"/", "/overview", "/projects", "/jobs", "/extensions", "/connections", "/settings", "/teamboard"}
	for _, p := range subpaths {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+p, nil)
		req.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", p, w.Code)
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("GET %s: expected text/html Content-Type, got %q", p, ct)
		}
		body := w.Body.String()
		if !strings.Contains(body, `src="/app.js"`) || !strings.Contains(body, `id="page-settings"`) {
			t.Fatalf("GET %s: expected Control Center SPA shell HTML", p)
		}
	}

	// Non-GET on SPA subpath must return 405.
	postReq := httptest.NewRequest(http.MethodPost, "http://"+host+"/settings", nil)
	postReq.RemoteAddr = "127.0.0.1:54321"
	postW := httptest.NewRecorder()
	dash.ServeHTTP(postW, postReq)
	if postW.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /settings: expected 405, got %d", postW.Code)
	}

	// Unknown paths must still return 404.
	for _, p := range []string{"/unknown", "/settings/extra", "/api/does-not-exist"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+p, nil)
		req.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404, got %d", p, w.Code)
		}
	}

	// /api/* routes remain JSON.
	apiReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/overview", nil)
	apiReq.RemoteAddr = "127.0.0.1:54321"
	apiW := httptest.NewRecorder()
	dash.ServeHTTP(apiW, apiReq)
	if apiW.Code != http.StatusOK {
		t.Fatalf("GET /api/overview: expected 200, got %d", apiW.Code)
	}
	if ct := apiW.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("GET /api/overview: expected application/json, got %q", ct)
	}

	// /app.js must inspect window.location.pathname for direct SPA subpath navigation.
	jsReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/app.js", nil)
	jsReq.RemoteAddr = "127.0.0.1:54321"
	jsW := httptest.NewRecorder()
	dash.ServeHTTP(jsW, jsReq)
	if jsW.Code != http.StatusOK || !strings.Contains(jsW.Body.String(), "location.pathname") {
		t.Fatalf("GET /app.js: expected 200 with location.pathname SPA routing")
	}
}

func TestEmergencyClearEndpointSecurityAndRecovery(t *testing.T) {
	const host = "127.0.0.1:8765"
	ctrl := newFakeController()
	clearCalls := 0
	dash, err := dashboard.NewWithActions(host, ctrl, func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test"}
	}, &dashboard.Actions{
		ClearEmergencyStop: func(context.Context) (any, error) {
			clearCalls++
			ctrl.ClearEmergencyStop()
			return map[string]any{"ok": true, "emergency_stop": false}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewWithActions: %v", err)
	}
	token := dash.Token()

	post := func(path, remoteAddr, origin, csrf string, extraHeaders map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://"+host+path, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		return w
	}

	// Engage emergency stop locally.
	if w := post("/emergency-stop", "127.0.0.1:54321", "http://"+host, token, nil); w.Code != http.StatusOK {
		t.Fatalf("POST /emergency-stop: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !ctrl.IsStopped() {
		t.Fatalf("expected controller stopped after /emergency-stop")
	}

	// Missing CSRF token must be forbidden.
	if w := post("/api/emergency/clear", "127.0.0.1:54321", "http://"+host, "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF: expected 403, got %d", w.Code)
	}
	// Wrong Origin must be forbidden.
	if w := post("/api/emergency/clear", "127.0.0.1:54321", "http://evil.example", token, nil); w.Code != http.StatusForbidden {
		t.Fatalf("wrong Origin: expected 403, got %d", w.Code)
	}
	// Remote peer IP must be forbidden.
	if w := post("/api/emergency/clear", "203.0.113.10:54321", "http://"+host, token, nil); w.Code != http.StatusForbidden {
		t.Fatalf("remote peer: expected 403, got %d", w.Code)
	}
	// Forwarded proxy request must be forbidden.
	if w := post("/api/emergency/clear", "127.0.0.1:54321", "http://"+host, token, map[string]string{"X-Forwarded-For": "203.0.113.10"}); w.Code != http.StatusForbidden {
		t.Fatalf("forwarded request: expected 403, got %d", w.Code)
	}
	if clearCalls != 0 || !ctrl.IsStopped() {
		t.Fatalf("blocked requests must not clear emergency stop (clearCalls=%d, stopped=%v)", clearCalls, ctrl.IsStopped())
	}

	// Local operator with valid Origin and CSRF clears emergency stop.
	w := post("/api/emergency/clear", "127.0.0.1:54321", "http://"+host, token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("local POST /api/emergency/clear: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["ok"] != true || resp["stopped"] != false {
		t.Fatalf("unexpected clear response: %#v", resp)
	}
	if clearCalls != 1 || ctrl.IsStopped() {
		t.Fatalf("expected controller cleared once, clearCalls=%d stopped=%v", clearCalls, ctrl.IsStopped())
	}
}
