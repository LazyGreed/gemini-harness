package piext_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestCallToolEnvelopeProvenanceAndBackwardsCompat(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	extDir := filepath.Join(home, ".pi", "agent", "extensions")

	testutil.WriteFile(t, filepath.Join(extDir, "prov.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "prov_text",
      description: "Returns plain text",
      parameters: { type: "object", properties: { msg: { type: "string" } } },
      async execute(_id, params) { return "hello:" + (params.msg || ""); },
    });
    pi.registerTool({
      name: "prov_obj",
      description: "Returns structured object",
      parameters: { type: "object", properties: {} },
      async execute() { return { count: 2, ok: true }; },
    });
  },
};
`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	ctx := context.Background()
	if err := m.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// CallToolEnvelope exposes deterministic non-LLM provenance metadata.
	textEnv, err := m.CallToolEnvelope(ctx, "prov_text", map[string]any{"msg": "world"})
	if err != nil {
		t.Fatalf("CallToolEnvelope(prov_text): %v", err)
	}
	if textEnv.Carrier != piext.CarrierPiExtension || !textEnv.UntrustedSource {
		t.Fatalf("unexpected provenance metadata on text envelope: %+v", textEnv)
	}
	if textEnv.Result != "hello:world" {
		t.Fatalf("unexpected text envelope result: %#v", textEnv.Result)
	}

	raw, err := json.Marshal(textEnv)
	if err != nil {
		t.Fatalf("marshal ToolResultEnvelope: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ToolResultEnvelope: %v", err)
	}
	if decoded["carrier"] != "pi_extension" || decoded["untrusted_source"] != true || decoded["result"] != "hello:world" {
		t.Fatalf("unexpected marshaled ToolResultEnvelope: %+v", decoded)
	}

	objEnv, err := m.CallToolEnvelope(ctx, "prov_obj", nil)
	if err != nil {
		t.Fatalf("CallToolEnvelope(prov_obj): %v", err)
	}
	if objEnv.Carrier != piext.CarrierPiExtension || !objEnv.UntrustedSource {
		t.Fatalf("unexpected provenance metadata on object envelope: %+v", objEnv)
	}
	objMap, ok := objEnv.Result.(map[string]any)
	if !ok || objMap["count"] != float64(2) || objMap["ok"] != true {
		t.Fatalf("unexpected object envelope result: %#v", objEnv.Result)
	}

	// CallTool remains backwards-compatible and returns the unwrapped result.
	rawText, err := m.CallTool(ctx, "prov_text", map[string]any{"msg": "compat"})
	if err != nil || rawText != "hello:compat" {
		t.Fatalf("CallTool backwards-compat broken: out=%#v err=%v", rawText, err)
	}
}
