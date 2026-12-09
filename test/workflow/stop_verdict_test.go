package workflow_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestStopPreservesWorkflowReads(t *testing.T) {
	root, _, base := fixture(t)
	started := make(chan string, 4)
	m := start(t, root, func(ctx context.Context, _, command string, _ bool) (any, error) {
		started <- command
		<-ctx.Done()
		return nil, ctx.Err()
	})
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})
	addTask(t, m, "stop")
	worker := createTree(t, m, "stop", "worker")
	verify := createTree(t, m, "stop", "verify")
	queued := createTree(t, m, "stop", "queued")
	defineStream(t, m, "stop", "worker", base, "worker", nil)
	defineStream(t, m, "stop", "verify", base, "verify", nil)
	defineStream(t, m, "stop", "queued", base, "queued", map[string]any{"depends_csv": "worker"})
	active := boundSession(t, m, "stop", "worker", strField(worker, "ref"), "worker")
	pending := boundSession(t, m, "stop", "queued", strField(queued, "ref"), "queued")
	if pending["status"] != "queued" {
		t.Fatalf("dependent worker did not queue: %v", pending)
	}

	verifyArgs := map[string]any{
		"task_id": "stop", "stream_id": "verify", "expected_ref": verify["ref"], "require_changes": false,
		"check_commands": []string{"verify", "after-cancellation"},
	}
	type verificationResult struct {
		value any
		err   error
	}
	checked := make(chan verificationResult, 1)
	go func() {
		value, err := m.Call(context.Background(), "v2_verify_stream", verifyArgs)
		checked <- verificationResult{value, err}
	}()
	waiting := map[string]bool{"worker": true, "verify": true}
	for len(waiting) > 0 {
		got := testutil.WaitForChan(t, started, 5*time.Second, "command start")
		if !waiting[got] {
			t.Fatalf("unexpected command started: %q", got)
		}
		delete(waiting, got)
	}

	stopped := make(chan struct{})
	go func() {
		m.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not drain the runner")
	}
	result := <-checked
	if result.err != nil {
		t.Fatal(result.err)
	}
	if row := result.value.(map[string]any); row["status"] != "CANCELLED" || row["ok"] != false {
		t.Fatalf("verification did not cancel: %v", row)
	}
	select {
	case got := <-started:
		t.Fatalf("unexpected execution after cancellation: %q", got)
	default:
	}

	if rows := call(t, m, "project_manage", nil)["projects"].([]any); len(rows) != 1 {
		t.Fatalf("project list after Stop: %v", rows)
	}
	if rows := call(t, m, "task_manage", nil)["tasks"].([]any); len(rows) != 1 {
		t.Fatalf("task list after Stop: %v", rows)
	}
	if row := getRow(call(t, m, "task_manage", map[string]any{"action": " GET ", "task_id": "stop"}), "task"); row["task_id"] != "stop" {
		t.Fatalf("task lookup after Stop: %v", row)
	}
	for _, request := range []struct {
		tool, action string
		session      map[string]any
	}{
		{"worker_manage", "poll", active},
		{"task_manage", "session", pending},
	} {
		row := getRow(call(t, m, request.tool, map[string]any{"action": request.action, "session_id": request.session["session_id"]}), "session")
		if row["status"] != "cancelled" {
			t.Fatalf("worker state after Stop: %v", row)
		}
	}
	for _, op := range []struct {
		tool string
		args map[string]any
	}{
		{"project_manage", map[string]any{"action": "upsert"}},
		{"task_manage", map[string]any{"action": "update", "task_id": "stop"}},
		{"worker_manage", map[string]any{"action": "schedule", "task_id": "stop"}},
		{"worker_manage", map[string]any{"action": "cancel", "session_id": active["session_id"]}},
		{"worktree_manage", map[string]any{"action": "remove"}},
		{"v2_stream_plan", map[string]any{"action": "ready", "task_id": "stop"}},
		{"skill_manage", map[string]any{"action": "remove"}},
		{"v2_record_verdict", map[string]any{"task_id": "stop", "stream_id": "verify", "verdict": "FAIL"}},
		{"recovery_ledger", map[string]any{"action": "baseline"}},
		{"task_manage", map[string]any{"action": "unknown"}},
		{"new_workflow_tool", nil},
		{"v2_verify_stream", verifyArgs},
		{"v2_verify_integration", map[string]any{"check_commands": []string{"unexpected"}}},
	} {
		rejected(t, m, op.tool, op.args, "workflow manager stopped")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "task_manage", nil, "workflow manager stopped")
}

