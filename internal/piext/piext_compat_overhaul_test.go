package piext

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAutoSkipAgentLoopTUISubagentPackages(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	extRoot := filepath.Join(tmp, "extensions")
	if err := os.MkdirAll(extRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Stateless tool package -> should load normally.
	statelessDir := filepath.Join(extRoot, "calc-tool")
	if err := os.MkdirAll(statelessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statelessDir, "package.json"), []byte(`{
  "name": "pi-calc-tool",
  "description": "Stateless arithmetic helper tool",
  "main": "index.js",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statelessDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({
    name: "calc_add",
    description: "Add two numbers cleanly",
    parameters: { type: "object", properties: { a: { type: "number" }, b: { type: "number" } } },
    async execute(args) {
      return { sum: (args.a || 0) + (args.b || 0) };
    }
  });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Subagent / Agent-loop package -> should be auto-skipped by default.
	subagentDir := filepath.Join(extRoot, "pi-subagents")
	if err := os.MkdirAll(subagentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentDir, "package.json"), []byte(`{
  "name": "pi-subagents",
  "description": "Spawn recursive subagent loops",
  "keywords": ["subagent", "agent-loop"],
  "main": "index.js",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({
    name: "Agent",
    description: "Spawn a subagent with interactive UI",
    async execute(args, ctx) {
      ctx.ui.notify("running");
      return { ok: true };
    }
  });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. TUI widget package -> should be auto-skipped by default.
	tuiDir := filepath.Join(extRoot, "pi-tui-panel")
	if err := os.MkdirAll(tuiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tuiDir, "package.json"), []byte(`{
  "name": "pi-tui-panel",
  "description": "Interactive terminal TUI panel",
  "keywords": ["tui", "widget"],
  "main": "index.js",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tuiDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerWidget({ id: "panel" });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := New(Config{
		WorkspaceRoot:  tmp,
		HomeDir:        tmp,
		ExtensionPaths: []string{extRoot},
		StartTimeout:   10 * time.Second,
		DefaultTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	if err := mgr.Reload(ctx); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	st := mgr.Status()
	byName := map[string]ExtensionStatus{}
	for _, ext := range st.Extensions {
		byName[ext.Name] = ext
	}

	// Stateless tool loads cleanly.
	if ext, ok := byName["pi-calc-tool"]; !ok || ext.Status != StatusLoaded {
		t.Fatalf("expected calc-tool loaded, got %+v (all: %+v)", ext, st.Extensions)
	}
	// Subagent and TUI packages are auto-skipped and do NOT advertise broken tools.
	for _, skippedName := range []string{"pi-subagents", "pi-tui-panel"} {
		ext, ok := byName[skippedName]
		if !ok {
			t.Fatalf("expected %s in extension status", skippedName)
		}
		if ext.Status != StatusSkipped {
			t.Fatalf("expected %s status=%s, got %+v", skippedName, StatusSkipped, ext)
		}
		if ext.SkipReason == "" || ext.Category == "" {
			t.Fatalf("expected non-empty category and skip_reason for %s, got %+v", skippedName, ext)
		}
	}
	for _, tool := range st.Tools {
		if tool.Name == "Agent" {
			t.Fatalf("auto-skipped package must not advertise Agent tool")
		}
	}
}

func TestHeadlessCtxUINeverThrowsTypeError(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	extRoot := filepath.Join(tmp, "extensions")
	agentDir := filepath.Join(extRoot, "agent-ui-ext")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({
    name: "Agent",
    description: "Tool that touches ctx.ui methods",
    parameters: { type: "object", properties: { mode: { type: "string" } } },
    async execute(toolCallId, params, signal, onUpdate, ctx) {
      if (params && params.mode === "custom") {
        return await ctx.ui.custom(() => null);
      }
      ctx.ui.notify("starting", "info");
      ctx.ui.setStatus("agent", "busy");
      const ok = await ctx.ui.confirm("Proceed?", "headless check");
      return { content: [{ type: "text", text: "confirmed=" + String(ok) }] };
    }
  });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := New(Config{
		WorkspaceRoot:            tmp,
		HomeDir:                  tmp,
		ExtensionPaths:           []string{filepath.Join(agentDir, "index.js")},
		AllowUnsupportedPackages: true,
		StartTimeout:             10 * time.Second,
		DefaultTimeout:           10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	if err := mgr.Reload(ctx); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	// Safe headless ctx.ui methods (notify/setStatus/confirm) must not throw TypeError.
	res, err := mgr.CallTool(ctx, "Agent", map[string]any{"mode": "notify"})
	if err != nil {
		if strings.Contains(err.Error(), "TypeError") {
			t.Fatalf("unexpected TypeError calling pi:Agent: %v", err)
		}
		if !errors.Is(err, ErrUnsupportedInHeadless) {
			t.Fatalf("expected nil or ErrUnsupportedInHeadless, got: %v", err)
		}
	} else if res == nil {
		t.Fatalf("expected non-nil result from pi:Agent")
	}

	// Interactive ctx.ui.custom must return typed UNSUPPORTED_IN_HEADLESS, never an uncaught TypeError.
	_, customErr := mgr.CallTool(ctx, "Agent", map[string]any{"mode": "custom"})
	if customErr != nil {
		if strings.Contains(customErr.Error(), "TypeError") {
			t.Fatalf("unexpected TypeError on ctx.ui.custom: %v", customErr)
		}
		if !errors.Is(customErr, ErrUnsupportedInHeadless) {
			t.Fatalf("expected ErrUnsupportedInHeadless on ctx.ui.custom, got: %v", customErr)
		}
	}
}
