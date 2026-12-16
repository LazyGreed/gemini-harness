package dispatch_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestDescribeAdvertisesContextMode(t *testing.T) {
	d := testDispatcher(t, func(_ context.Context, _ string, args map[string]any) (any, error) {
		return args, nil
	})
	ctx := context.Background()

	// 1. Default describe() must list context_mode.
	rawList, err := d.Call(ctx, "describe", map[string]any{})
	if err != nil {
		t.Fatalf("describe() failed: %v", err)
	}
	listMap, ok := rawList.(map[string]any)
	if !ok {
		t.Fatalf("unexpected describe() type %T", rawList)
	}
	ops, ok := listMap["operations"].([]dispatch.Operation)
	if !ok {
		t.Fatalf("unexpected operations type %T", listMap["operations"])
	}
	var found dispatch.Operation
	for _, op := range ops {
		if op.Name == "context_mode" {
			found = op
			break
		}
	}
	if found.Name != "context_mode" {
		t.Fatalf("describe() omitted context_mode (listed %d operations)", len(ops))
	}

	// 2. describe(query="context_mode") and describe(compact=true) must include context_mode.
	rawQuery, err := d.Call(ctx, "describe", map[string]any{"query": "context_mode", "compact": true})
	if err != nil {
		t.Fatalf("describe(query=context_mode) failed: %v", err)
	}
	queryOps := rawQuery.(map[string]any)["operations"].([]dispatch.Operation)
	if len(queryOps) == 0 || queryOps[0].Name != "context_mode" {
		t.Fatalf("expected context_mode in filtered describe, got %+v", queryOps)
	}

	// 3. describe(name="context_mode") must expose its JSON schema with query/read_range actions and entry_id.
	rawSingle, err := d.Call(ctx, "describe", map[string]any{"name": "context_mode"})
	if err != nil {
		t.Fatalf("describe(name=context_mode) failed: %v", err)
	}
	single, ok := rawSingle.(dispatch.Operation)
	if !ok {
		t.Fatalf("unexpected describe(name=context_mode) type %T", rawSingle)
	}
	if len(single.InputSchema) == 0 {
		t.Fatalf("describe(name=context_mode) missing input_schema")
	}
	var schema map[string]any
	if err := json.Unmarshal(single.InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal context_mode schema: %v", err)
	}
	props, _ := schema["properties"].(map[string]any)
	for _, field := range []string{"action", "entry_id", "entry_ids", "query", "start_line", "end_line"} {
		if _, exists := props[field]; !exists {
			t.Fatalf("context_mode schema missing property %q: %+v", field, props)
		}
	}
	actionProp, _ := props["action"].(map[string]any)
	enumVals, _ := actionProp["enum"].([]any)
	hasQuery, hasReadRange := false, false
	for _, v := range enumVals {
		if v == "query" {
			hasQuery = true
		}
		if v == "read_range" {
			hasReadRange = true
		}
	}
	if !hasQuery || !hasReadRange {
		t.Fatalf("context_mode action enum must include query and read_range, got %+v", enumVals)
	}
}

func TestDescribeReflectsExecutionModeAndRestartOnlyConfigReload(t *testing.T) {
	d := testDispatcher(t, func(_ context.Context, _ string, args map[string]any) (any, error) {
		return args, nil
	})
	rawList, err := d.Call(context.Background(), "describe", map[string]any{"include_schemas": true})
	if err != nil {
		t.Fatalf("describe() failed: %v", err)
	}
	ops := rawList.(map[string]any)["operations"].([]dispatch.Operation)

	var bootstrapDesc string
	var configReloadDesc string
	var shellDesc string
	for _, op := range ops {
		switch op.Name {
		case "workspace_bootstrap":
			bootstrapDesc = op.Description
		case "config_reload":
			configReloadDesc = op.Description
		case "shell_exec":
			shellDesc = op.Description
		}
	}

	if configReloadDesc == "" {
		t.Fatal("config_reload missing from describe()")
	}
	if strings.Contains(strings.ToLower(configReloadDesc), "execution_mode") {
		t.Fatalf("config_reload must not advertise restart-only execution_mode: %q", configReloadDesc)
	}
	if !strings.Contains(strings.ToLower(shellDesc), "bubblewrap") {
		t.Fatalf("default sandbox catalog shell_exec should describe Bubblewrap sandbox, got %q", shellDesc)
	}
	if bootstrapDesc == "" {
		t.Fatal("workspace_bootstrap missing from describe()")
	}
	// workspace_bootstrap returns AGENTS.md/GEMINI.md/CLAUDE.md and nested/path guidance in lean mode (full=false).
	if strings.Contains(bootstrapDesc, "full=true for verbose telemetry and AGENTS.md") {
		t.Fatalf("workspace_bootstrap description still misstates AGENTS.md as full=true only: %q", bootstrapDesc)
	}
	for _, want := range []string{"AGENTS.md", "CLAUDE.md", "path"} {
		if !strings.Contains(bootstrapDesc, want) {
			t.Fatalf("workspace_bootstrap description should mention %q: %q", want, bootstrapDesc)
		}
	}

	// Host-mode catalog must use native Linux host descriptions without Bubblewrap/sandbox wording.
	hostOps := dispatch.HarnessCatalog(60, config.ModeHost)
	for _, op := range hostOps {
		lowerDesc := strings.ToLower(op.Description)
		for _, bad := range []string{"execution_mode", "bwrap", "bubblewrap", "sandbox"} {
			if strings.Contains(lowerDesc, bad) {
				t.Fatalf("host-mode operation %q description must not contain %q: %q", op.Name, bad, op.Description)
			}
		}
	}

	// PruneDisabledOperations must prune desktop ops in sandbox mode even when DisableDesktop=false.
	sandboxCfg := config.Default()
	sandboxCfg.DisableDesktop = false
	sandboxCfg.ExecutionMode = config.ModeSandbox
	prunedSandbox := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(60, config.ModeSandbox), sandboxCfg)
	for _, op := range prunedSandbox {
		if op.Name == "desktop_manage" {
			t.Fatalf("desktop_manage must be pruned in sandbox mode even when disable_desktop=false")
		}
	}

	hostCfg := config.Default()
	hostCfg.DisableDesktop = false
	hostCfg.ExecutionMode = config.ModeHost
	prunedHost := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(60, config.ModeHost), hostCfg)
	foundDesktop := false
	for _, op := range prunedHost {
		if op.Name == "desktop_manage" {
			foundDesktop = true
			break
		}
	}
	if !foundDesktop {
		t.Fatalf("desktop_manage must remain available in host mode when disable_desktop=false")
	}
	rawBoot, err := d.Call(context.Background(), "describe", map[string]any{"name": "workspace_bootstrap"})
	if err != nil {
		t.Fatalf("describe(name=workspace_bootstrap) failed: %v", err)
	}
	bootOp := rawBoot.(dispatch.Operation)
	var bootSchema map[string]any
	if err := json.Unmarshal(bootOp.InputSchema, &bootSchema); err != nil {
		t.Fatalf("unmarshal workspace_bootstrap schema: %v", err)
	}
	bootProps, _ := bootSchema["properties"].(map[string]any)
	for _, field := range []string{"project_id", "path", "full"} {
		if _, exists := bootProps[field]; !exists {
			t.Fatalf("workspace_bootstrap schema missing property %q: %+v", field, bootProps)
		}
	}
}
