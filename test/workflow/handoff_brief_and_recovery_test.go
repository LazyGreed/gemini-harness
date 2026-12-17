package workflow_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func decodeAs[T any](t *testing.T, v any) T {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal into %T: %v\n%s", out, err, b)
	}
	return out
}

func initTestRepo(t *testing.T, dir string) string {
	t.Helper()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return "main@" + run("rev-parse", "HEAD")
}

func setupHandoffStream(t *testing.T, mgr *workflow.Manager, repoDir, baseRef, taskID, taskGoal, streamID string) string {
	t.Helper()
	ctx := context.Background()
	_, err := mgr.Call(ctx, "task_manage", map[string]any{
		"action":    "create",
		"task_id":   taskID,
		"title":     "Test Task " + taskID,
		"goal":      taskGoal,
		"root_path": repoDir,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	wtRes, err := mgr.Call(ctx, "worktree_manage", map[string]any{
		"action":    "create",
		"repo_path": repoDir,
		"task_id":   taskID,
		"stream_id": streamID,
		"kind":      "stream",
	})
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	wt := decodeAs[workflow.WorktreeResult](t, wtRes)
	_, err = mgr.Call(ctx, "v2_stream_plan", map[string]any{
		"action":        "define_stream",
		"task_id":       taskID,
		"stream_id":     streamID,
		"worktree_path": wt.Worktree,
		"base_ref":      baseRef,
		"write_globs":   []string{"pkg/" + streamID + "/**"},
	})
	if err != nil {
		t.Fatalf("define stream: %v", err)
	}
	return wt.Ref
}

func TestHandoffStructuredBriefAndLegacyCompat(t *testing.T) {
	ws := t.TempDir()
	repo := filepath.Join(ws, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	baseRef := initTestRepo(t, repo)

	mgr, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()

	// 1. Structured brief without free-form handoff text (inherits stream.Writes when scope omitted).
	ref1 := setupHandoffStream(t, mgr, repo, baseRef, "task-brief", "Fallback task goal", "s1")
	res1, err := mgr.Call(ctx, "task_manage", map[string]any{
		"action":              "handoff",
		"task_id":             "task-brief",
		"stream_id":           "s1",
		"expected_ref":        ref1,
		"forbidden":           []string{"do not touch go.mod"},
		"acceptance_commands": []string{"go test ./pkg/..."},
	})
	if err != nil {
		t.Fatalf("structured handoff failed: %v", err)
	}
	sr1 := decodeAs[workflow.SessionScheduleResult](t, res1)
	if sr1.Session.Brief == nil {
		t.Fatalf("expected structured brief on session")
	}
	if sr1.Session.Brief.Goal != "Fallback task goal" {
		t.Fatalf("got goal %q, want fallback task goal", sr1.Session.Brief.Goal)
	}
	if len(sr1.Session.Brief.Scope) != 1 || sr1.Session.Brief.Scope[0] != "pkg/s1/**" {
		t.Fatalf("expected default scope from stream.Writes, got %v", sr1.Session.Brief.Scope)
	}
	for _, want := range []string{"Goal: Fallback task goal", "Scope:", "pkg/s1/**", "Forbidden:", "do not touch go.mod", "Acceptance Commands:", "go test ./pkg/..."} {
		if !strings.Contains(sr1.Session.Handoff, want) {
			t.Fatalf("rendered handoff missing %q:\n%s", want, sr1.Session.Handoff)
		}
	}

	// 2. Legacy plain handoff text remains backwards-compatible.
	ref2 := setupHandoffStream(t, mgr, repo, baseRef, "task-legacy", "", "s2")
	res2, err := mgr.Call(ctx, "task_manage", map[string]any{
		"action":       "handoff",
		"task_id":      "task-legacy",
		"stream_id":    "s2",
		"expected_ref": ref2,
		"handoff":      "Implement parser fix and commit.",
	})
	if err != nil {
		t.Fatalf("legacy handoff failed: %v", err)
	}
	sr2 := decodeAs[workflow.SessionScheduleResult](t, res2)
	if sr2.Session.Brief != nil {
		t.Fatalf("expected nil brief for legacy handoff, got %+v", sr2.Session.Brief)
	}
	if sr2.Session.Handoff != "Implement parser fix and commit." {
		t.Fatalf("unexpected handoff text: %q", sr2.Session.Handoff)
	}

	// 3. Rejects missing handoff and missing goal.
	ref3 := setupHandoffStream(t, mgr, repo, baseRef, "task-empty", "", "s3")
	if _, err := mgr.Call(ctx, "task_manage", map[string]any{
		"action":              "handoff",
		"task_id":             "task-empty",
		"stream_id":           "s3",
		"expected_ref":        ref3,
		"acceptance_commands": []string{"go test ./..."},
	}); err == nil || !strings.Contains(err.Error(), "requires goal") {
		t.Fatalf("expected missing goal error, got %v", err)
	}

	// 4. Rejects >12 acceptance commands.
	tooMany := make([]string, 13)
	for i := range tooMany {
		tooMany[i] = "true"
	}
	if _, err := mgr.Call(ctx, "task_manage", map[string]any{
		"action":              "handoff",
		"task_id":             "task-empty",
		"stream_id":           "s3",
		"expected_ref":        ref3,
		"goal":                "test limit",
		"acceptance_commands": tooMany,
	}); err == nil || !strings.Contains(err.Error(), "at most 12") {
		t.Fatalf("expected acceptance_commands cap error, got %v", err)
	}
}

func TestRecoverySnapshotsCompactAndFull(t *testing.T) {
	ws := t.TempDir()
	mgr, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()
	ctx := context.Background()

	if snap := mgr.RecoverySnapshots(nil, false); snap != nil {
		t.Fatalf("expected nil snapshot when no ledgers exist, got %#v", snap)
	}

	// Baseline + fail attempt with progress note on task-a.
	_, err = mgr.Call(ctx, "recovery_ledger", map[string]any{
		"task_id":  "task-a",
		"action":   "baseline",
		"scope":    "build",
		"evidence": "initial test failure",
		"failures": []string{"TestAlpha", "TestBeta"},
	})
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	_, err = mgr.Call(ctx, "recovery_ledger", map[string]any{
		"task_id":  "task-a",
		"action":   "begin",
		"scope":    "build",
		"attempt":  1,
		"kind":     "edit",
		"evidence": "fixing TestAlpha",
	})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	_, err = mgr.Call(ctx, "recovery_ledger", map[string]any{
		"task_id":           "task-a",
		"action":            "finish",
		"scope":             "build",
		"attempt":           1,
		"result":            "fail",
		"evidence":          "TestAlpha fixed, TestBeta still failing",
		"failures":          []string{"TestBeta"},
		"progress_key":      "alpha-fixed",
		"progress_evidence": "TestAlpha now passes",
	})
	if err != nil {
		t.Fatalf("finish: %v", err)
	}

	// Compact snapshot.
	compactAny := mgr.RecoverySnapshots(nil, false)
	summaries, ok := compactAny.([]workflow.RecoveryLedgerSummary)
	if !ok || len(summaries) != 1 {
		t.Fatalf("expected 1 compact summary, got %#v", compactAny)
	}
	sc, ok := summaries[0].Scopes["build"]
	if !ok {
		t.Fatalf("missing build scope in %+v", summaries[0])
	}
	if sc.State != "ready" || sc.Used != 1 || sc.ProgressKey != "alpha-fixed" || len(sc.Failures) != 1 || sc.Failures[0] != "TestBeta" {
		t.Fatalf("unexpected compact scope summary: %+v", sc)
	}

	// Filtered out by task ID.
	if filtered := mgr.RecoverySnapshots(map[string]bool{"other-task": true}, false); filtered != nil {
		t.Fatalf("expected nil for non-matching filter, got %#v", filtered)
	}

	// Full snapshot includes history.
	fullAny := mgr.RecoverySnapshots(map[string]bool{"task-a": true}, true)
	views, ok := fullAny.(map[string]workflow.RecoveryView)
	if !ok || len(views) != 1 || len(views["task-a"].Scopes["build"].History) != 3 {
		t.Fatalf("expected full RecoveryView with 3 events, got %#v", fullAny)
	}
}
