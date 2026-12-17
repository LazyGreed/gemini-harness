package dispatch_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestPTYSessionPrunedAndRejectedInSandboxMode(t *testing.T) {
	cfg := config.Default()
	cfg.WorkspaceRoot = t.TempDir()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.ExecutionMode = config.ModeSandbox

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New sandbox: %v", err)
	}
	defer app.Close()

	d := app.Dispatch()
	if _, ok := d.CatalogOperation("pty_session"); ok {
		t.Fatal("expected pty_session to be pruned from catalog in sandbox mode")
	}
	if _, err := d.Call(context.Background(), "act", map[string]any{
		"name": "pty_session",
		"args": map[string]any{"action": "list"},
	}); err == nil {
		t.Fatal("expected pty_session call to be rejected in sandbox mode")
	}

	// Host mode exposes pty_session.
	hostCfg := cfg
	hostCfg.WorkspaceRoot = t.TempDir()
	hostCfg.ExecutionMode = config.ModeHost
	hostApp, err := harness.New(hostCfg, true)
	if err != nil {
		t.Fatalf("harness.New host: %v", err)
	}
	defer hostApp.Close()

	if _, ok := hostApp.Dispatch().CatalogOperation("pty_session"); !ok {
		t.Fatal("expected pty_session in catalog in host mode")
	}
}

func TestBrowserCDPExpandedActionsAndIntentAudit(t *testing.T) {
	cfg := config.Default()
	cfg.AllowBrowserCDP = true
	ops := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(cfg.DefaultTimeoutSec, cfg.ExecutionMode), cfg)

	// Verify DesktopCatalog injects optional intent parameter into cua_* tools.
	cuaOps, err := dispatch.DesktopCatalog(desktop.Names())
	if err != nil {
		t.Fatalf("DesktopCatalog: %v", err)
	}
	if len(cuaOps) == 0 {
		t.Fatal("expected non-empty DesktopCatalog")
	}
	for _, op := range cuaOps {
		arg, ok := op.Arguments["intent"]
		if !ok || arg.Type != "string" || arg.Required {
			t.Fatalf("%s missing optional string intent arg: %+v", op.Name, arg)
		}
		var schema map[string]any
		if err := json.Unmarshal(op.Schema(), &schema); err != nil {
			t.Fatalf("%s invalid schema: %v", op.Name, err)
		}
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["intent"]; !ok {
			t.Fatalf("%s input schema missing intent property", op.Name)
		}
	}

	ops = append(ops, cuaOps...)
	catalog := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		catalog[op.Name] = op
	}
	published := dispatch.ToolSignatures("compact", catalog)
	if len(published) != 6 {
		t.Fatalf("expected 6 compact MCP tools, got %d", len(published))
	}

	auditLog := audit.New(filepath.Join(t.TempDir(), "tool-audit.jsonl"), 1<<20)
	d := dispatch.New(ops, published, map[string]dispatch.CallBackend{
		"cdp": func(_ context.Context, _ string, args map[string]any) (any, error) {
			return map[string]any{"ok": true, "action": args["action"]}, nil
		},
		"desktop": func(_ context.Context, name string, _ map[string]any) (any, error) {
			return map[string]any{"ok": true, "tool": name}, nil
		},
	}, auditLog, nil)

	// Check expanded browser_cdp actions and action-scoped schemas.
	expandedActions := []struct {
		action string
		param  string
	}{
		{"scroll", "delta_y"},
		{"press_key", "key"},
		{"hotkey", "keys"},
		{"go_back", "observe"},
		{"go_forward", "include_screenshot"},
		{"hover", "coord_space"},
		{"double_click", "x"},
		{"right_click", "y"},
		{"drag_and_drop", "end_x"},
		{"wait", "wait_ms"},
		{"run_steps", "steps"},
		{"click", "intent"},
		{"type", "intent"},
	}
	for _, tc := range expandedActions {
		raw, err := d.Call(context.Background(), "describe", map[string]any{
			"name":   "browser_cdp",
			"action": tc.action,
		})
		if err != nil {
			t.Fatalf("describe browser_cdp(%s): %v", tc.action, err)
		}
		wire := toWireMap(t, raw)
		inSchema, _ := wire["input_schema"].(map[string]any)
		props, _ := inSchema["properties"].(map[string]any)
		if _, ok := props[tc.param]; !ok {
			t.Errorf("browser_cdp(%s) schema missing %q: %+v", tc.action, tc.param, props)
		}
		if _, ok := props["intent"]; !ok {
			t.Errorf("browser_cdp(%s) schema missing intent", tc.action)
		}
	}

	// Execute browser_cdp with intent and verify audit log records intent metadata.
	if _, err := d.Call(context.Background(), "act", map[string]any{
		"name": "browser_cdp",
		"args": map[string]any{
			"action":      "click",
			"x":           500,
			"y":           300,
			"coord_space": "normalized",
			"observe":     true,
			"intent":      "submit login form",
		},
	}); err != nil {
		t.Fatalf("browser_cdp click with intent: %v", err)
	}

	// Execute a cua_* tool with intent and verify audit log records intent metadata.
	if _, err := d.Call(context.Background(), "inspect", map[string]any{
		"name": "cua_list_apps",
		"args": map[string]any{
			"intent": "check running desktop apps",
		},
	}); err != nil {
		t.Fatalf("cua_list_apps with intent: %v", err)
	}

	entries, err := auditLog.Recent(20)
	if err != nil {
		t.Fatalf("auditLog.Recent: %v", err)
	}
	var sawCDPIntent, sawCUAIntent bool
	for _, e := range entries {
		if e.Event == "operation" && strings.Contains(e.Tool, "browser_cdp") && strings.Contains(e.Tool, "submit login form") {
			sawCDPIntent = true
		}
		if e.Event == "operation" && strings.Contains(e.Tool, "cua_list_apps") && strings.Contains(e.Tool, "check running desktop apps") {
			sawCUAIntent = true
		}
	}
	if !sawCDPIntent {
		t.Fatalf("expected audit log to record browser_cdp intent, got %+v", entries)
	}
	if !sawCUAIntent {
		t.Fatalf("expected audit log to record cua_list_apps intent, got %+v", entries)
	}
}
