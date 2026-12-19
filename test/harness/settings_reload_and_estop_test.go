package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func doDashJSON(t *testing.T, dash *dashboard.Dashboard, host, method, path string, body any, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://"+host+path, rdr)
	req.RemoteAddr = "127.0.0.1:54321"
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://"+host)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	w := httptest.NewRecorder()
	dash.ServeHTTP(w, req)
	return w
}

func TestSettingsSecretMaskingLiveReload(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.EnableSecretMasking = true

	cfgPath := filepath.Join(root, ".harness", "config.toml")
	if err := config.WritePreservingMode(cfg, cfgPath); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()
	app.SetConfigPath(cfgPath)

	const host = "127.0.0.1:8766"
	dash, err := app.NewDashboard(host, true)
	if err != nil {
		t.Fatalf("NewDashboard: %v", err)
	}
	token := dash.Token()

	// Confirm 34-key active Settings schema count (desktop hidden in sandbox/disabled mode).
	setResp := doDashJSON(t, dash, host, http.MethodGet, "/api/settings", nil, "")
	if setResp.Code != http.StatusOK {
		t.Fatalf("GET /api/settings returned %d: %s", setResp.Code, setResp.Body.String())
	}
	var snap map[string]any
	if err := json.Unmarshal(setResp.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	if got := int(snap["key_count"].(float64)); got != 34 {
		t.Fatalf("expected 34 active Settings keys, got %d", got)
	}

	// Write a workspace file containing a high-confidence secret token.
	rawSecret := "ghp_" + "AaBbCcDdEeFfGgHhIiJjKkLlMmNnOoPp1234"
	secretPath := filepath.Join(root, "secret.env")
	if err := os.WriteFile(secretPath, []byte("GITHUB_TOKEN="+rawSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write secret.env: %v", err)
	}

	readContent := func() string {
		t.Helper()
		res, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
			"name": "file_read",
			"args": map[string]any{"path": "secret.env"},
		})
		if err != nil {
			t.Fatalf("file_read failed: %v", err)
		}
		m, ok := res.(map[string]any)
		if !ok {
			t.Fatalf("unexpected file_read result type %T: %#v", res, res)
		}
		content, _ := m["content"].(string)
		return content
	}

	// 1. Initial read with enable_secret_masking=true must be masked.
	initial := readContent()
	if strings.Contains(initial, rawSecret) {
		t.Fatalf("expected initial file_read output to mask secret, got %q", initial)
	}
	if !strings.Contains(initial, "{{") || !strings.Contains(initial, "}}") {
		t.Fatalf("expected placeholder token in masked output, got %q", initial)
	}

	// 2. Toggle enable_secret_masking=false via POST /api/settings/save (no restart).
	disableResp := doDashJSON(t, dash, host, http.MethodPost, "/api/settings/save", map[string]any{
		"patch": map[string]any{"enable_secret_masking": false},
	}, token)
	if disableResp.Code != http.StatusOK {
		t.Fatalf("POST /api/settings/save (false) returned %d: %s", disableResp.Code, disableResp.Body.String())
	}
	if app.Config().EnableSecretMasking || app.SecretMaskingEnabled() {
		t.Fatalf("expected enable_secret_masking=false immediately after save")
	}

	// Very next file_read must be immediately unmasked without restart.
	unmasked := readContent()
	if !strings.Contains(unmasked, rawSecret) {
		t.Fatalf("expected immediate unmasked file_read after disabling enable_secret_masking, got %q", unmasked)
	}

	// 3. Toggle enable_secret_masking=true via POST /api/settings/save (no restart).
	enableResp := doDashJSON(t, dash, host, http.MethodPost, "/api/settings/save", map[string]any{
		"patch": map[string]any{"enable_secret_masking": true},
	}, token)
	if enableResp.Code != http.StatusOK {
		t.Fatalf("POST /api/settings/save (true) returned %d: %s", enableResp.Code, enableResp.Body.String())
	}
	if !app.Config().EnableSecretMasking || !app.SecretMaskingEnabled() {
		t.Fatalf("expected enable_secret_masking=true immediately after save")
	}

	// Very next file_read must be masked again without restart.
	remasked := readContent()
	if strings.Contains(remasked, rawSecret) {
		t.Fatalf("expected file_read to mask secret again after re-enabling, got %q", remasked)
	}
	if !strings.Contains(remasked, "{{") || !strings.Contains(remasked, "}}") {
		t.Fatalf("expected placeholder token after re-enabling secret masking, got %q", remasked)
	}
}

