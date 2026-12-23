package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/test/testutil"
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

	// 1. Static assets & 7-page HTML shell.
	htmlResp := doJSON(http.MethodGet, "/", nil, "", "", "")
	if htmlResp.Code != 200 || strings.Contains(htmlResp.Body.String(), "<script>") {
		t.Fatalf("unexpected / response %d", htmlResp.Code)
	}
	for _, id := range []string{"page-overview", "page-projects", "page-jobs", "page-extensions", "page-connections", "page-settings", "page-teamboard", "mode-pill", "Sandbox (bwrap)"} {
		if !strings.Contains(htmlResp.Body.String(), id) {
			t.Errorf("missing %q in Control Center HTML", id)
		}
	}
	cssResp := doJSON(http.MethodGet, "/styles.css", nil, "", "", "")
	if cssResp.Code != 200 || !strings.Contains(cssResp.Body.String(), "--bg-ground: #F5F6F3") {
		t.Fatalf("unexpected /styles.css response %d", cssResp.Code)
	}

	// 2. All read APIs succeed.
	for _, ep := range []string{"/api/overview", "/api/projects", "/api/jobs", "/api/extensions", "/api/connections", "/api/settings", "/api/teamboard"} {
		r := doJSON(http.MethodGet, ep, nil, "", "", "")
		if r.Code != 200 {
			t.Fatalf("GET %s returned %d: %s", ep, r.Code, r.Body.String())
		}
	}

	// 3. Settings exposes all 40 keys (34 active when desktop is hidden), previews, saves live & restart-required, rejects invalid & stale revision.
	setResp := doJSON(http.MethodGet, "/api/settings", nil, "", "", "")
	var snap map[string]any
	if err := json.Unmarshal(setResp.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if int(snap["key_count"].(float64)) != 34 {
		t.Fatalf("expected 34 active keys in /api/settings, got %v", snap["key_count"])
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

	// Valid patch: allow_git (live) + execution_mode & max_output_chars (restart-required).
	goodSave := doJSON(http.MethodPost, "/api/settings/save", map[string]any{
		"revision": rev,
		"patch":    map[string]any{"allow_git": true, "execution_mode": "host", "max_output_chars": 24000},
	}, token, "http://"+host, "")
	if goodSave.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid settings save, got %d: %s", goodSave.Code, goodSave.Body.String())
	}
	if !strings.Contains(goodSave.Body.String(), `"execution_mode"`) {
		t.Fatalf("expected restart_required to include execution_mode, got: %s", goodSave.Body.String())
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
	testutil.WaitUntil(t, 4*time.Second, "job log output", func() bool {
		lr := doJSON(http.MethodGet, "/api/job/log?id="+jobID+"&tail_lines=50", nil, "", "", "")
		if lr.Code != 200 {
			return false
		}
		_ = json.Unmarshal(lr.Body.Bytes(), &logBody)
		tail, _ := logBody["tail"].(string)
		return strings.Contains(tail, "hello-control-center")
	})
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

func TestTeamBoardEndpointsAndCSRF(t *testing.T) {
	const host = "127.0.0.1:8766"
	snapshot := func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test"}
	}

	doJSON := func(d *dashboard.Dashboard, method, path string, body any, csrf, origin, remote string) *httptest.ResponseRecorder {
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
		d.ServeHTTP(w, req)
		return w
	}

	// 1. Nil actions returns graceful disabled state on GET and 503 on POST.
	disabledDash, err := dashboard.NewWithActions(host, nil, snapshot, &dashboard.Actions{})
	if err != nil {
		t.Fatal(err)
	}
	getDis := doJSON(disabledDash, http.MethodGet, "/api/teamboard", nil, "", "", "")
	if getDis.Code != http.StatusOK {
		t.Fatalf("expected 200 on disabled GET /api/teamboard, got %d", getDis.Code)
	}
	var disPayload map[string]any
	if err := json.Unmarshal(getDis.Body.Bytes(), &disPayload); err != nil {
		t.Fatal(err)
	}
	if enabled, _ := disPayload["enabled"].(bool); enabled {
		t.Fatalf("expected enabled=false when TeamBoard action is nil, got %+v", disPayload)
	}
	for _, ep := range []string{"/api/teamboard/post", "/api/teamboard/revoke-claim", "/api/teamboard/revoke-member"} {
		resp := doJSON(disabledDash, http.MethodPost, ep, map[string]any{"board": "main"}, disabledDash.Token(), "http://"+host, "")
		if resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on %s when action is nil, got %d", ep, resp.Code)
		}
	}

	// 2. Active actions handle GET and CSRF-protected POST endpoints.
	var posted, revokedClaim, revokedMember map[string]any
	dash, err := dashboard.NewWithActions(host, nil, snapshot, &dashboard.Actions{
		TeamBoard: func(context.Context) (any, error) {
			return map[string]any{
				"enabled":      true,
				"boards":       []any{map[string]any{"id": "main"}},
				"participants": []any{map[string]any{"participant_id": "p_1", "handle": "WorkerA"}},
				"messages":     []any{map[string]any{"board": "main", "handle": "WorkerA", "body": "hello"}},
				"claims":       []any{map[string]any{"board": "main", "scope": "path:internal/config", "participant_id": "p_1"}},
			}, nil
		},
		TeamBoardPost: func(_ context.Context, payload map[string]any) (any, error) {
			posted = payload
			return map[string]any{"message_id": "m_1"}, nil
		},
		TeamBoardRevokeClaim: func(_ context.Context, payload map[string]any) (any, error) {
			revokedClaim = payload
			return map[string]any{"revoked": true}, nil
		},
		TeamBoardRevokeMember: func(_ context.Context, payload map[string]any) (any, error) {
			revokedMember = payload
			return map[string]any{"revoked": true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok := dash.Token()

	getOK := doJSON(dash, http.MethodGet, "/api/teamboard", nil, "", "", "")
	if getOK.Code != http.StatusOK || !strings.Contains(getOK.Body.String(), "WorkerA") {
		t.Fatalf("unexpected GET /api/teamboard: code=%d body=%s", getOK.Code, getOK.Body.String())
	}

	// Security checks: wrong CSRF, cross-origin, non-loopback rejected with 403.
	for _, ep := range []string{"/api/teamboard/post", "/api/teamboard/revoke-claim", "/api/teamboard/revoke-member"} {
		if c := doJSON(dash, http.MethodPost, ep, map[string]any{}, "bad-csrf", "http://"+host, "").Code; c != http.StatusForbidden {
			t.Fatalf("expected 403 for bad CSRF on %s, got %d", ep, c)
		}
		if c := doJSON(dash, http.MethodPost, ep, map[string]any{}, tok, "http://evil.example", "").Code; c != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-origin on %s, got %d", ep, c)
		}
		if c := doJSON(dash, http.MethodPost, ep, map[string]any{}, tok, "http://"+host, "203.0.113.9:1234").Code; c != http.StatusForbidden {
			t.Fatalf("expected 403 for non-loopback on %s, got %d", ep, c)
		}
	}

	// Valid POSTs succeed and forward payloads.
	postResp := doJSON(dash, http.MethodPost, "/api/teamboard/post", map[string]any{"board": "main", "body": "operator ping"}, tok, "http://"+host, "")
	if postResp.Code != http.StatusOK || posted["body"] != "operator ping" {
		t.Fatalf("unexpected POST /api/teamboard/post: code=%d posted=%+v", postResp.Code, posted)
	}
	claimResp := doJSON(dash, http.MethodPost, "/api/teamboard/revoke-claim", map[string]any{"board": "main", "scope": "path:internal/config"}, tok, "http://"+host, "")
	if claimResp.Code != http.StatusOK || revokedClaim["scope"] != "path:internal/config" {
		t.Fatalf("unexpected POST /api/teamboard/revoke-claim: code=%d revoked=%+v", claimResp.Code, revokedClaim)
	}
	memResp := doJSON(dash, http.MethodPost, "/api/teamboard/revoke-member", map[string]any{"board": "main", "participant_id": "p_1"}, tok, "http://"+host, "")
	if memResp.Code != http.StatusOK || revokedMember["participant_id"] != "p_1" {
		t.Fatalf("unexpected POST /api/teamboard/revoke-member: code=%d revoked=%+v", memResp.Code, revokedMember)
	}
}

func TestControlCenterUIContractsAndProjectJobCWDMatching(t *testing.T) {
	root := t.TempDir()
	projDir := filepath.Join(root, "alpha-repo")
	subDir := filepath.Join(projDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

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

	const host = "127.0.0.1:8767"
	dash, err := app.NewDashboard(host, true)
	if err != nil {
		t.Fatal(err)
	}
	tok := dash.Token()

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://"+host+path, rdr)
		req.RemoteAddr = "127.0.0.1:54321"
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://"+host)
			req.Header.Set("X-CSRF-Token", tok)
		}
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		return w
	}

	// 1. HTML, CSS, and JS UI/UX layout & filter contracts.
	html := doReq(http.MethodGet, "/", nil).Body.String()
	for _, want := range []string{
		`id="overview-projects-count"`,
		`id="jobs-search"`,
		`<option value="completed">Completed</option>`,
		`<option value="killed">Killed</option>`,
		`<option value="canceled">Canceled</option>`,
		`<option value="timed_out">Timed out</option>`,
		`class="table-wrap table-scroll"`,
		`class="panel jobs-inspector"`,
		`class="grid-2 grid-2-start"`,
		`id="ext-skills-search"`,
		`class="snippet-controls"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("Control Center HTML missing expected UI markup %q", want)
		}
	}
	for _, stale := range []string{
		`<option value="succeeded">`,
		`<option value="cancelled">`,
	} {
		if strings.Contains(html, stale) {
			t.Errorf("Control Center HTML still contains stale status filter %q", stale)
		}
	}
	// Verify Settings action buttons are inside the sticky bar.
	stickyIdx := strings.Index(html, `class="settings-sticky-bar"`)
	reviewIdx := strings.Index(html, `id="btn-settings-review"`)
	if stickyIdx < 0 || reviewIdx < stickyIdx {
		t.Errorf("expected #btn-settings-review inside .settings-sticky-bar (stickyIdx=%d reviewIdx=%d)", stickyIdx, reviewIdx)
	}

	css := doReq(http.MethodGet, "/styles.css", nil).Body.String()
	for _, want := range []string{
		".grid-2-start",
		".table-scroll",
		".jobs-inspector",
		".snippet-controls",
		"position: sticky;",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("Control Center CSS missing expected rule %q", want)
		}
	}

	js := doReq(http.MethodGet, "/app.js", nil).Body.String()
	for _, want := range []string{
		"renderJobLabel",
		`"completed"`,
		"renderJobsTable",
		"renderExtSkills",
		"— (disabled)",
		"/api/jobs/output?id=",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("Control Center JS missing expected helper/status %q", want)
		}
	}

	// 2. Backend /api/projects matches jobs by CWD subdirectory even when project_id is unset.
	upsert := doReq(http.MethodPost, "/api/projects/upsert", map[string]any{
		"name":      "alpha-repo",
		"root_path": "alpha-repo",
	})
	if upsert.Code != http.StatusOK {
		t.Fatalf("POST /api/projects/upsert failed: %d %s", upsert.Code, upsert.Body.String())
	}

	startVal, err := app.Jobs().Call(context.Background(), "job_start", map[string]any{
		"command": "echo alpha-cwd-job",
		"cwd":     "alpha-repo/sub",
	})
	if err != nil {
		t.Fatalf("job_start failed: %v", err)
	}
	jobID := startVal.(map[string]any)["id"].(string)

	testutil.WaitUntil(t, 4*time.Second, "project CWD job attribution", func() bool {
		resp := doReq(http.MethodGet, "/api/projects", nil)
		if resp.Code != http.StatusOK {
			return false
		}
		var payload struct {
			Projects []struct {
				Name string           `json:"name"`
				Jobs []map[string]any `json:"jobs"`
			} `json:"projects"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
			return false
		}
		for _, p := range payload.Projects {
			if p.Name != "alpha-repo" {
				continue
			}
			for _, j := range p.Jobs {
				if j["id"] == jobID {
					return true
				}
			}
		}
		return false
	})

	// 3. /api/jobs/output alias serves job output cleanly (avoids ad-blocker /log?id= filters).
	testutil.WaitUntil(t, 4*time.Second, "job output via /api/jobs/output", func() bool {
		resp := doReq(http.MethodGet, "/api/jobs/output?id="+jobID+"&tail_lines=50", nil)
		if resp.Code != http.StatusOK {
			return false
		}
		var out map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			return false
		}
		tail, _ := out["tail"].(string)
		return strings.Contains(tail, "alpha-cwd-job")
	})
}
