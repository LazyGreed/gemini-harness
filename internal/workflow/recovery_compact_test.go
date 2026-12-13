package workflow_test

import (
	"context"
	"slices"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func compactScope(t *testing.T, mgr *workflow.Manager, taskID, scope string) workflow.RecoverySummaryScope {
	t.Helper()
	snap := mgr.RecoverySnapshots(map[string]bool{taskID: true}, false)
	summaries, ok := snap.([]workflow.RecoveryLedgerSummary)
	if !ok || len(summaries) != 1 {
		t.Fatalf("expected 1 compact summary for %s, got %#v", taskID, snap)
	}
	sc, ok := summaries[0].Scopes[scope]
	if !ok {
		t.Fatalf("missing scope %q in %+v", scope, summaries[0])
	}
	return sc
}

func assertScopeCarryover(t *testing.T, label string, sc workflow.RecoverySummaryScope, wantState string, wantFailures []string, wantKey, wantEvidence string) {
	t.Helper()
	if sc.State != wantState {
		t.Fatalf("%s: state=%q, want %q (full=%+v)", label, sc.State, wantState, sc)
	}
	if !slices.Equal(sc.Failures, wantFailures) {
		t.Fatalf("%s: failures=%v, want %v (full=%+v)", label, sc.Failures, wantFailures, sc)
	}
	if sc.ProgressKey != wantKey || sc.ProgressEvidence != wantEvidence {
		t.Fatalf("%s: progress=(%q, %q), want (%q, %q)", label, sc.ProgressKey, sc.ProgressEvidence, wantKey, wantEvidence)
	}
}

func TestRecoverySnapshotsCompactPreservesActiveStateAcrossTransitions(t *testing.T) {
	mgr, err := workflow.New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()
	ctx := context.Background()

	call := func(args map[string]any) {
		t.Helper()
		if _, err := mgr.Call(ctx, "recovery_ledger", args); err != nil {
			t.Fatalf("recovery_ledger %v: %v", args["action"], err)
		}
	}

	// Scope "build": baseline -> begin -> finish(fail+progress) -> assumption -> replan -> block -> unblock -> begin.
	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "baseline",
		"scope":    "build",
		"evidence": "initial failure",
		"failures": []string{"TestAlpha", "TestBeta"},
	})
	assertScopeCarryover(t, "baseline", compactScope(t, mgr, "task-compact", "build"),
		"ready", []string{"TestAlpha", "TestBeta"}, "", "")

	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "begin",
		"scope":    "build",
		"attempt":  1,
		"kind":     "edit",
		"evidence": "working on TestAlpha",
	})
	assertScopeCarryover(t, "begin-1", compactScope(t, mgr, "task-compact", "build"),
		"in_flight", []string{"TestAlpha", "TestBeta"}, "", "")

	call(map[string]any{
		"task_id":           "task-compact",
		"action":            "finish",
		"scope":             "build",
		"attempt":           1,
		"result":            "fail",
		"evidence":          "TestAlpha fixed",
		"failures":          []string{"TestBeta"},
		"progress_key":      "alpha-fixed",
		"progress_evidence": "TestAlpha passes",
	})
	assertScopeCarryover(t, "finish-1", compactScope(t, mgr, "task-compact", "build"),
		"ready", []string{"TestBeta"}, "alpha-fixed", "TestAlpha passes")

	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "assumption",
		"scope":    "build",
		"evidence": "fixture assumption invalid",
	})
	assertScopeCarryover(t, "assumption", compactScope(t, mgr, "task-compact", "build"),
		"replan", []string{"TestBeta"}, "alpha-fixed", "TestAlpha passes")

	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "replan",
		"scope":    "build",
		"evidence": "updated plan for TestBeta",
	})
	assertScopeCarryover(t, "replan", compactScope(t, mgr, "task-compact", "build"),
		"ready", []string{"TestBeta"}, "alpha-fixed", "TestAlpha passes")

	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "block",
		"scope":    "build",
		"evidence": "waiting on upstream fixture",
	})
	blocked := compactScope(t, mgr, "task-compact", "build")
	assertScopeCarryover(t, "block", blocked,
		"stopped", []string{"TestBeta"}, "alpha-fixed", "TestAlpha passes")
	if blocked.BlockSequence == nil {
		t.Fatalf("expected non-nil BlockSequence after block")
	}

	call(map[string]any{
		"task_id":        "task-compact",
		"action":         "unblock",
		"scope":          "build",
		"block_sequence": *blocked.BlockSequence,
		"evidence":       "fixture available",
	})
	assertScopeCarryover(t, "unblock", compactScope(t, mgr, "task-compact", "build"),
		"ready", []string{"TestBeta"}, "alpha-fixed", "TestAlpha passes")

	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "begin",
		"scope":    "build",
		"attempt":  2,
		"kind":     "edit",
		"evidence": "fixing TestBeta",
	})
	assertScopeCarryover(t, "begin-2", compactScope(t, mgr, "task-compact", "build"),
		"in_flight", []string{"TestBeta"}, "alpha-fixed", "TestAlpha passes")

	// Scope "lint": stagnation -> change_strategy -> strategy preserves active failures and latest progress pair.
	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "baseline",
		"scope":    "lint",
		"evidence": "initial lint failures",
		"failures": []string{"LintA", "LintB"},
	})
	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "begin",
		"scope":    "lint",
		"attempt":  1,
		"kind":     "edit",
		"evidence": "fix LintA",
	})
	call(map[string]any{
		"task_id":           "task-compact",
		"action":            "finish",
		"scope":             "lint",
		"attempt":           1,
		"result":            "fail",
		"evidence":          "LintA fixed",
		"failures":          []string{"LintB"},
		"progress_key":      "lint-a-fixed",
		"progress_evidence": "LintA clean",
	})
	for i := 0; i < workflow.StagnationLimit; i++ {
		attempt := i + 2
		call(map[string]any{
			"task_id":  "task-compact",
			"action":   "begin",
			"scope":    "lint",
			"attempt":  attempt,
			"kind":     "edit",
			"evidence": "retry LintB",
		})
		call(map[string]any{
			"task_id":  "task-compact",
			"action":   "finish",
			"scope":    "lint",
			"attempt":  attempt,
			"result":   "fail",
			"evidence": "LintB still failing",
			"failures": []string{"LintB"},
		})
	}
	assertScopeCarryover(t, "change_strategy", compactScope(t, mgr, "task-compact", "lint"),
		"change_strategy", []string{"LintB"}, "lint-a-fixed", "LintA clean")

	call(map[string]any{
		"task_id":  "task-compact",
		"action":   "strategy",
		"scope":    "lint",
		"evidence": "switching lint rule approach",
	})
	assertScopeCarryover(t, "strategy", compactScope(t, mgr, "task-compact", "lint"),
		"ready", []string{"LintB"}, "lint-a-fixed", "LintA clean")
}