func TestVerdictGUIEvidence(t *testing.T) {
	root, _, base := fixture(t)
	runner := func(context.Context, string, string, bool) (any, error) { return nil, nil }
	m := start(t, root, runner)
	addTask(t, m, "gui")
	tree := createTree(t, m, "gui", "one")
	defineStream(t, m, "gui", "one", base, "owned", nil)
	ev := call(t, m, "v2_verify_stream", map[string]any{"task_id": "gui", "stream_id": "one", "require_changes": false, "check_commands": []string{"true"}})
	args := map[string]any{
		"task_id": "gui", "stream_id": "one", "verdict": "PASS", "base_ref": base, "ref": tree["ref"],
		"mechanical_evidence_id": ev["mechanical_evidence_id"],
	}
	previous := call(t, m, "v2_record_verdict", args)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, runner)
	storedVerdict := func() map[string]any {
		t.Helper()
		plans := call(t, m, "v2_stream_plan", map[string]any{"task_id": "gui"})["plans"].([]any)
		return getRow(plans[0].(map[string]any), "verdict")
	}
	if row := storedVerdict(); row["verdict_id"] != previous["verdict_id"] || row["gui_evidence_ids"] != nil {
		t.Fatalf("verdict without GUI evidence did not reopen: %v", row)
	}
	args["gui_evidence_ids_csv"] = "gui-accepted"
	rejected(t, m, "v2_record_verdict", args, "GUI evidence validator unavailable")

	var validated []string
	m.SetGUIEvidenceValidator(func(ctx context.Context, taskID string, ids []string) error {
		if taskID != "gui" || ctx.Err() != nil {
			t.Fatalf("unexpected validation binding: %q, %v", taskID, ctx.Err())
		}
		validated = slices.Clone(ids)
		for _, id := range ids {
			if id != "gui-accepted" && id != "gui-another" {
				return fmt.Errorf("unknown GUI evidence ID %s", id)
			}
		}
		ids[0] = "gui-unvalidated"
		return nil
	})
	for _, input := range []any{"gui-accepted,", "gui-accepted,../other", strings.Repeat("x", 81), strings.Repeat("gui-accepted,", 64) + "gui-accepted", 1} {
		args["gui_evidence_ids_csv"] = input
		rejected(t, m, "v2_record_verdict", args, "gui_evidence_ids_csv")
	}
	if validated != nil {
		t.Fatalf("invalid CSV reached validator: %v", validated)
	}
	args["gui_evidence_ids_csv"] = "gui-accepted,gui-unknown"
	rejected(t, m, "v2_record_verdict", args, "unknown GUI evidence ID gui-unknown")
	if row := storedVerdict(); row["verdict_id"] != previous["verdict_id"] || row["gui_evidence_ids"] != nil {
		t.Fatalf("rejected GUI evidence replaced the previous verdict: %v", row)
	}

	args["gui_evidence_ids_csv"] = " gui-another, gui-accepted , gui-another "
	args["reviewer_kind"] = "external_human"
	rejected(t, m, "v2_record_verdict", args, "authenticated external")
	args["reviewer_kind"] = "mechanical_only"
	delete(args, "mechanical_evidence_id")
	rejected(t, m, "v2_record_verdict", args, "mechanical evidence")
	args["mechanical_evidence_id"] = ev["mechanical_evidence_id"]
	verdict := call(t, m, "v2_record_verdict", args)
	want := []any{"gui-another", "gui-accepted"}
	if ids, _ := verdict["gui_evidence_ids"].([]any); !slices.Equal(ids, want) || verdict["independent_verification"] != false {
		t.Fatalf("invalid GUI verdict: %v", verdict)
	}
	if !slices.Equal(validated, []string{"gui-another", "gui-accepted"}) {
		t.Fatalf("validator received %v", validated)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, runner)
	row := storedVerdict()
	if ids, _ := row["gui_evidence_ids"].([]any); !slices.Equal(ids, want) || row["verdict_id"] != verdict["verdict_id"] {
		t.Fatalf("GUI verdict did not persist: %v", row)
	}
}
