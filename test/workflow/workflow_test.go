package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func strField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func fixture(t *testing.T) (root, repo, base string) {
	t.Helper()
	root = t.TempDir()
	repo = filepath.Join(root, "p")
	testutil.WriteFile(t, filepath.Join(repo, "seed"), "seed\n")
	testutil.WriteFile(t, filepath.Join(repo, ".gitignore"), ".harness/\nignored\n")
	testutil.Git(t, repo, "init", "-b", "main")
	testutil.Git(t, repo, "add", ".")
	testutil.Git(t, repo, "commit", "-m", "base")
	return root, repo, "main@" + testutil.Git(t, repo, "rev-parse", "HEAD")
}

func call(t *testing.T, m *workflow.Manager, name string, args map[string]any) map[string]any {
	t.Helper()
	value, err := m.Call(context.Background(), name, args)
	if err != nil {
		t.Fatalf("%s(%v): %v", name, args, err)
	}
	return value.(map[string]any)
}

func rejected(t *testing.T, m *workflow.Manager, name string, args map[string]any, want string) {
	t.Helper()
	_, err := m.Call(context.Background(), name, args)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("wanted %q error from %s, got %v", want, name, err)
	}
}

func getRow(value map[string]any, key string) map[string]any {
	return value[key].(map[string]any)
}

func start(t *testing.T, root string, runner workflow.Runner) *workflow.Manager {
	t.Helper()
	return startWithOptions(t, root, runner)
}

func startWithOptions(t *testing.T, root string, runner workflow.Runner, opts ...workflow.Option) *workflow.Manager {
	t.Helper()
	m, err := workflow.New(root, runner, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func fillTaskState(t *testing.T, m *workflow.Manager, taskID string) {
	t.Helper()
	call(t, m, "task_manage", map[string]any{"action": "update", "task_id": taskID, "state": map[string]any{"pad": ""}})
	stats := m.StateStats()
	padLen := stats.MaxStateBytes - stats.CommittedBytes - stats.ReservedBytes - 8
	if padLen < 0 {
		t.Fatalf("state already exceeds target capacity: %+v", stats)
	}
	call(t, m, "task_manage", map[string]any{"action": "update", "task_id": taskID, "state": map[string]any{"pad": strings.Repeat("p", padLen)}})
}

func addTask(t *testing.T, m *workflow.Manager, id string) map[string]any {
	t.Helper()
	return getRow(call(t, m, "task_manage", map[string]any{"action": "create", "task_id": id, "title": id, "root_path": "p"}), "task")
}

func createTree(t *testing.T, m *workflow.Manager, tid, sid string) map[string]any {
	t.Helper()
	return call(t, m, "worktree_manage", map[string]any{"action": "create", "repo_path": "p", "task_id": tid, "stream_id": sid})
}

func defineStream(t *testing.T, m *workflow.Manager, tid, sid, base, glob string, extra map[string]any) map[string]any {
	t.Helper()
	args := map[string]any{"action": "define_stream", "task_id": tid, "stream_id": sid, "base_ref": base, "write_globs_csv": glob}
	for k, v := range extra {
		args[k] = v
	}
	return call(t, m, "v2_stream_plan", args)
}

func verifyPASS(t *testing.T, m *workflow.Manager, tid, sid, base, ref string) map[string]any {
	t.Helper()
	ev := call(t, m, "v2_verify_stream", map[string]any{"task_id": tid, "stream_id": sid, "expected_ref": ref, "check_commands_json": `["test -f seed"]`})
	if ev["ok"] != true {
		t.Fatalf("verification failed: %v", ev)
	}
	args := map[string]any{"task_id": tid, "stream_id": sid, "base_ref": base, "ref": ref, "verdict": "PASS", "mechanical_evidence_id": ev["mechanical_evidence_id"]}
	args["reviewer_kind"] = "external_human"
	rejected(t, m, "v2_record_verdict", args, "authenticated external")
	args["reviewer_kind"] = "mechanical_only"
	verdict := call(t, m, "v2_record_verdict", args)
	if verdict["independent_verification"] != false {
		t.Fatalf("invalid provenance: %v", verdict)
	}
	return ev
}

func boundSession(t *testing.T, m *workflow.Manager, tid, sid, ref, cmd string) map[string]any {
	t.Helper()
	args := map[string]any{"action": "schedule", "task_id": tid, "stream_id": sid, "expected_ref": ref, "command": cmd}
	return getRow(call(t, m, "task_manage", args), "session")
}

func untilStatus(t *testing.T, m *workflow.Manager, id, expected string) map[string]any {
	t.Helper()
	return testutil.WaitUntilValue(t, 5*time.Second, "session "+id+" status "+expected, func() (map[string]any, bool) {
		s := getRow(call(t, m, "worker_manage", map[string]any{"action": "session", "session_id": id}), "session")
		if s["status"] == expected {
			return s, true
		}
		if !workflow.IsSessionOpen(strField(s, "status")) {
			t.Fatalf("want %s, got %v", expected, s)
		}
		return nil, false
	})
}

// The injected runner exercises actual exit status, checkout cwd and cancellation.
// Mount policy is owned by the caller and is intentionally tested separately.
func shell(ctx context.Context, cwd, code string, _ bool) (any, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", code)
	cmd.Dir = cwd
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), err
	}
	return string(out), ctx.Err()
}

