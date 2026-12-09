package dashboard_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestDashboardLivePolicyReloadAndSecurity(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.ExecutionMode = config.ModeSandbox
	cfgPath := filepath.Join(root, ".harness", "config.toml")
	if err := config.Write(cfg, cfgPath, true); err != nil {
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

	doReq := func(method, path, origin, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		return w
	}

	// 1. Page renders cleanly with no literal <script> tag and serves /app.js.
	page := doReq(http.MethodGet, "/", "", "")
	if page.Code != 200 || strings.Contains(page.Body.String(), "<script>") || !strings.Contains(page.Body.String(), "Live Execution Policy") {
		t.Fatalf("unexpected dashboard page %d", page.Code)
	}
	js := doReq(http.MethodGet, "/app.js", "", "")
	if js.Code != 200 || !strings.Contains(js.Body.String(), "EventSource") {
		t.Fatalf("unexpected /app.js response %d", js.Code)
	}

	// 2. Reject invalid CSRF token or missing Origin on /action/policy.
	bad := doReq(http.MethodPost, "/action/policy", "http://"+host, "token=wrong&execution_mode=host")
	if bad.Code != 403 {
		t.Fatalf("expected 403 for wrong token, got %d", bad.Code)
	}
	noOrigin := doReq(http.MethodPost, "/action/policy", "", url.Values{"token": {token}, "execution_mode": {"host"}}.Encode())
	if noOrigin.Code != 403 {
		t.Fatalf("expected 403 for missing origin, got %d", noOrigin.Code)
	}

	// 3. Valid /action/policy switches sandbox -> host live without restart.
	form := url.Values{
		"token":          {token},
		"execution_mode": {"host"},
		"allow_git":      {"1"},
		"allow_network":  {"1"},
		"allow_gpu":      {"1"},
		"cdp_url":        {"http://127.0.0.1:9333"},
	}.Encode()
	okResp := doReq(http.MethodPost, "/action/policy", "http://"+host, form)
	if okResp.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on valid policy update, got %d: %s", okResp.Code, okResp.Body.String())
	}
	mode, allowNet, allowGPU, allowGit := app.Compute().Policy()
	if mode != "host" || !allowNet || !allowGPU || !allowGit || app.CDP().URL() != "http://127.0.0.1:9333" {
		t.Fatalf("live policy update did not apply: mode=%s net=%v gpu=%v git=%v cdp=%s", mode, allowNet, allowGPU, allowGit, app.CDP().URL())
	}

	// 4. Live config reload restores values from config.toml (sandbox).
	if err := os.WriteFile(cfgPath, []byte("execution_mode = \"sandbox\"\nallow_git = false\nallow_network = false\nallow_gpu = true\ncdp_url = \"http://127.0.0.1:9222\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadResp := doReq(http.MethodPost, "/action/reload", "http://"+host, url.Values{"token": {token}}.Encode())
	if reloadResp.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on reload, got %d: %s", reloadResp.Code, reloadResp.Body.String())
	}
	mode, allowNet, allowGPU, allowGit = app.Compute().Policy()
	if mode != "sandbox" || allowNet || !allowGPU || allowGit || app.CDP().URL() != "http://127.0.0.1:9222" {
		t.Fatalf("config reload did not restore policy: mode=%s net=%v gpu=%v git=%v cdp=%s", mode, allowNet, allowGPU, allowGit, app.CDP().URL())
	}

	// 5. Health reflects live mode.
	h, err := app.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.(map[string]any)["execution_mode"] != "sandbox" {
		t.Fatalf("unexpected health execution_mode: %v", h)
	}
}
