package harness_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestWorkflowBridgeHandoffPreservesRecoveryLedgersBeyondTaskLimit(t *testing.T) {
	ws := t.TempDir()
	projDir := filepath.Join(ws, "proj-many")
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
			"name":      "proj-many",
			"root_path": "proj-many",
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

	const totalTasks = 35
	for i := 1; i <= totalTasks; i++ {
		tid := fmt.Sprintf("task-%02d", i)
		if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
			"name": "task_manage",
			"args": map[string]any{
				"action":     "create",
				"task_id":    tid,
				"project_id": projID,
				"title":      fmt.Sprintf("Task %02d", i),
			},
		}); err != nil {
			t.Fatalf("task_manage create %s: %v", tid, err)
		}
	}

	// Add recovery ledgers for task #1 (within top 30), task #35 (beyond top 30),
	// and an unrelated task not belonging to proj-many.
	for _, tc := range []struct {
		taskID string
		scope  string
		fail   string
	}{
		{taskID: "task-01", scope: "tests", fail: "TestOne"},
		{taskID: "task-35", scope: "build", fail: "BuildThirtyFive"},
		{taskID: "task-other", scope: "lint", fail: "LintOther"},
	} {
		if _, err := app.Workflow().Call(ctx, "recovery_ledger", map[string]any{
			"action":   "baseline",
			"task_id":  tc.taskID,
			"scope":    tc.scope,
			"evidence": "failing check",
			"failures": []string{tc.fail},
		}); err != nil {
			t.Fatalf("recovery_ledger baseline %s: %v", tc.taskID, err)
		}
	}

	// Compact project-filtered handoff: tasks truncated to 30, but task-35 ledger preserved.
	snapAny, err := app.CallSessionHandoff(ctx, "session_handoff", map[string]any{
		"project_id": projID,
	})
	if err != nil {
		t.Fatalf("CallSessionHandoff compact: %v", err)
	}
	snap := snapAny.(map[string]any)
	taskRows, ok := snap["tasks"].([]map[string]any)
	if !ok || len(taskRows) != 30 {
		t.Fatalf("expected 30 truncated taskRows, got %T len=%d", snap["tasks"], len(taskRows))
	}
	for _, row := range taskRows {
		if row["task_id"] == "task-35" {
			t.Fatalf("expected task-35 to be truncated from handoff tasks")
		}
	}
	compactLedgers, ok := snap["recovery_ledgers"].([]workflow.RecoveryLedgerSummary)
	if !ok {
		t.Fatalf("expected []workflow.RecoveryLedgerSummary, got %T", snap["recovery_ledgers"])
	}
	seen := make(map[string]bool, len(compactLedgers))
	for _, l := range compactLedgers {
		seen[l.TaskID] = true
	}
	if len(compactLedgers) != 2 || !seen["task-01"] || !seen["task-35"] || seen["task-other"] {
		t.Fatalf("expected ledgers for task-01 and task-35 only, got %#v", compactLedgers)
	}

	// Full project-filtered handoff: tasks still truncated to 30, full views include task-35.
	fullAny, err := app.CallSessionHandoff(ctx, "session_handoff", map[string]any{
		"project_id": projID,
		"full":       true,
	})
	if err != nil {
		t.Fatalf("CallSessionHandoff full: %v", err)
	}
	fullSnap := fullAny.(map[string]any)
	fullTaskRows, ok := fullSnap["tasks"].([]map[string]any)
	if !ok || len(fullTaskRows) != 30 {
		t.Fatalf("expected 30 truncated taskRows in full handoff, got %T len=%d", fullSnap["tasks"], len(fullTaskRows))
	}
	fullLedgers, ok := fullSnap["recovery_ledgers"].(map[string]workflow.RecoveryView)
	if !ok || len(fullLedgers) != 2 {
		t.Fatalf("expected 2 full RecoveryViews, got %#v", fullSnap["recovery_ledgers"])
	}
	if fullLedgers["task-35"].Scopes["build"].State != "ready" {
		t.Fatalf("expected task-35 build scope ready, got %#v", fullLedgers["task-35"])
	}
	if _, hasOther := fullLedgers["task-other"]; hasOther {
		t.Fatalf("unexpected unrelated ledger task-other in project-filtered handoff")
	}
}