func TestWorkerDAGAndVerificationInGit(t *testing.T) {
	root, repo, base := fixture(t)
	m := start(t, root, shell)
	a, b := addTask(t, m, "build"), addTask(t, m, "other")
	if a["session_id"] == b["session_id"] {
		t.Fatal("task session IDs collided")
	}
	x, y, z := createTree(t, m, "build", "one"), createTree(t, m, "build", "two"), createTree(t, m, "build", "three")
	defineStream(t, m, "build", "two", base, "two.txt", map[string]any{"depends_csv": "one"})
	rejected(t, m, "v2_stream_plan", map[string]any{"action": "define_stream", "task_id": "build", "stream_id": "one", "base_ref": base, "write_globs_csv": "one.txt", "depends_csv": "two"}, "cycle")
	defineStream(t, m, "build", "one", base, "one.txt", nil)
	rejected(t, m, "v2_stream_plan", map[string]any{"action": "define_stream", "task_id": "build", "stream_id": "three", "base_ref": base, "write_globs_csv": "**/*.txt"}, "overlapping")
	defineStream(t, m, "build", "three", base, "three.txt", nil)
	if call(t, m, "v2_stream_plan", map[string]any{"action": "preflight", "task_id": "build"})["ok"] != true {
		t.Fatal("preflight failed")
	}
	queued := boundSession(t, m, "build", "two", strField(y, "ref"), "printf two > two.txt")
	if queued["status"] != "queued" {
		t.Fatalf("dependency launched too early: %v", queued)
	}
	one := boundSession(t, m, "build", "one", strField(x, "ref"), "printf one > one.txt")
	three := boundSession(t, m, "build", "three", strField(z, "ref"), "printf three > three.txt")
	untilStatus(t, m, strField(one, "session_id"), "succeeded")
	untilStatus(t, m, strField(three, "session_id"), "succeeded")
	if _, err := os.Stat(filepath.Join(strField(y, "worktree"), "two.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dependency ran early: %v", err)
	}
	rejected(t, m, "v2_verify_stream", map[string]any{"task_id": "build", "stream_id": "one", "check_commands": []string{"true"}}, "dirty")
	path := strField(x, "worktree")
	testutil.Git(t, path, "add", "one.txt")
	testutil.Git(t, path, "commit", "-m", "operator commit")
	oneRef := strField(x, "branch") + "@" + testutil.Git(t, path, "rev-parse", "HEAD")
	verifyPASS(t, m, "build", "one", base, oneRef)
	untilStatus(t, m, strField(queued, "session_id"), "succeeded")
	p1 := call(t, m, "task_manage", map[string]any{"action": "poll", "limit": 2, "task_id": "build"})
	if p1["has_more"] != true || len(p1["events"].([]any)) != 2 {
		t.Fatalf("bad pagination: %v", p1)
	}
	p2 := call(t, m, "task_manage", map[string]any{"action": "poll", "cursor": p1["cursor"], "task_id": "build"})
	if p2["has_more"] != false || p2["cursor"] != p2["latest_cursor"] {
		t.Fatalf("bad next page: %v", p2)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, shell)
	if got := getRow(call(t, m, "task_manage", map[string]any{"action": "get", "task_id": "build"}), "task"); got["session_id"] != a["session_id"] {
		t.Fatalf("session ID lost: %v", got)
	}
	untilStatus(t, m, strField(queued, "session_id"), "succeeded")
	testutil.Git(t, path, "commit", "--allow-empty", "-m", "advance upstream")
	if call(t, m, "v2_stream_plan", map[string]any{"action": "invalidate", "task_id": "build", "stream_id": "one"})["ok"] != false {
		t.Fatal("stale PASS accepted after restart")
	}
	testutil.Git(t, repo, "commit", "--allow-empty", "-m", "advance base")
	rejected(t, m, "task_manage", map[string]any{"action": "schedule", "task_id": "build", "stream_id": "one", "expected_ref": oneRef, "command": "true"}, "stale base")
}

