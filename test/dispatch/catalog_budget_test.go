package dispatch_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

const maxCompactDescribeBytes = 16384

func TestCatalogConfigReloadSSOTAndWaveActions(t *testing.T) {
	ops := dispatch.HarnessCatalog(60, config.ModeHost)
	byName := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		byName[op.Name] = op
	}

	reloadOp, ok := byName["config_reload"]
	if !ok {
		t.Fatal("config_reload missing from catalog")
	}
	wantSummary := config.LiveReloadableSummary()
	if !strings.Contains(reloadOp.Description, wantSummary) {
		t.Fatalf("config_reload description %q does not contain LiveReloadableSummary %q", reloadOp.Description, wantSummary)
	}

	ctxOp, ok := byName["context_mode"]
	if !ok {
		t.Fatal("context_mode missing from catalog")
	}
	if readOnly, exists := ctxOp.Actions["recall"]; !exists || !readOnly {
		t.Fatalf("expected context_mode action recall to be read-only, got exists=%v readOnly=%v", exists, readOnly)
	}
	if readOnly, exists := ctxOp.Actions["compact"]; !exists || readOnly {
		t.Fatalf("expected context_mode action compact to be mutating, got exists=%v readOnly=%v", exists, readOnly)
	}

	monOp, ok := byName["monitor"]
	if !ok {
		t.Fatal("monitor missing from catalog")
	}
	if _, exists := monOp.Arguments["ephemeral"]; !exists {
		t.Fatal("expected monitor operation to declare ephemeral argument")
	}
}

func TestCompactDescribeSchemaBudgetCeiling(t *testing.T) {
	d := testDispatcher(t, func(_ context.Context, _ string, _ map[string]any) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	res, err := d.Call(context.Background(), "describe", map[string]any{"compact": true})
	if err != nil {
		t.Fatalf("describe(compact=true): %v", err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal compact describe: %v", err)
	}
	if len(raw) > maxCompactDescribeBytes {
		t.Fatalf("describe(compact=true) payload %d bytes exceeds schema budget ceiling %d bytes", len(raw), maxCompactDescribeBytes)
	}
}
