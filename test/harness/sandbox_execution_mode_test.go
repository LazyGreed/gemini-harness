package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestSandboxDefaultModeAndRestartOnlyReload(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = false
	cfg.AllowBrowserCDP = true
	cfg.EnablePiExtensions = false

	if cfg.ExecutionMode != config.ModeSandbox {
		t.Fatalf("config.Default().ExecutionMode = %q, want %q", cfg.ExecutionMode, config.ModeSandbox)
	}

	cfgPath := filepath.Join(ws, ".harness", "config.toml")
	if err := config.WritePreservingMode(cfg, cfgPath); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	app, err := harness.New(cfg, false)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	app.SetConfigPath(cfgPath)

	ctx := context.Background()
	if got := app.ExecutionMode(); got != config.ModeSandbox {
		t.Fatalf("app.ExecutionMode() = %q, want %q", got, config.ModeSandbox)
	}

	// Health, workspace_bootstrap, and session_handoff all report execution_mode = "sandbox".
	healthRaw, err := app.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	health := healthRaw.(map[string]any)
	if health["execution_mode"] != "sandbox" {
		t.Fatalf("Health execution_mode = %v, want sandbox", health["execution_mode"])
	}
	if health["desktop_enabled"] != false {
		t.Fatalf("Health desktop_enabled = %v, want false in sandbox mode", health["desktop_enabled"])
	}

	boot := v020Call(t, app, "inspect", "workspace_bootstrap", map[string]any{"full": false})
	if boot["execution_mode"] != "sandbox" {
		t.Fatalf("workspace_bootstrap execution_mode = %v, want sandbox", boot["execution_mode"])
	}

	handoff := v020Call(t, app, "inspect", "session_handoff", map[string]any{"full": false})
	if handoff["execution_mode"] != "sandbox" {
		t.Fatalf("session_handoff execution_mode = %v, want sandbox", handoff["execution_mode"])
	}

	// Dashboard surfaces execution_mode and marks desktop disabled_in_sandbox.
	dashData := app.DashboardData(ctx)
	if dashData.ExecutionMode != "sandbox" {
		t.Fatalf("DashboardData.ExecutionMode = %q, want sandbox", dashData.ExecutionMode)
	}
	const host = "127.0.0.1:8766"
	dash, err := app.NewDashboard(host, true)
	if err != nil {
		t.Fatalf("NewDashboard: %v", err)
	}
	for _, endpoint := range []string{"/api/overview", "/api/connections"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+endpoint, nil)
		req.RemoteAddr = "127.0.0.1:54321"
		rec := httptest.NewRecorder()
		dash.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", endpoint, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode %s: %v", endpoint, err)
		}
		if endpoint == "/api/overview" && payload["execution_mode"] != "sandbox" {
			t.Fatalf("/api/overview execution_mode = %v, want sandbox", payload["execution_mode"])
		}
		if endpoint == "/api/connections" {
			desk, _ := payload["desktop"].(map[string]any)
			if desk["status"] != "disabled_in_sandbox" || desk["enabled"] != false {
				t.Fatalf("/api/connections desktop = %+v, want disabled_in_sandbox", desk)
			}
		}
	}

	// Changing execution_mode in config.toml and calling ReloadConfig / config_reload
	// must NOT hot-swap execution_mode (restart required), while still applying live flags.
	updated := cfg
	updated.ExecutionMode = config.ModeHost
	updated.AllowGit = true
	if err := config.WritePreservingMode(updated, cfgPath); err != nil {
		t.Fatalf("write updated config.toml: %v", err)
	}

	reloadRes := v020Call(t, app, "act", "config_reload", map[string]any{})
	if reloadRes["execution_mode"] != "sandbox" {
		t.Fatalf("config_reload execution_mode = %v, want sandbox (restart-only)", reloadRes["execution_mode"])
	}
	if reloadRes["allow_git"] != true {
		t.Fatalf("config_reload did not live-reload allow_git: %+v", reloadRes)
	}
	if got := app.ExecutionMode(); got != config.ModeSandbox {
		t.Fatalf("app.ExecutionMode() changed live to %q after ReloadConfig", got)
	}
	if mode, _, _, allowGit := app.Compute().Policy(); mode != "sandbox" || !allowGit {
		t.Fatalf("compute policy after ReloadConfig = (mode=%q, allowGit=%v), want (sandbox, true)", mode, allowGit)
	}
}