func TestReadDependencyDiffInvalidation(t *testing.T) {
	root, _, base := fixture(t)
	m := start(t, root, shell)
	addTask(t, m, "read")
	producer := createTree(t, m, "read", "producer")
	consumer := createTree(t, m, "read", "consumer")
	defineStream(t, m, "read", "producer", base, "input/**", nil)
	defineStream(t, m, "read", "consumer", base, "output", map[string]any{"read_depends_csv": "producer", "read_globs_csv": "input/shared"})
	commit := func(tree map[string]any, file, content string) string {
		p := strField(tree, "worktree")
		testutil.WriteFile(t, filepath.Join(p, file), content)
		testutil.Git(t, p, "add", file)
		testutil.Git(t, p, "commit", "-m", file)
		return strField(tree, "branch") + "@" + testutil.Git(t, p, "rev-parse", "HEAD")
	}
	up := commit(producer, "input/shared", "initial")
	verifyPASS(t, m, "read", "producer", base, up)
	down := commit(consumer, "output", "output")
	verifyPASS(t, m, "read", "consumer", base, down)
	up = commit(producer, "input/other", "unread")
	verifyPASS(t, m, "read", "producer", base, up)
	args := map[string]any{"action": "invalidate", "task_id": "read", "stream_id": "consumer"}
	if result := call(t, m, "v2_stream_plan", args); result["ok"] != true {
		t.Fatalf("disjoint upstream edit invalidated evidence: %v", result)
	}
	up = commit(producer, "input/shared", "changed")
	verifyPASS(t, m, "read", "producer", base, up)
	if result := call(t, m, "v2_stream_plan", args); result["ok"] != false || !strings.Contains(fmt.Sprint(result["errors"]), "stale read dependency") {
		t.Fatalf("upstream edit to a read path was accepted: %v", result)
	}
}

