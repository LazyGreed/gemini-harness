package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestSessionHandoffSurfacesRecoveryLedgers(t *testing.T) {
	ws := t.TempDir()
	projDir := filepath.Join(ws, "proj-a")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	app, err := harness.New(cfg, false)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()

	ctx := context.Background()
	projRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "project_manage",
		"args": map[string]any{
			"action":    "upsert",
			"name":      "proj-a",
			"root_path": "proj-a",
		},
	})
	if err != nil {
		t.Fatalf("project_manage upsert: %v", err)
	}
	b, _ := json.Marshal(projRes)
	var projOut workflow.ProjectResult
	if err := json.Unmarshal(b, &projOut); err != nil {
		t.Fatalf("unmarshal project result: %v", err)
	}
	projID := projOut.Project.ID

	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "task_manage",
		"args": map[string]any{
			"action":     "create",
			"task_id":    "t1",
			"project_id": projID,
			"title":      "Fix build",
		},
	}); err != nil {
		t.Fatalf("task_manage create: %v", err)
	}
	if _, err := app.Workflow().Call(ctx, "recovery_ledger", map[string]any{
		"action":   "baseline",
		"task_id":  "t1",
		"scope":    "tests",
		"evidence": "failing test",
		"failures": []string{"TestFoo"},
	}); err != nil {
		t.Fatalf("recovery_ledger baseline: %v", err)
	}
	// Unrelated ledger not tied to proj-a.
	if _, err := app.Workflow().Call(ctx, "recovery_ledger", map[string]any{
		"action":   "baseline",
		"task_id":  "t-other",
		"scope":    "lint",
		"evidence": "lint fail",
		"failures": []string{"LintBar"},
	}); err != nil {
		t.Fatalf("recovery_ledger baseline t-other: %v", err)
	}

	// Compact snapshot without project filter sees both ledgers.
	snapAny, err := app.CallSessionHandoff(ctx, "session_handoff", map[string]any{})
	if err != nil {
		t.Fatalf("CallSessionHandoff: %v", err)
	}
	snap := snapAny.(map[string]any)
	ledgers, ok := snap["recovery_ledgers"].([]workflow.RecoveryLedgerSummary)
	if !ok || len(ledgers) != 2 {
		t.Fatalf("expected 2 compact recovery_ledgers, got %#v", snap["recovery_ledgers"])
	}

	// Project-filtered full snapshot sees only t1 with full history.
	fullAny, err := app.CallSessionHandoff(ctx, "session_handoff", map[string]any{
		"project_id": projID,
		"full":       true,
	})
	if err != nil {
		t.Fatalf("CallSessionHandoff full: %v", err)
	}
	fullSnap := fullAny.(map[string]any)
	views, ok := fullSnap["recovery_ledgers"].(map[string]workflow.RecoveryView)
	if !ok || len(views) != 1 || views["t1"].Scopes["tests"].State != "ready" {
		t.Fatalf("expected 1 filtered full RecoveryView for t1, got %#v", fullSnap["recovery_ledgers"])
	}
}
