package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestControlCenterV031EndpointsSettingsJobLogsAndSecurity(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.AllowGit = false
	cfgPath := filepath.Join(root, ".harness", "config.toml")
	if err := config.WritePreservingMode(cfg, cfgPath); err != nil {
		t.Fatal(err)
	}

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.SetConfigPath(cfgPath)

	const host = "127.0.0.1:8766"
	dash, err := app.NewDashboard(host, true)
	if err != nil {
		t.Fatal(err)
	}
	token := dash.Token()

	doJSON := func(method, path string, body any, csrf, origin, remote string) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://"+host+path, rdr)
		if remote == "" {
			remote = "127.0.0.1:54321"
		}
		req.RemoteAddr = remote
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		return w
	}

	// 1. Static assets & 6-page HTML shell.
	htmlResp := doJSON(http.MethodGet, "/", nil, "", "", "")
	if htmlResp.Code != 200 || strings.Contains(htmlResp.Body.String(), "<script>") {
		t.Fatalf("unexpected / response %d", htmlResp.Code)
	}
	for _, id := range []string{"page-overview", "page-projects", "page-jobs", "page-extensions", "page-connections", "page-settings"} {
		if !strings.Contains(htmlResp.Body.String(), id) {
			t.Errorf("missing page panel %q in Control Center HTML", id)
		}
	}
	cssResp := doJSON(http.MethodGet, "/styles.css", nil, "", "", "")
	if cssResp.Code != 200 || !strings.Contains(cssResp.Body.String(), "--bg-ground: #F5F6F3") {
		t.Fatalf("unexpected /styles.css response %d", cssResp.Code)
	}

	// 2. All read APIs succeed.
	for _, ep := range []string{"/api/overview", "/api/projects", "/api/jobs", "/api/extensions", "/api/connections", "/api/settings"} {
		r := doJSON(http.MethodGet, ep, nil, "", "", "")
		if r.Code != 200 {
			t.Fatalf("GET %s returned %d: %s", ep, r.Code, r.Body.String())
		}
	}

	// 3. Settings exposes all 31 keys, previews, saves live & restart-required, rejects invalid & stale revision.
	setResp := doJSON(http.MethodGet, "/api/settings", nil, "", "", "")
	var snap map[string]any
	if err := json.Unmarshal(setResp.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if int(snap["key_count"].(float64)) != 26 {
		t.Fatalf("expected 26 active host-mode keys in /api/settings, got %v", snap["key_count"])
	}
	rev := snap["revision"].(string)

	// Invalid patch rejected with 422.
	badSave := doJSON(http.MethodPost, "/api/settings/save", map[string]any{
		"revision": rev,
		"patch":    map[string]any{"cdp_url": "https://evil.example.com:9222"},
	}, token, "http://"+host, "")
	if badSave.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for invalid settings patch, got %d: %s", badSave.Code, badSave.Body.String())
	}

	// Valid patch: allow_git (live) + max_output_chars (restart-required).
	goodSave := doJSON(http.MethodPost, "/api/settings/save", map[string]any{
		"revision": rev,
		"patch":    map[string]any{"allow_git": true, "max_output_chars": 24000},
	}, token, "http://"+host, "")
	if goodSave.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid settings save, got %d: %s", goodSave.Code, goodSave.Body.String())
	}
	_, _, _, allowGit := app.Compute().Policy()
	if !allowGit {
		t.Fatalf("expected live-reloadable allow_git=true to apply immediately")
	}

	// Stale revision returns 409 Conflict.
	stale := doJSON(http.MethodPost, "/api/settings/save", map[string]any{
		"revision": rev,
		"patch":    map[string]any{"allow_git": false},
	}, token, "http://"+host, "")
	if stale.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale revision, got %d", stale.Code)
	}

	// 4. Extensions compat check works even with enable_pi_extensions = false.
	compat := doJSON(http.MethodPost, "/api/extensions/compat", map[string]any{}, token, "http://"+host, "")
	if compat.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/extensions/compat when disabled, got %d: %s", compat.Code, compat.Body.String())
	}

	// 5. Job log retrieval returns real output + cursor, and 404 for unknown job.
	startVal, err := app.Jobs().Call(context.Background(), "job_start", map[string]any{
		"name":    "dash-log-test",
		"command": "echo hello-control-center",
	})
	if err != nil {
		t.Fatalf("job_start failed: %v", err)
	}
	jobID := startVal.(map[string]any)["id"].(string)
	var logBody map[string]any
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		lr := doJSON(http.MethodGet, "/api/job/log?id="+jobID+"&tail_lines=50", nil, "", "", "")
		if lr.Code == 200 {
			_ = json.Unmarshal(lr.Body.Bytes(), &logBody)
			if tail, _ := logBody["tail"].(string); strings.Contains(tail, "hello-control-center") {
				break
			}
		}
		time.Sleep(80 * time.Millisecond)
	}
	if tail, _ := logBody["tail"].(string); !strings.Contains(tail, "hello-control-center") {
		t.Fatalf("expected job log tail to contain output, got %+v", logBody)
	}
	missingLog := doJSON(http.MethodGet, "/api/job/log?id=job_nonexistent", nil, "", "", "")
	if missingLog.Code != http.StatusNotFound && missingLog.Code != http.StatusBadRequest {
		t.Fatalf("expected 404/400 for missing job log, got %d", missingLog.Code)
	}

	// 6. Security enforcement: non-loopback & bad CSRF rejected.
	if doJSON(http.MethodGet, "/api/overview", nil, "", "", "203.0.113.10:1234").Code != 403 {
		t.Fatalf("expected 403 for non-loopback RemoteAddr")
	}
	if doJSON(http.MethodPost, "/api/settings/reload", map[string]any{}, "wrong", "http://"+host, "").Code != 403 {
		t.Fatalf("expected 403 for wrong CSRF header")
	}

	// 7. Emergency stop via JSON activates stopped state.
	estop := doJSON(http.MethodPost, "/emergency-stop", map[string]any{}, token, "http://"+host, "")
	if estop.Code != 200 || !app.Dispatch().IsStopped() {
		t.Fatalf("expected emergency stop to succeed, code=%d stopped=%v", estop.Code, app.Dispatch().IsStopped())
	}
}
