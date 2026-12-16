package harness_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestSemanticNavAutoIndexesExternalProjectOnFirstQuery(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.WorkspaceRoot = t.TempDir()
	app := runtimeFixture(t, cfg)
	extDir := filepath.Join(t.TempDir(), "ext-go-repo")
	testutil.WriteFile(t, filepath.Join(extDir, "go.mod"), "module example.com/ext\n\ngo 1.22\n")
	testutil.WriteFile(t, filepath.Join(extDir, "widget.go"), `package ext

type QuantumWidget struct {
	ID string
}

func ComputeQuantumScore(w QuantumWidget) int {
	return len(w.ID)
}
`)

	raw, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{
			"action": "symbols",
			"path":   extDir,
			"query":  "QuantumWidget",
		},
	})
	if err != nil {
		t.Fatalf("semantic_nav first call failed: %v", err)
	}
	resp, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("expected map response, got %T", raw)
	}
	count, _ := resp["count"].(int)
	if count == 0 {
		if cf, ok := resp["count"].(float64); ok {
			count = int(cf)
		}
	}
	if count < 1 {
		t.Fatalf("expected >=1 matching symbol on first semantic_nav call for unindexed external project, got %+v", resp)
	}
}