func TestRestartRejectsStaleQueueAndMarksInterrupted(t *testing.T) {
	root, _, base := fixture(t)
	m := start(t, root, nil)
	task := addTask(t, m, "resume")
	x := createTree(t, m, "resume", "queued")
	y := createTree(t, m, "resume", "running")
	defineStream(t, m, "resume", "queued", base, "first", nil)
	defineStream(t, m, "resume", "running", base, "second", nil)
	statePath := filepath.Join(root, m.StateDir(), "state.json")
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate the committed state left by a manager lost before it could stop.
	var st workflow.State
	if err := json.Unmarshal([]byte(testutil.ReadFile(t, statePath)), &st); err != nil {
		t.Fatal(err)
	}
	for id, item := range map[string]map[string]any{"queued": x, "running": y} {
		st.Cursor++
		s := &workflow.Session{
			ID:         id,
			ParentID:   strField(task, "session_id"),
			TaskID:     "resume",
			StreamID:   id,
			Root:       "p",
			Worktree:   strField(item, "worktree"),
			InitialRef: strField(item, "ref"),
			BaseRef:    base,
			Command:    "false",
			Kind:       "operator_command",
			Status:     id,
			Timeout:    5,
			Created:    st.Cursor,
			Updated:    st.Cursor,
		}
		st.Sessions[id] = s
		st.Events = append(st.Events, workflow.Event{
			Cursor:    st.Cursor,
			TaskID:    s.TaskID,
			StreamID:  s.StreamID,
			SessionID: s.ID,
			Status:    id,
			At:        time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	body, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFileMode(t, statePath, body, 0o600)

	testutil.Git(t, strField(x, "worktree"), "commit", "--allow-empty", "-m", "unexpected branch movement")
	m = start(t, root, func(context.Context, string, string, bool) (any, error) {
		t.Error("stale or interrupted command launched again")
		return nil, errors.New("unexpected runner invocation")
	})
	untilStatus(t, m, "queued", "blocked")
	untilStatus(t, m, "running", "interrupted")
}

func TestIntegrationPatchAndCheck(t *testing.T) {
	root, _, base := fixture(t)
	m := start(t, root, shell)
	addTask(t, m, "join")
	x, y := createTree(t, m, "join", "one"), createTree(t, m, "join", "two")
	integration := call(t, m, "worktree_manage", map[string]any{"action": "create", "repo_path": "p", "task_id": "join", "kind": "integration"})
	for _, item := range []struct {
		id   string
		info map[string]any
	}{{"one", x}, {"two", y}} {
		defineStream(t, m, "join", item.id, base, item.id, nil)
		p := strField(item.info, "worktree")
		testutil.WriteFile(t, filepath.Join(p, item.id), item.id)
		testutil.Git(t, p, "add", item.id)
		testutil.Git(t, p, "commit", "-m", item.id)
		verifyPASS(t, m, "join", item.id, base, strField(item.info, "branch")+"@"+testutil.Git(t, p, "rev-parse", "HEAD"))
	}
	p := strField(integration, "worktree")
	testutil.Git(t, p, "merge", "--no-ff", "-m", "assembly one", strField(x, "branch"))
	testutil.Git(t, p, "merge", "--no-ff", "-m", "assembly two", strField(y, "branch"))
	ref := strField(integration, "branch") + "@" + testutil.Git(t, p, "rev-parse", "HEAD")
	ev := call(t, m, "v2_verify_integration", map[string]any{"task_id": "join", "integration_ref": ref, "check_commands": []string{"test -f one && test -f two"}})
	if ev["ok"] != true {
		t.Fatalf("combined checks failed: %v", ev)
	}
	v := call(t, m, "v2_stream_plan", map[string]any{"action": "join_check", "task_id": "join", "integration_ref": ref})
	if v["ok"] != true || v["combined_mechanical_evidence_id"] != ev["mechanical_evidence_id"] || v["landing_allowed"] != false {
		t.Fatalf("invalid combined evidence: %v", v)
	}
	testutil.Git(t, p, "commit", "--allow-empty", "-m", "unreviewed")
	ref = strField(integration, "branch") + "@" + testutil.Git(t, p, "rev-parse", "HEAD")
	v = call(t, m, "v2_stream_plan", map[string]any{"action": "join_check", "task_id": "join", "integration_ref": ref})
	if v["ok"] != false {
		t.Fatalf("unreviewed commit accepted: %v", v)
	}
}

func TestWorktreeRootAdmission(t *testing.T) {
	root, repo, _ := fixture(t)
	m := start(t, root, nil)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	const originalExclude = "# local exclude\n"
	testutil.WriteFile(t, exclude, originalExclude)

	denied := errors.New("primary repository has no startup-reserved .wt directory")
	calls := 0
	validate := func(repoRoot string) error {
		calls++
		if repoRoot != repo {
			t.Fatalf("validator received %q, want primary root %q", repoRoot, repo)
		}
		return denied
	}
	m.SetWorktreeRootValidator(validate)
	addTask(t, m, "admission")
	args := map[string]any{"action": "create", "repo_path": "p", "task_id": "admission", "stream_id": "one"}
	checkDenied := func() {
		t.Helper()
		if _, err := m.Call(context.Background(), "worktree_manage", args); err != denied {
			t.Fatalf("creation returned %v, want %v", err, denied)
		}
	}
	checkDenied()
	if _, err := os.Lstat(filepath.Join(repo, ".wt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected creation left a worktree directory: %v", err)
	}
	if refs := testutil.Git(t, repo, "for-each-ref", "--format=%(refname)", "refs/heads/wt/admission/one"); refs != "" {
		t.Fatalf("rejected creation left a branch: %s", refs)
	}
	if body := testutil.ReadFile(t, exclude); body != originalExclude {
		t.Fatalf("rejected creation changed Git excludes: %q", body)
	}

	m.SetWorktreeRootValidator(nil)
	path := call(t, m, "worktree_manage", args)["worktree"]
	m.SetWorktreeRootValidator(validate)
	args["recover"] = true
	checkDenied()
	for _, action := range []string{"verify", "list", "remove"} {
		if row := call(t, m, "worktree_manage", map[string]any{"action": action, "repo_path": "p", "path": path}); row["ok"] != true {
			t.Fatalf("%s failed with an active validator: %v", action, row)
		}
	}
	if calls != 2 {
		t.Fatalf("wanted one validation each for creation and recovery, got %d", calls)
	}
}

func TestWorktreeProtectionAndPerCommitOwnership(t *testing.T) {
	root, repo, base := fixture(t)
	m := start(t, root, shell)
	addTask(t, m, "task")
	rejected(t, m, "project_manage", map[string]any{"action": "upsert", "name": "escape", "root_path": "../"}, "outside workspace")
	if err := os.Symlink(repo, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", map[string]any{"action": "upsert", "name": "link", "root_path": "alias"}, "symlink")
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	testutil.WriteFileMode(t, hook, []byte("#!/bin/sh\ntouch hook-ran\n"), 0o700)
	monitor := filepath.Join(root, "monitor")
	marker := filepath.Join(root, "monitor-ran")
	testutil.WriteFileMode(t, monitor, []byte(fmt.Sprintf("#!/bin/sh\ntouch '%s'\n", marker)), 0o700)
	testutil.Git(t, repo, "config", "core.fsmonitor", monitor)
	t.Setenv("GIT_DIR", filepath.Join(root, "invalid.git"))
	x := createTree(t, m, "task", "one")
	p := strField(x, "worktree")
	if _, err := os.Stat(filepath.Join(p, "hook-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook executed: %v", err)
	}
	defineStream(t, m, "task", "one", base, "owned", nil)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fsmonitor executed: %v", err)
	}
	testutil.Git(t, repo, "config", "--unset", "core.fsmonitor")
	testutil.WriteFile(t, filepath.Join(p, "outside"), "forbidden")
	testutil.Git(t, p, "add", "outside")
	testutil.Git(t, p, "commit", "-m", "forbidden")
	testutil.Git(t, p, "rm", "outside")
	testutil.WriteFile(t, filepath.Join(p, "owned"), "allowed")
	testutil.Git(t, p, "add", "owned")
	testutil.Git(t, p, "commit", "-m", "hide forbidden change")
	rejected(t, m, "v2_verify_stream", map[string]any{"task_id": "task", "stream_id": "one", "check_commands": []string{"true"}}, "out-of-ownership")
	admin := strField(x, "git_dir")
	testutil.WriteFile(t, filepath.Join(admin, "gitdir"), filepath.Join(root, "unexpected")+"\n")
	rejected(t, m, "worktree_manage", map[string]any{"action": "verify", "repo_path": "p", "path": p}, "stale worktree registration")
	testutil.WriteFile(t, filepath.Join(admin, "gitdir"), filepath.Join(p, ".git")+"\n")
	testutil.Git(t, repo, "config", "filter.bad.smudge", "sh -c 'touch hook-ran'")
	rejected(t, m, "worktree_manage", map[string]any{"action": "list", "repo_path": "p"}, "unsafe Git config")
	testutil.Git(t, repo, "config", "--unset", "filter.bad.smudge")
	u := createTree(t, m, "unbound", "clean")
	unboundPath := strField(u, "worktree")
	testutil.WriteFile(t, filepath.Join(unboundPath, "ignored"), "uncommitted")
	args := map[string]any{"action": "remove", "repo_path": "p", "path": unboundPath}
	rejected(t, m, "worktree_manage", args, "dirty")
	if err := os.Remove(filepath.Join(unboundPath, "ignored")); err != nil {
		t.Fatal(err)
	}
	if call(t, m, "worktree_manage", args)["ok"] != true {
		t.Fatal("safe worktree removal failed")
	}
}

func TestCancellationReadOnlyAndHandoff(t *testing.T) {
	root, _, base := fixture(t)
	started := make(chan string, 4)
	runner := func(ctx context.Context, cwd, code string, readOnly bool) (any, error) {
		switch code {
		case "block":
			started <- cwd
			<-ctx.Done()
			return nil, ctx.Err()
		case "mutate":
			if !readOnly {
				return nil, errors.New("expected read-only pin")
			}
			return nil, os.WriteFile(filepath.Join(cwd, "ignored"), []byte("unexpected"), 0o600)
		}
		return shell(ctx, cwd, code, readOnly)
	}
	m := start(t, root, runner)
	addTask(t, m, "cancel")
	x, y, z := createTree(t, m, "cancel", "one"), createTree(t, m, "cancel", "two"), createTree(t, m, "cancel", "chat")
	defineStream(t, m, "cancel", "one", base, "one", nil)
	defineStream(t, m, "cancel", "two", base, "two", nil)
	defineStream(t, m, "cancel", "chat", base, "chat", nil)
	s1, s2 := boundSession(t, m, "cancel", "one", strField(x, "ref"), "block"), boundSession(t, m, "cancel", "two", strField(y, "ref"), "block")
	for range 2 {
		testutil.WaitForChan(t, started, 5*time.Second, "concurrent worker start")
	}
	call(t, m, "worker_manage", map[string]any{"action": "cancel", "session_id": s1["session_id"]})
	untilStatus(t, m, strField(s1, "session_id"), "cancelled")
	zpath := strField(z, "worktree")
	h := getRow(call(t, m, "task_manage", map[string]any{"action": "handoff", "task_id": "cancel", "stream_id": "chat", "expected_ref": z["ref"], "handoff": "Human opens a Gemini chat and returns a summary"}), "session")
	testutil.WriteFile(t, filepath.Join(zpath, "chat"), "returned changes")
	testutil.Git(t, zpath, "add", "chat")
	testutil.Git(t, zpath, "commit", "-m", "human checkpoint")
	ref := strField(z, "branch") + "@" + testutil.Git(t, zpath, "rev-parse", "HEAD")
	r := call(t, m, "task_manage", map[string]any{"action": "complete_handoff", "session_id": h["session_id"], "expected_ref": ref, "result": "reported_complete", "summary": "Human reported completion"})
	if r["independent_verification"] != false {
		t.Fatalf("handoff forged independence: %v", r)
	}
	mut := call(t, m, "v2_verify_stream", map[string]any{"task_id": "cancel", "stream_id": "chat", "check_commands": []string{"mutate"}})
	if mut["status"] != "READONLY_VIOLATION" || mut["ok"] != false {
		t.Fatalf("mutation got PASS: %v", mut)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, runner)
	untilStatus(t, m, strField(s2, "session_id"), "cancelled")
}

func TestBubblewrapCheckoutBoundary(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap unavailable")
	}
	root, repo, base := fixture(t)
	bwrapArgs := []string{"--unshare-net", "--unshare-pid", "--die-with-parent", "--new-session", "--clearenv", "--setenv", "PATH", "/usr/bin:/bin", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"}
	for _, dir := range []string{"/bin", "/usr", "/lib", "/lib64"} {
		bwrapArgs = append(bwrapArgs, "--ro-bind-try", dir, dir)
	}
	if out, err := exec.Command(bwrap, append(append([]string{}, bwrapArgs...), "--", "/bin/true")...).CombinedOutput(); err != nil {
		t.Skipf("bwrap namespace unavailable: %v %s", err, out)
	}
	runner := func(ctx context.Context, cwd, script string, readOnly bool) (any, error) {
		args := append(append([]string{}, bwrapArgs...), "--ro-bind", root, root, "--tmpfs", filepath.Join(root, ".harness"))
		if !readOnly {
			args = append(args, "--bind", cwd, cwd)
		}
		args = append(args, "--chdir", cwd, "--", "/bin/sh", "-c", script)
		cmd := exec.CommandContext(ctx, bwrap, args...)
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	m := start(t, root, runner)
	addTask(t, m, "sandbox")
	x := createTree(t, m, "sandbox", "one")
	y := createTree(t, m, "sandbox", "other")
	defineStream(t, m, "sandbox", "one", base, "owned", nil)
	defineStream(t, m, "sandbox", "other", base, "other", nil)
	failure := boundSession(t, m, "sandbox", "other", strField(y, "ref"), "exit 7")
	untilStatus(t, m, strField(failure, "session_id"), "failed")
	overreach := boundSession(t, m, "sandbox", "other", strField(y, "ref"), "printf bad > unexpected")
	finished := untilStatus(t, m, strField(overreach, "session_id"), "failed")
	if !strings.Contains(strField(finished, "reason"), "out-of-ownership") {
		t.Fatalf("worker escaped its post-run ownership check: %v", finished)
	}
	p := strField(x, "worktree")
	script := fmt.Sprintf("set -eu; printf valid > owned; ! touch '%s/denied'; ! touch '%s/denied'; ! touch '%s/denied'; ! test -e '%s/.harness/state/workflow-go-v1/lock'", repo, strField(y, "worktree"), strField(x, "git_dir"), root)
	s := boundSession(t, m, "sandbox", "one", strField(x, "ref"), script)
	untilStatus(t, m, strField(s, "session_id"), "succeeded")
	testutil.Git(t, p, "add", "owned")
	testutil.Git(t, p, "commit", "-m", "operator inspected and committed")
	ref := strField(x, "branch") + "@" + testutil.Git(t, p, "rev-parse", "HEAD")
	v := call(t, m, "v2_verify_stream", map[string]any{
		"task_id": "sandbox", "stream_id": "one", "expected_ref": ref,
		"check_commands": []string{"set -eu; test -f owned; ! touch denied"},
	})
	if v["ok"] != true {
		t.Fatalf("read-only runner failed: %v", v)
	}
}

func TestContextSkillsAndRecovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, _, _ := fixture(t)
	testutil.WriteFile(t, filepath.Join(root, ".harness/state/harness.sqlite3"), "legacy")
	testutil.WriteFile(t, filepath.Join(root, "skills/guide/SKILL.md"), "---\nname: guide\ndescription: general\n---\nWorkspace body")
	testutil.WriteFile(t, filepath.Join(root, "p/skills/guide/SKILL.md"), "---\nname: guide\ndescription: project\n---\nProject body")
	testutil.WriteFile(t, filepath.Join(root, "p/skills/guide/references/detail.md"), "Only load on request")
	m := start(t, root, nil)
	if _, err := workflow.New(root, nil); err == nil {
		t.Fatal("second manager acquired the state lock")
	}
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})
	testutil.WriteFile(t, filepath.Join(root, "AGENTS.md"), "global instructions\n")
	testutil.WriteFile(t, filepath.Join(root, "p/AGENTS.md"), "project instructions\n")
	testutil.WriteFile(t, filepath.Join(root, "p/GEMINI.md"), "project gemini rules\n")
	testutil.WriteFile(t, filepath.Join(root, "IDENTITY.md"), "ignored identity\n")
	testutil.WriteFile(t, filepath.Join(root, "PERSONALITY.md"), "ignored personality\n")
	testutil.WriteFile(t, filepath.Join(root, "p/MEMORY.md"), "ignored memory\n")
	rejected(t, m, "memory_manage", map[string]any{"action": "read"}, "unknown workflow tool")
	boot := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "p"})
	ctxMap := getRow(boot, "effective_context")
	merged := strField(ctxMap, "merged_content")
	if !strings.Contains(merged, "project instructions") {
		t.Fatalf("bad AGENTS.md context in merged_content: %v", boot)
	}
	if !strings.Contains(merged, "project gemini rules") {
		t.Fatalf("bad GEMINI.md context in merged_content: %v", boot)
	}
	if strField(getRow(ctxMap, "AGENTS.md"), "source") != "project" || strField(getRow(ctxMap, "AGENTS.md"), "content") != "" {
		t.Fatalf("expected deduplicated AGENTS.md entry with source=project and empty content: %v", ctxMap)
	}
	if strField(getRow(ctxMap, "GEMINI.md"), "source") != "project" || strField(getRow(ctxMap, "GEMINI.md"), "content") != "" {
		t.Fatalf("expected deduplicated GEMINI.md entry with source=project and empty content: %v", ctxMap)
	}
	for _, removed := range []string{"IDENTITY.md", "PERSONALITY.md", "MEMORY.md"} {
		if _, exists := ctxMap[removed]; exists {
			t.Fatalf("conversational context file %s should not be loaded: %v", removed, ctxMap)
		}
	}
	if len(boot["legacy_quarantined"].([]any)) != 1 {
		t.Fatalf("legacy state not quarantined: %v", boot)
	}
	skills := call(t, m, "skill_list", map[string]any{"project_id": "p"})
	item := skills["skills"].([]any)[0].(map[string]any)
	if item["content"] != nil || item["scope"] != "project" {
		t.Fatalf("bad skill discovery: %v", item)
	}
	entry := call(t, m, "skill_manage", map[string]any{"project_id": "p", "name": "guide"})
	if !strings.Contains(strField(entry, "content"), "Project body") || len(entry["references"].([]any)) != 1 {
		t.Fatalf("bad entrypoint: %v", entry)
	}
	detail := call(t, m, "skill_manage", map[string]any{"action": "read_file", "project_id": "p", "name": "guide", "path": "references/detail.md"})
	if detail["content"] != "Only load on request" {
		t.Fatalf("bad skill file: %v", detail)
	}
	if err := os.Symlink(filepath.Join(root, ".harness/state/harness.sqlite3"), filepath.Join(root, "p/skills/guide/references/leak.md")); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "skill_manage", map[string]any{"action": "read_file", "project_id": "p", "name": "guide", "path": "references/leak.md"}, "symlink")
	ledgerArgs := func(act string, v map[string]any) map[string]any {
		a := map[string]any{"task_id": "repair", "action": act}
		if act != "status" {
			a["scope"], a["evidence"] = "stream", "observed evidence"
		}
		for k, x := range v {
			a[k] = x
		}
		return a
	}
	ledgerCall := func(act string, v map[string]any) map[string]any {
		return call(t, m, "recovery_ledger", ledgerArgs(act, v))
	}
	if ledgerCall("status", nil)["initialized"] != false {
		t.Fatal("ledger not lazy")
	}
	ledgerCall("baseline", map[string]any{"failures_csv": "broken"})
	for i := 1; i <= 2; i++ {
		ledgerCall("begin", map[string]any{"attempt": i, "kind": "edit"})
		ledgerCall("finish", map[string]any{"attempt": i, "result": "fail", "failures_csv": "broken"})
	}
	rejected(t, m, "recovery_ledger", ledgerArgs("begin", map[string]any{"attempt": 3, "kind": "edit"}), "change_strategy")
	ledgerCall("assumption", nil)
	ledgerCall("strategy", nil)
	ledgerCall("replan", nil)
	ledgerCall("begin", map[string]any{"attempt": 3, "kind": "recheck"})
	state := getRow(getRow(ledgerCall("finish", map[string]any{"attempt": 3, "result": "fail", "failures_csv": "broken"}), "scopes"), "stream")
	if state["reason"] != "failure_recurred_after_replan" {
		t.Fatalf("wrong recovery state: %v", state)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, nil)
	state = getRow(getRow(ledgerCall("status", nil), "scopes"), "stream")
	if state["reason"] != "failure_recurred_after_replan" {
		t.Fatalf("recovery state lost: %v", state)
	}
	if _, err := os.Stat(filepath.Join(root, ".harness/state/harness.sqlite3")); err != nil {
		t.Fatal(fmt.Errorf("legacy state changed: %w", err))
	}
}
