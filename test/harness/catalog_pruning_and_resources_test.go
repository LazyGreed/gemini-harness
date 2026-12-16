package harness_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestCatalogPruningAndResourceRemoval(t *testing.T) {
	// 1. Full catalog (host mode + desktop enabled) vs pruned default sandbox/no-desktop catalog.
	fullCfg := config.Default()
	fullCfg.ExecutionMode = config.ModeHost
	fullCfg.DisableDesktop = false
	fullApp := runtimeFixture(t, fullCfg)

	prunedCfg := config.Default()
	prunedCfg.DisableDesktop = true
	prunedCfg.EnablePiExtensions = false
	prunedApp := runtimeFixture(t, prunedCfg)

	var fullDesc, prunedDesc struct {
		Operations []dispatch.Operation `json:"operations"`
	}
	fullText, fullErr := schemaCall(t, fullApp, "describe", map[string]any{}, &fullDesc)
	if fullErr {
		t.Fatalf("full describe failed: %s", fullText)
	}
	prunedText, prunedErr := schemaCall(t, prunedApp, "describe", map[string]any{}, &prunedDesc)
	if prunedErr {
		t.Fatalf("pruned describe failed: %s", prunedText)
	}

	opNames := func(ops []dispatch.Operation) []string {
		names := make([]string, len(ops))
		for i, op := range ops {
			names[i] = op.Name
		}
		return names
	}
	fullNames := opNames(fullDesc.Operations)
	prunedNames := opNames(prunedDesc.Operations)

	// memory_manage and swarm_manage must be absent from both catalogs.
	for _, list := range [][]string{fullNames, prunedNames} {
		if slices.Contains(list, "memory_manage") || slices.Contains(list, "swarm_manage") {
			t.Fatalf("removed operation still in catalog: %v", list)
		}
	}

	// Full catalog must include desktop_manage.
	if !slices.Contains(fullNames, "desktop_manage") {
		t.Fatalf("full catalog missing desktop_manage: %v", fullNames)
	}

	// Pruned catalog must exclude desktop_manage and all cua_* ops.
	for _, name := range prunedNames {
		if name == "desktop_manage" || strings.HasPrefix(name, "cua_") {
			t.Fatalf("pruned catalog leaked disabled operation %q", name)
		}
	}

	// Describe payload shrinks >35% in default host/no-desktop mode.
	reduction := float64(len(fullText)-len(prunedText)) / float64(len(fullText))
	if reduction <= 0.35 {
		t.Fatalf("expected >35%% describe payload reduction, got %.1f%% (full=%d bytes, pruned=%d bytes)", reduction*100, len(fullText), len(prunedText))
	}

	// Direct dispatch of removed/disabled operations must fail cleanly.
	for _, disabled := range []string{"memory_manage", "swarm_manage", "desktop_manage"} {
		if _, err := prunedApp.Dispatch().Call(context.Background(), "inspect", map[string]any{"name": disabled}); err == nil {
			t.Fatalf("expected error calling removed/disabled op %q", disabled)
		}
	}

	// 2. Conversational workspace resources removed; AGENTS.md + operational resources kept.
	var resources struct {
		Resources []struct {
			URI string `json:"uri"`
		} `json:"resources"`
	}
	appRPC(t, prunedApp, "resources/list", map[string]any{}, &resources)
	uris := make([]string, len(resources.Resources))
	for i, r := range resources.Resources {
		uris[i] = r.URI
	}
	for _, removed := range []string{"harness://workspace/identity", "harness://workspace/personality", "harness://workspace/memory"} {
		if slices.Contains(uris, removed) {
			t.Fatalf("removed resource %q still listed: %v", removed, uris)
		}
		if _, err := prunedApp.ReadResource(context.Background(), removed); err == nil {
			t.Fatalf("expected ReadResource error for removed URI %q", removed)
		}
	}
	for _, kept := range []string{"harness://workspace/agents", "harness://workflow/v2", "harness://tasks"} {
		if !slices.Contains(uris, kept) {
			t.Fatalf("required resource %q missing from resources/list: %v", kept, uris)
		}
	}

	// 3. Health omits removed swarm_enabled key and reports desktop_enabled accurately.
	hPruned, err := prunedApp.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, hasSwarm := hPruned.(map[string]any)["swarm_enabled"]; hasSwarm {
		t.Fatalf("expected swarm_enabled removed from health, got %v", hPruned)
	}
	if hPruned.(map[string]any)["desktop_enabled"] != false {
		t.Fatalf("expected desktop_enabled=false on pruned config, got %v", hPruned)
	}

	// Verify JSON marshaling of pruned describe is valid.
	var check map[string]any
	if err := json.Unmarshal([]byte(prunedText), &check); err != nil || check["ok"] != true {
		t.Fatalf("invalid pruned describe JSON: %v", err)
	}
}
