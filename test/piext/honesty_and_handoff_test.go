package piext_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestNativeStatusHonestConfinementAndWarningDeduplication(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	extDir := filepath.Join(workspace, ".pi", "extensions")

	// Emit repeated identical Tier 3 hook warnings to verify deduplication per extension,
	// and register a tool with a verbose input schema.
	testutil.WriteFile(t, filepath.Join(extDir, "dupwarn.js"), `
export default function (pi) {
  for (let i = 0; i < 6; i++) {
    pi.on("context", () => {});
  }
  pi.registerTool({
    name: "dup_tool",
    description: "Tool with verbose schema",
    parameters: {
      type: "object",
      properties: {
        query: { type: "string", description: "Very verbose parameter description" },
        limit: { type: "integer", description: "Max items" }
      },
      required: ["query"]
    },
    async execute(_id, params) {
      return { content: [{ type: "text", text: "ok:" + (params.query || "") }] };
    },
  });
}
`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	defer func() { _ = m.Close() }()
	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	st := m.Status()
	if st.RuntimeMode != "native" || st.Sandboxed {
		t.Fatalf("expected honest native unsandboxed status, got runtime_mode=%q sandboxed=%v", st.RuntimeMode, st.Sandboxed)
	}
	if st.Confinement.RuntimeMode != "native" || st.Confinement.Sandboxed || st.Confinement.Note == "" {
		t.Fatalf("expected honest confinement metadata, got %+v", st.Confinement)
	}
	if len(st.Extensions) != 1 {
		t.Fatalf("expected 1 extension, got %+v", st.Extensions)
	}
	ext := st.Extensions[0]
	if len(ext.Warnings) != 1 {
		t.Fatalf("expected 6 identical context warnings to deduplicate to 1, got %d: %+v", len(ext.Warnings), ext.Warnings)
	}
	if ext.Warnings[0].Event != "context" || ext.Warnings[0].Tier != 3 {
		t.Fatalf("unexpected deduplicated warning: %+v", ext.Warnings[0])
	}

	// Verify JSON serialization uses rpc_permissions (not misleading permissions) and confinement.
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	exts := decoded["extensions"].([]any)
	extJSON := exts[0].(map[string]any)
	if _, hasOldPerms := extJSON["permissions"]; hasOldPerms {
		t.Fatalf("extension status JSON must not expose misleading top-level permissions key: %v", extJSON)
	}
	rpcPerms, ok := extJSON["rpc_permissions"].(map[string]any)
	if !ok || rpcPerms["fs"] != true || rpcPerms["exec"] != false || rpcPerms["network"] != false {
		t.Fatalf("expected honest rpc_permissions map, got %v", extJSON["rpc_permissions"])
	}
	conf, ok := extJSON["confinement"].(map[string]any)
	if !ok || conf["sandboxed"] != false || conf["runtime_mode"] != "native" {
		t.Fatalf("expected extension confinement metadata, got %v", extJSON["confinement"])
	}
	if note, _ := conf["note"].(string); !strings.Contains(strings.ToLower(note), "unsandboxed") {
		t.Fatalf("expected confinement note to explain unsandboxed native execution, got %q", note)
	}
}

func TestSessionHandoffCompactPiToolsAndDeduplicatedWarnings(t *testing.T) {
	requireRuntime(t)
	workspace, err := os.MkdirTemp("/tmp", "piext-ho-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workspace) })
	home := t.TempDir()
	t.Setenv("HOME", home)
	extDir := filepath.Join(workspace, ".pi", "extensions")

	testutil.WriteFile(t, filepath.Join(extDir, "handoff_ext.js"), `
export default function (pi) {
  for (let i = 0; i < 5; i++) {
    pi.on("compaction", () => {});
  }
  pi.registerTool({
    name: "heavy_tool",
    description: "Compact handoff check",
    parameters: {
      type: "object",
      properties: {
        payload: { type: "string", description: "Huge schema property that should be omitted in compact handoff" }
      }
    },
    async execute() {
      return { content: [{ type: "text", text: "ok" }] };
    },
  });
}
`)

	cfg := config.Default()
	cfg.WorkspaceRoot = workspace
	cfg.EnablePiExtensions = true
	app, err := harness.New(cfg, false)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer func() { _ = app.Close() }()

	res, err := app.CallSessionHandoff(context.Background(), "session_handoff", map[string]any{})
	if err != nil {
		t.Fatalf("CallSessionHandoff: %v", err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal handoff: %v", err)
	}
	var handoff map[string]any
	if err := json.Unmarshal(raw, &handoff); err != nil {
		t.Fatalf("unmarshal handoff: %v", err)
	}
	piMap, ok := handoff["pi_extensions"].(map[string]any)
	if !ok {
		t.Fatalf("expected pi_extensions in session_handoff, got %+v", handoff)
	}
	conf, ok := piMap["confinement"].(map[string]any)
	if !ok || conf["sandboxed"] != false || conf["runtime_mode"] != "native" {
		t.Fatalf("expected honest confinement in session_handoff pi_extensions, got %+v", piMap["confinement"])
	}
	tools, ok := piMap["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected 1 tool in session_handoff, got %+v", piMap["tools"])
	}
	tool0 := tools[0].(map[string]any)
	if tool0["name"] != "heavy_tool" || tool0["description"] != "Compact handoff check" || tool0["extension"] != "handoff_ext" {
		t.Fatalf("unexpected compact tool fields: %+v", tool0)
	}
	if _, hasSchema := tool0["input_schema"]; hasSchema {
		t.Fatalf("compact session_handoff must omit input_schema on Pi tools, got %+v", tool0)
	}
	exts := piMap["extensions"].([]any)
	ext0 := exts[0].(map[string]any)
	warnings := ext0["warnings"].([]any)
	if len(warnings) != 1 {
		t.Fatalf("expected deduplicated extension warnings (1), got %d: %+v", len(warnings), warnings)
	}

	// full=true includes input_schema.
	fullRes, err := app.CallSessionHandoff(context.Background(), "session_handoff", map[string]any{"full": true})
	if err != nil {
		t.Fatalf("CallSessionHandoff(full=true): %v", err)
	}
	fullRaw, _ := json.Marshal(fullRes)
	var fullHandoff map[string]any
	_ = json.Unmarshal(fullRaw, &fullHandoff)
	fullTools := fullHandoff["pi_extensions"].(map[string]any)["tools"].([]any)
	if _, hasSchema := fullTools[0].(map[string]any)["input_schema"]; !hasSchema {
		t.Fatalf("expected input_schema when session_handoff full=true, got %+v", fullTools[0])
	}
}