func TestRecoverySnapshotsCompactFinishClearsFailuresAndKeepsProgressConsistent(t *testing.T) {
	mgr, err := workflow.New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()
	ctx := context.Background()

	call := func(args map[string]any) {
		t.Helper()
		if _, err := mgr.Call(ctx, "recovery_ledger", args); err != nil {
			t.Fatalf("recovery_ledger %v: %v", args["action"], err)
		}
	}

	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "baseline",
		"scope":    "unit",
		"evidence": "initial failure",
		"failures": []string{"TestOne", "TestTwo"},
	})
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "begin",
		"scope":    "unit",
		"attempt":  1,
		"kind":     "edit",
		"evidence": "attempt 1",
	})
	call(map[string]any{
		"task_id":           "task-finish",
		"action":            "finish",
		"scope":             "unit",
		"attempt":           1,
		"result":            "fail",
		"evidence":          "TestOne fixed",
		"failures":          []string{"TestTwo"},
		"progress_key":      "k1",
		"progress_evidence": "ev1",
	})
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "begin",
		"scope":    "unit",
		"attempt":  2,
		"kind":     "edit",
		"evidence": "attempt 2",
	})
	call(map[string]any{
		"task_id":           "task-finish",
		"action":            "finish",
		"scope":             "unit",
		"attempt":           2,
		"result":            "fail",
		"evidence":          "narrowed TestTwo",
		"failures":          []string{"TestTwo"},
		"progress_key":      "k2",
		"progress_evidence": "ev2",
	})
	// Abandoned attempt should keep active failures and latest paired progress.
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "begin",
		"scope":    "unit",
		"attempt":  3,
		"kind":     "recheck",
		"evidence": "attempt 3",
	})
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "finish",
		"scope":    "unit",
		"attempt":  3,
		"result":   "abandoned",
		"evidence": "abandoned recheck",
	})
	assertScopeCarryover(t, "abandoned", compactScope(t, mgr, "task-finish", "unit"),
		"ready", []string{"TestTwo"}, "k2", "ev2")

	// Passing finish must clear active failures so prior failures do not bleed through.
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "begin",
		"scope":    "unit",
		"attempt":  4,
		"kind":     "edit",
		"evidence": "attempt 4",
	})
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "finish",
		"scope":    "unit",
		"attempt":  4,
		"result":   "pass",
		"evidence": "all tests green",
	})
	assertScopeCarryover(t, "finish-pass", compactScope(t, mgr, "task-finish", "unit"),
		"complete", nil, "k2", "ev2")

	// Reopening after pass should report only the new failures across subsequent begin.
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "reopen",
		"scope":    "unit",
		"evidence": "new regression",
		"failures": []string{"TestThree"},
	})
	call(map[string]any{
		"task_id":  "task-finish",
		"action":   "begin",
		"scope":    "unit",
		"attempt":  5,
		"kind":     "edit",
		"evidence": "fixing TestThree",
	})
	assertScopeCarryover(t, "reopen-begin", compactScope(t, mgr, "task-finish", "unit"),
		"in_flight", []string{"TestThree"}, "k2", "ev2")
}
