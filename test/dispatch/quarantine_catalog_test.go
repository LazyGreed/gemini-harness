package dispatch_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestQuarantineCatalogActionsReadOnlyAndRejectApprove(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	cfg.ToolMode = "compact"

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()

	d := app.Dispatch()
	ctx := context.Background()

	// Preserve 6-tool compact MCP surface invariant.
	if got := d.PublishedCount(); got != 6 {
		t.Fatalf("expected 6 published compact tools, got %d", got)
	}

	// Verify both pi_extensions and skill_manage expose quarantine_status and
	// quarantine_diff as read-only actions and NEVER expose approve.
	for _, opName := range []string{"pi_extensions", "skill_manage"} {
		op, ok := d.CatalogOperation(opName)
		if !ok {
			t.Fatalf("missing catalog operation %q", opName)
		}
		for _, actName := range []string{"quarantine_status", "quarantine_diff"} {
			readOnly, exists := op.Actions[actName]
			if !exists {
				t.Errorf("%s missing action %q", opName, actName)
			} else if !readOnly {
				t.Errorf("%s action %q must be read-only", opName, actName)
			}

			// Action-scoped describe must return a valid read-only schema.
			rawSchema, err := d.Call(ctx, "describe", map[string]any{"name": opName, "action": actName})
			if err != nil {
				t.Fatalf("describe(%s, %s) failed: %v", opName, actName, err)
			}
			wire := toWireMap(t, rawSchema)
			acts, _ := wire["actions_read_only"].(map[string]any)
			if len(acts) != 1 || acts[actName] != true {
				t.Errorf("describe(%s, %s) expected read-only action schema, got %+v", opName, actName, wire)
			}
		}

		if _, hasApprove := op.Actions["approve"]; hasApprove {
			t.Errorf("%s must NOT expose approve action in catalog", opName)
		}

		// Calling approve via act or inspect must be rejected at dispatch.
		for _, tool := range []string{"act", "inspect"} {
			_, err := d.Call(ctx, tool, map[string]any{
				"name": opName,
				"args": map[string]any{"action": "approve", "name": "demo"},
			})
			if err == nil {
				t.Errorf("%s(%s, action=approve) unexpectedly succeeded", tool, opName)
			} else if !strings.Contains(strings.ToLower(err.Error()), "action") && !strings.Contains(strings.ToLower(err.Error()), "approve") {
				t.Errorf("%s(%s, action=approve) unexpected error: %v", tool, opName, err)
			}
		}
	}

	// Verify 35-op core catalog invariant (full profile, host mode, non-V2/non-desktop core ops).
	coreCfg := config.Default()
	coreCfg.ExecutionMode = config.ModeHost
	coreCfg.ToolProfile = "full"
	coreCfg.DisableDesktop = true
	v2Off := false
	coreCfg.EnableWorkflowV2 = &v2Off
	coreCfg.EnablePiExtensions = true
	coreCfg.EnableTeamBoard = true
	coreCfg.AllowMachineRoute = true
	coreCfg.AllowBrowserCDP = true
	fullOps := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(60, config.ModeHost), coreCfg)
	fullCatalog := make(map[string]dispatch.Operation, len(fullOps))
	for _, op := range fullOps {
		fullCatalog[op.Name] = op
	}
	fullPublished := dispatch.ToolSignatures("compact", fullCatalog)
	fullDisp := dispatch.New(fullOps, fullPublished, nil, nil, nil)
	fullDesc, err := fullDisp.Call(ctx, "describe", map[string]any{})
	if err != nil {
		t.Fatalf("full describe() failed: %v", err)
	}
	fullWire := toWireMap(t, fullDesc)
	opsAny, _ := fullWire["operations"].([]any)
	if len(opsAny) != 35 {
		t.Fatalf("expected 35 core catalog operations, got %d", len(opsAny))
	}
}
