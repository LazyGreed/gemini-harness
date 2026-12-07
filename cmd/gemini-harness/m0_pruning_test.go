package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestM0CatalogPruningAndMemoryRemoval(t *testing.T) {
	// 1. Full catalog (desktop + swarm enabled) vs pruned default host/no-desktop catalog.
	fullCfg := defaultConfig()
	fullCfg.DisableDesktop = false
	fullCfg.EnableSwarm = true
	fullApp := runtimeFixture(t, fullCfg)

	prunedCfg := defaultConfig()
	prunedCfg.ExecutionMode = "host"
	prunedCfg.DisableDesktop = true
	// EnableSwarm defaults to false.
	prunedApp := runtimeFixture(t, prunedCfg)

	var fullDesc, prunedDesc struct {
		Operations []operation `json:"operations"`
	}
	fullText, fullErr := schemaCall(t, fullApp, "describe", map[string]any{}, &fullDesc)
	if fullErr {
		t.Fatalf("full describe failed: %s", fullText)
	}
	prunedText, prunedErr := schemaCall(t, prunedApp, "describe", map[string]any{}, &prunedDesc)
	if prunedErr {
		t.Fatalf("pruned describe failed: %s", prunedText)
	}

	opNames := func(ops []operation) []string {
		names := make([]string, len(ops))
		for i, op := range ops {
			names[i] = op.Name
		}
		return names
	}
	fullNames := opNames(fullDesc.Operations)
	prunedNames := opNames(prunedDesc.Operations)

	// memory_manage must be absent from both catalogs.
	for _, list := range [][]string{fullNames, prunedNames} {
		if slices.Contains(list, "memory_manage") {
			t.Fatalf("memory_manage should be removed from catalog: %v", list)
		}
	}

	// Full catalog must include desktop_manage, cua_*, and swarm_manage.
	if !slices.Contains(fullNames, "desktop_manage") || !slices.Contains(fullNames, "swarm_manage") {
		t.Fatalf("full catalog missing desktop_manage or swarm_manage: %v", fullNames)
	}

	// Pruned catalog must exclude desktop_manage, all cua_* ops, and swarm_manage.
	for _, name := range prunedNames {
		if name == "desktop_manage" || name == "swarm_manage" || strings.HasPrefix(name, "cua_") {
			t.Fatalf("pruned catalog leaked disabled operation %q", name)
		}
	}

	// M0 exit gate: describe payload shrinks >40% in default host/no-desktop mode.
	reduction := float64(len(fullText)-len(prunedText)) / float64(len(fullText))
	if reduction <= 0.40 {
		t.Fatalf("expected >40%% describe payload reduction, got %.1f%% (full=%d bytes, pruned=%d bytes)", reduction*100, len(fullText), len(prunedText))
	}

	// Direct dispatch of removed/disabled operations must fail cleanly.
	for _, disabled := range []string{"memory_manage", "swarm_manage", "desktop_manage"} {
		if _, err := prunedApp.dispatch.call(context.Background(), "inspect", map[string]any{"name": disabled}); err == nil {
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
		if _, err := prunedApp.readResource(context.Background(), removed); err == nil {
			t.Fatalf("expected readResource error for removed URI %q", removed)
		}
	}
	for _, kept := range []string{"harness://workspace/agents", "harness://workflow/v2", "harness://tasks"} {
		if !slices.Contains(uris, kept) {
			t.Fatalf("required resource %q missing from resources/list: %v", kept, uris)
		}
	}

	// 3. Health reports swarm_enabled accurately.
	hPruned, err := prunedApp.health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hPruned.(map[string]any)["swarm_enabled"] != false {
		t.Fatalf("expected swarm_enabled=false on default config, got %v", hPruned)
	}
	hFull, err := fullApp.health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hFull.(map[string]any)["swarm_enabled"] != true {
		t.Fatalf("expected swarm_enabled=true when enabled, got %v", hFull)
	}

	// Verify JSON marshaling of pruned describe is valid.
	var check map[string]any
	if err := json.Unmarshal([]byte(prunedText), &check); err != nil || check["ok"] != true {
		t.Fatalf("invalid pruned describe JSON: %v", err)
	}
}