func TestSandboxHardDisablesDesktopWhileKeepingBrowserCDP(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = config.ModeSandbox
	cfg.DisableDesktop = false
	cfg.AllowBrowserCDP = true
	cfg.EnablePiExtensions = false

	app, err := harness.New(cfg, false)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	// Catalog must prune desktop_manage and all cua_* ops, while keeping browser_cdp.
	var desc struct {
		Operations []dispatch.Operation `json:"operations"`
	}
	if text, isErr := schemaCall(t, app, "describe", map[string]any{}, &desc); isErr {
		t.Fatalf("describe failed: %s", text)
	}
	names := make([]string, len(desc.Operations))
	for i, op := range desc.Operations {
		names[i] = op.Name
		if op.Name == "desktop_manage" || strings.HasPrefix(op.Name, "cua_") {
			t.Fatalf("sandbox catalog leaked desktop/CUA op %q", op.Name)
		}
	}
	if !slices.Contains(names, "browser_cdp") {
		t.Fatalf("sandbox catalog missing browser_cdp when allow_browser_cdp=true: %v", names)
	}

	// DesktopCommand CLI must reject desktop/CUA in sandbox mode.
	var deskOut bytes.Buffer
	exitCode, err := harness.DesktopCommand(context.Background(), cfg, "status", "", &deskOut)
	if exitCode == 0 || err == nil || !strings.Contains(err.Error(), "unavailable in sandbox mode") {
		t.Fatalf("DesktopCommand in sandbox mode = (exit=%d, err=%v), want sandbox rejection", exitCode, err)
	}

	// Doctor must skip desktop in sandbox mode even when disable_desktop=false and noDesktop=false.
	var docOut bytes.Buffer
	_, _ = harness.Doctor(context.Background(), cfg, false, false, &docOut)
	var doc map[string]any
	if err := json.Unmarshal(docOut.Bytes(), &doc); err != nil {
		t.Fatalf("decode Doctor output: %v (raw: %s)", err, docOut.String())
	}
	if doc["execution_mode"] != "sandbox" {
		t.Fatalf("Doctor execution_mode = %v, want sandbox", doc["execution_mode"])
	}
	if desk, _ := doc["desktop"].(map[string]any); desk["skipped"] != true {
		t.Fatalf("Doctor did not skip desktop in sandbox mode: %+v", doc["desktop"])
	}

	// browser_cdp remains callable in sandbox mode when allow_browser_cdp=true.
	cdpRes := v020Call(t, app, "inspect", "browser_cdp", map[string]any{"action": "bridge_status"})
	if cdpRes["ok"] != true {
		t.Fatalf("browser_cdp bridge_status in sandbox mode failed: %+v", cdpRes)
	}
}