func TestControlCenterEmergencyStopAndResumeAdmission(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false

	cfgPath := filepath.Join(root, ".harness", "config.toml")
	if err := config.WritePreservingMode(cfg, cfgPath); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()
	app.SetConfigPath(cfgPath)

	const host = "127.0.0.1:8766"
	dash, err := app.NewDashboard(host, true)
	if err != nil {
		t.Fatalf("NewDashboard: %v", err)
	}
	token := dash.Token()

	// 1. Trigger Emergency Stop via dashboard endpoint.
	estopResp := doDashJSON(t, dash, host, http.MethodPost, "/emergency-stop", map[string]any{}, token)
	if estopResp.Code != http.StatusOK {
		t.Fatalf("POST /emergency-stop returned %d: %s", estopResp.Code, estopResp.Body.String())
	}
	if !app.Dispatch().IsStopped() {
		t.Fatalf("expected dispatcher to be stopped after /emergency-stop")
	}
	select {
	case <-app.Dispatch().StoppedChan():
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for emergency stop callback to finish")
	}

	// Mutating MCP act calls must be rejected with ErrEmergencyStop.
	if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo blocked"},
	}); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop on mutating call, got %v", err)
	}

	// Job admission must be paused while emergency stop is active.
	if _, err := app.Jobs().Call(context.Background(), "job_start", map[string]any{
		"name":    "blocked-by-estop",
		"command": "echo should-not-run",
	}); err == nil {
		t.Fatalf("expected job_start to be rejected while admission is paused after emergency stop")
	}

	// Remote principal must remain blocked from resuming admission or clearing emergency stop.
	remoteJobCtx := jobs.WithOwner(context.Background(), "link:remote-client")
	if _, err := app.Jobs().Call(remoteJobCtx, "job_control", map[string]any{"action": "resume_admission"}); err == nil || !strings.Contains(err.Error(), "reserved for local operators") {
		t.Fatalf("expected remote job_control resume_admission to be rejected, got %v", err)
	}
	forwardedReq := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/emergency/clear", bytes.NewReader([]byte(`{}`)))
	forwardedReq.RemoteAddr = "127.0.0.1:54321"
	forwardedReq.Header.Set("Content-Type", "application/json")
	forwardedReq.Header.Set("Origin", "http://"+host)
	forwardedReq.Header.Set("X-CSRF-Token", token)
	forwardedReq.Header.Set("X-Forwarded-For", "203.0.113.10")
	forwardedW := httptest.NewRecorder()
	dash.ServeHTTP(forwardedW, forwardedReq)
	if forwardedW.Code != http.StatusForbidden {
		t.Fatalf("expected forwarded POST /api/emergency/clear to return 403, got %d", forwardedW.Code)
	}
	if !app.Dispatch().IsStopped() {
		t.Fatalf("expected dispatcher to remain stopped after rejected remote clear")
	}

	// 2. Resume job admission and clear in-process kill switch via Control Center /api/jobs/control.
	resumeResp := doDashJSON(t, dash, host, http.MethodPost, "/api/jobs/control", map[string]any{
		"action": "resume_admission",
	}, token)
	if resumeResp.Code != http.StatusOK {
		t.Fatalf("POST /api/jobs/control resume_admission returned %d: %s", resumeResp.Code, resumeResp.Body.String())
	}
	if app.Dispatch().IsStopped() {
		t.Fatalf("expected in-process emergency stop kill switch to be cleared without restart")
	}

	// Mutating MCP act calls must work again immediately without restart.
	actVal, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo recovered-ok"},
	})
	if err != nil {
		t.Fatalf("expected mutating act(shell_exec) to succeed after local clear, got %v", err)
	}
	if m, ok := actVal.(map[string]any); !ok || !strings.Contains(m["stdout"].(string), "recovered-ok") {
		t.Fatalf("unexpected shell_exec output after recovery: %#v", actVal)
	}

	// Job admission must accept new jobs again immediately.
	startVal, err := app.Jobs().Call(context.Background(), "job_start", map[string]any{
		"name":    "after-resume",
		"command": "echo resumed-ok",
	})
	if err != nil {
		t.Fatalf("expected job_start to succeed after resume_admission, got %v", err)
	}
	if id, _ := startVal.(map[string]any)["id"].(string); id == "" {
		t.Fatalf("expected non-empty job id after resume_admission, got %#v", startVal)
	}

	// 3. Re-engage emergency stop and verify dedicated POST /api/emergency/clear restores mutating tools too.
	if w := doDashJSON(t, dash, host, http.MethodPost, "/emergency-stop", map[string]any{}, token); w.Code != http.StatusOK {
		t.Fatalf("second POST /emergency-stop returned %d: %s", w.Code, w.Body.String())
	}
	select {
	case <-app.Dispatch().StoppedChan():
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for second emergency stop callback")
	}
	if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo blocked-again"},
	}); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop after second stop, got %v", err)
	}
	if w := doDashJSON(t, dash, host, http.MethodPost, "/api/emergency/clear", map[string]any{}, token); w.Code != http.StatusOK {
		t.Fatalf("POST /api/emergency/clear returned %d: %s", w.Code, w.Body.String())
	}
	if app.Dispatch().IsStopped() {
		t.Fatalf("expected dispatcher cleared after POST /api/emergency/clear")
	}
	if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo cleared-via-api"},
	}); err != nil {
		t.Fatalf("expected act(shell_exec) to succeed after POST /api/emergency/clear, got %v", err)
	}
}

func TestControlCenterSPASubpathServing(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()

	const host = "127.0.0.1:8766"
	dash, err := app.NewDashboard(host, true)
	if err != nil {
		t.Fatalf("NewDashboard: %v", err)
	}

	resp := doDashJSON(t, dash, host, http.MethodGet, "/settings", nil, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /settings returned %d, want 200", resp.Code)
	}
	if !strings.Contains(resp.Body.String(), `id="page-settings"`) {
		t.Fatalf("GET /settings did not return Control Center SPA HTML")
	}

	notFound := doDashJSON(t, dash, host, http.MethodGet, "/not-a-real-route", nil, "")
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("GET /not-a-real-route returned %d, want 404", notFound.Code)
	}
}