func TestSandboxWorkspaceConfinementVsHostMode(t *testing.T) {
	outsideDir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(outsideDir, "go.mod"), "module example.com/outside\n\ngo 1.22\n")
	testutil.WriteFile(t, filepath.Join(outsideDir, "outside.go"), "package outside\n\ntype OutsideToken struct{ Name string }\n")
	testutil.WriteFile(t, filepath.Join(outsideDir, "package.json"), `{"name":"outside-pi-pkg","version":"1.0.0"}`)

	ctx := context.Background()

	// 1. Sandbox mode enforces workspace-root confinement across file_read, semantic_nav, pi_extensions compat, jobs, and rejects codemode.
	sandboxCfg := config.Default()
	sandboxCfg.WorkspaceRoot = t.TempDir()
	sandboxCfg.DisableDesktop = true
	sandboxCfg.EnablePiExtensions = false
	sandboxApp := runtimeFixture(t, sandboxCfg)

	if _, err := sandboxApp.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_read",
		"args": map[string]any{"path": filepath.Join(outsideDir, "outside.go")},
	}); err == nil {
		t.Fatal("expected sandbox file_read to reject outside-workspace path")
	}

	if _, err := sandboxApp.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "symbols", "path": outsideDir, "query": "OutsideToken"},
	}); err == nil {
		t.Fatal("expected sandbox semantic_nav to reject outside-workspace absolute path")
	}

	if _, err := sandboxApp.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "symbols", "path": "../outside", "query": "OutsideToken"},
	}); err == nil {
		t.Fatal("expected sandbox semantic_nav to reject outside-workspace relative traversal")
	}

	escapeLink := filepath.Join(sandboxCfg.WorkspaceRoot, "escape_link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink escape_link: %v", err)
	}
	if _, err := sandboxApp.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "symbols", "path": "escape_link", "query": "OutsideToken"},
	}); err == nil {
		t.Fatal("expected sandbox semantic_nav to reject workspace symlink escaping workspace root")
	}

	if _, err := sandboxApp.CallPiExt(ctx, "pi_extensions", map[string]any{
		"action": "compat",
		"path":   outsideDir,
	}); err == nil {
		t.Fatal("expected sandbox pi_extensions compat to reject outside-workspace path")
	}

	if _, err := sandboxApp.Jobs().Call(ctx, "job_start", map[string]any{
		"name":    "outside-cwd-job",
		"command": "pwd",
		"cwd":     outsideDir,
	}); err == nil {
		t.Fatal("expected sandbox job_start to reject outside-workspace cwd")
	}

	if _, err := sandboxApp.Dispatch().Call(ctx, "act", map[string]any{
		"name": "codemode",
		"args": map[string]any{"language": "python", "code": "print('nope')"},
	}); err == nil || !strings.Contains(err.Error(), `execution_mode = "host"`) {
		t.Fatalf("expected sandbox codemode to require host mode, got %v", err)
	}

	// 2. Host mode allows outside-workspace paths for file_read, semantic_nav, and pi_extensions compat.
	hostCfg := config.Default()
	hostCfg.ExecutionMode = config.ModeHost
	hostCfg.WorkspaceRoot = t.TempDir()
	hostCfg.DisableDesktop = true
	hostCfg.EnablePiExtensions = false
	hostApp := runtimeFixture(t, hostCfg)

	if hostApp.ExecutionMode() != config.ModeHost {
		t.Fatalf("hostApp.ExecutionMode() = %q, want host", hostApp.ExecutionMode())
	}

	readRes := v020Call(t, hostApp, "inspect", "file_read", map[string]any{
		"path": filepath.Join(outsideDir, "outside.go"),
	})
	if content, _ := readRes["content"].(string); !strings.Contains(content, "OutsideToken") {
		t.Fatalf("host file_read outside workspace did not return expected content: %+v", readRes)
	}

	semRes := v020Call(t, hostApp, "inspect", "semantic_nav", map[string]any{
		"action": "symbols",
		"path":   outsideDir,
		"query":  "OutsideToken",
	})
	if semRes["ok"] != true {
		t.Fatalf("host semantic_nav outside workspace failed: %+v", semRes)
	}

	compatRes, err := hostApp.CallPiExt(ctx, "pi_extensions", map[string]any{
		"action": "compat",
		"path":   outsideDir,
	})
	if err != nil {
		t.Fatalf("host pi_extensions compat outside workspace failed: %v", err)
	}
	if m, _ := compatRes.(map[string]any); m["ok"] != true {
		t.Fatalf("unexpected host pi_extensions compat result: %+v", compatRes)
	}

	// Ensure outside file is untouched.
	if _, err := os.Stat(filepath.Join(outsideDir, "outside.go")); err != nil {
		t.Fatalf("outside.go missing: %v", err)
	}
}
