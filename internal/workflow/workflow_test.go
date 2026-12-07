package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func command(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Workflow Test", "-c", "user.email=workflow@example.invalid"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (root, repo, base string) {
	t.Helper()
	root = t.TempDir()
	repo = filepath.Join(root, "p")
	writeFile(t, filepath.Join(repo, "seed"), "seed\n")
	writeFile(t, filepath.Join(repo, ".gitignore"), ".harness/\nignored\n")
	command(t, repo, "init", "-b", "main")
	command(t, repo, "add", ".")
	command(t, repo, "commit", "-m", "base")
	return root, repo, "main@" + command(t, repo, "rev-parse", "HEAD")
}

func call(t *testing.T, m *Manager, name string, args record) record {
	t.Helper()
	value, err := m.Call(context.Background(), name, args)
	if err != nil {
		t.Fatalf("%s(%v): %v", name, args, err)
	}
	return value.(map[string]any)
}

func rejected(t *testing.T, m *Manager, name string, args record, want string) {
	t.Helper()
	_, err := m.Call(context.Background(), name, args)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("wanted %q error from %s, got %v", want, name, err)
	}
}

func getRow(value record, key string) record { return value[key].(map[string]any) }

func start(t *testing.T, root string, runner Runner) *Manager {
	t.Helper()
	m, err := New(root, runner)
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

func addTask(t *testing.T, m *Manager, id string) record {
	t.Helper()
	return getRow(call(t, m, "task_manage", record{"action": "create", "task_id": id, "title": id, "root_path": "p"}), "task")
}

func createTree(t *testing.T, m *Manager, tid, sid string) record {
	t.Helper()
	return call(t, m, "worktree_manage", record{"action": "create", "repo_path": "p", "task_id": tid, "stream_id": sid})
}

func defineStream(t *testing.T, m *Manager, tid, sid, base, glob string, extra record) record {
	t.Helper()
	args := record{"action": "define_stream", "task_id": tid, "stream_id": sid, "base_ref": base, "write_globs_csv": glob}
	for k, v := range extra {
		args[k] = v
	}
	return call(t, m, "v2_stream_plan", args)
}

func verifyPASS(t *testing.T, m *Manager, tid, sid, base, ref string) record {
	t.Helper()
	ev := call(t, m, "v2_verify_stream", record{"task_id": tid, "stream_id": sid, "expected_ref": ref, "check_commands_json": `["test -f seed"]`})
	if ev["ok"] != true {
		t.Fatalf("verification failed: %v", ev)
	}
	args := record{"task_id": tid, "stream_id": sid, "base_ref": base, "ref": ref, "verdict": "PASS", "mechanical_evidence_id": ev["mechanical_evidence_id"]}
	args["reviewer_kind"] = "external_human"
	rejected(t, m, "v2_record_verdict", args, "authenticated external")
	args["reviewer_kind"] = "mechanical_only"
	verdict := call(t, m, "v2_record_verdict", args)
	if verdict["independent_verification"] != false {
		t.Fatalf("invalid provenance: %v", verdict)
	}
	return ev
}

func boundSession(t *testing.T, m *Manager, tid, sid, ref, cmd string) record {
	t.Helper()
	args := record{"action": "schedule", "task_id": tid, "stream_id": sid, "expected_ref": ref, "command": cmd}
	return getRow(call(t, m, "task_manage", args), "session")
}

func untilStatus(t *testing.T, m *Manager, id, expected string) record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := getRow(call(t, m, "worker_manage", record{"action": "session", "session_id": id}), "session")
		if s["status"] == expected {
			return s
		}
		if !sessionOpen(str(s, "status")) || time.Now().After(deadline) {
			t.Fatalf("want %s, got %v", expected, s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The injected runner exercises actual exit status, checkout cwd and cancellation.
// Mount policy is owned by the caller and is intentionally tested separately.
func shell(ctx context.Context, cwd, code string, readOnly bool) (any, error) {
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
	defineStream(t, m, "build", "two", base, "two.txt", record{"depends_csv": "one"})
	rejected(t, m, "v2_stream_plan", record{"action": "define_stream", "task_id": "build", "stream_id": "one", "base_ref": base, "write_globs_csv": "one.txt", "depends_csv": "two"}, "cycle")
	defineStream(t, m, "build", "one", base, "one.txt", nil)
	rejected(t, m, "v2_stream_plan", record{"action": "define_stream", "task_id": "build", "stream_id": "three", "base_ref": base, "write_globs_csv": "**/*.txt"}, "overlapping")
	defineStream(t, m, "build", "three", base, "three.txt", nil)
	if call(t, m, "v2_stream_plan", record{"action": "preflight", "task_id": "build"})["ok"] != true {
		t.Fatal("preflight failed")
	}
	queued := boundSession(t, m, "build", "two", str(y, "ref"), "printf two > two.txt")
	if queued["status"] != "queued" {
		t.Fatalf("dependency launched too early: %v", queued)
	}
	one := boundSession(t, m, "build", "one", str(x, "ref"), "printf one > one.txt")
	three := boundSession(t, m, "build", "three", str(z, "ref"), "printf three > three.txt")
	untilStatus(t, m, str(one, "session_id"), "succeeded")
	untilStatus(t, m, str(three, "session_id"), "succeeded")
	if _, err := os.Stat(filepath.Join(str(y, "worktree"), "two.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dependency ran early: %v", err)
	}
	rejected(t, m, "v2_verify_stream", record{"task_id": "build", "stream_id": "one", "check_commands": []string{"true"}}, "dirty")
	path := str(x, "worktree")
	command(t, path, "add", "one.txt")
	command(t, path, "commit", "-m", "operator commit")
	oneRef := str(x, "branch") + "@" + command(t, path, "rev-parse", "HEAD")
	verifyPASS(t, m, "build", "one", base, oneRef)
	untilStatus(t, m, str(queued, "session_id"), "succeeded")
	p1 := call(t, m, "task_manage", record{"action": "poll", "limit": 2, "task_id": "build"})
	if p1["has_more"] != true || len(p1["events"].([]any)) != 2 {
		t.Fatalf("bad pagination: %v", p1)
	}
	p2 := call(t, m, "task_manage", record{"action": "poll", "cursor": p1["cursor"], "task_id": "build"})
	if p2["has_more"] != false || p2["cursor"] != p2["latest_cursor"] {
		t.Fatalf("bad next page: %v", p2)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, shell)
	if got := getRow(call(t, m, "task_manage", record{"action": "get", "task_id": "build"}), "task"); got["session_id"] != a["session_id"] {
		t.Fatalf("session ID lost: %v", got)
	}
	untilStatus(t, m, str(queued, "session_id"), "succeeded")
	command(t, path, "commit", "--allow-empty", "-m", "advance upstream")
	if call(t, m, "v2_stream_plan", record{"action": "invalidate", "task_id": "build", "stream_id": "one"})["ok"] != false {
		t.Fatal("stale PASS accepted after restart")
	}
	command(t, repo, "commit", "--allow-empty", "-m", "advance base")
	rejected(t, m, "task_manage", record{"action": "schedule", "task_id": "build", "stream_id": "one", "expected_ref": oneRef, "command": "true"}, "stale base")
}

func TestReadDependencyDiffInvalidation(t *testing.T) {
	root, _, base := fixture(t)
	m := start(t, root, shell)
	addTask(t, m, "read")
	producer := createTree(t, m, "read", "producer")
	consumer := createTree(t, m, "read", "consumer")
	defineStream(t, m, "read", "producer", base, "input/**", nil)
	defineStream(t, m, "read", "consumer", base, "output", record{"read_depends_csv": "producer", "read_globs_csv": "input/shared"})
	commit := func(tree record, file, content string) string {
		p := str(tree, "worktree")
		writeFile(t, filepath.Join(p, file), content)
		command(t, p, "add", file)
		command(t, p, "commit", "-m", file)
		return str(tree, "branch") + "@" + command(t, p, "rev-parse", "HEAD")
	}
	up := commit(producer, "input/shared", "initial")
	verifyPASS(t, m, "read", "producer", base, up)
	down := commit(consumer, "output", "output")
	verifyPASS(t, m, "read", "consumer", base, down)
	up = commit(producer, "input/other", "unread")
	verifyPASS(t, m, "read", "producer", base, up)
	args := record{"action": "invalidate", "task_id": "read", "stream_id": "consumer"}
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
	// Simulate the committed state left by a manager lost before it could stop.
	m.mu.Lock()
	for id, item := range map[string]record{"queued": x, "running": y} {
		s := &session{ID: id, ParentID: str(task, "session_id"), TaskID: "resume", StreamID: id, Root: "p", Worktree: str(item, "worktree"),
			InitialRef: str(item, "ref"), BaseRef: base, Command: "false", Kind: "operator_command", Timeout: 5}
		m.state.Sessions[id] = s
		m.transition(s, id, "")
	}
	if err := m.persist(); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.mu.Unlock()
	// Release the process resources without running graceful Stop.
	m.files.Close()
	m.lock.Close()
	m.cancel()
	m.closeOnce.Do(func() {})
	command(t, str(x, "worktree"), "commit", "--allow-empty", "-m", "unexpected branch movement")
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
	integration := call(t, m, "worktree_manage", record{"action": "create", "repo_path": "p", "task_id": "join", "kind": "integration"})
	for _, item := range []struct {
		id   string
		info record
	}{{"one", x}, {"two", y}} {
		defineStream(t, m, "join", item.id, base, item.id, nil)
		p := str(item.info, "worktree")
		writeFile(t, filepath.Join(p, item.id), item.id)
		command(t, p, "add", item.id)
		command(t, p, "commit", "-m", item.id)
		verifyPASS(t, m, "join", item.id, base, str(item.info, "branch")+"@"+command(t, p, "rev-parse", "HEAD"))
	}
	p := str(integration, "worktree")
	command(t, p, "merge", "--no-ff", "-m", "assembly one", str(x, "branch"))
	command(t, p, "merge", "--no-ff", "-m", "assembly two", str(y, "branch"))
	ref := str(integration, "branch") + "@" + command(t, p, "rev-parse", "HEAD")
	ev := call(t, m, "v2_verify_integration", record{"task_id": "join", "integration_ref": ref, "check_commands": []string{"test -f one && test -f two"}})
	if ev["ok"] != true {
		t.Fatalf("combined checks failed: %v", ev)
	}
	v := call(t, m, "v2_stream_plan", record{"action": "join_check", "task_id": "join", "integration_ref": ref})
	if v["ok"] != true || v["combined_mechanical_evidence_id"] != ev["mechanical_evidence_id"] || v["landing_allowed"] != false {
		t.Fatalf("invalid combined evidence: %v", v)
	}
	command(t, p, "commit", "--allow-empty", "-m", "unreviewed")
	ref = str(integration, "branch") + "@" + command(t, p, "rev-parse", "HEAD")
	v = call(t, m, "v2_stream_plan", record{"action": "join_check", "task_id": "join", "integration_ref": ref})
	if v["ok"] != false {
		t.Fatalf("unreviewed commit accepted: %v", v)
	}
}

func TestWorktreeRootAdmission(t *testing.T) {
	root, repo, _ := fixture(t)
	m := start(t, root, nil)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	const originalExclude = "# local exclude\n"
	writeFile(t, exclude, originalExclude)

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
	args := record{"action": "create", "repo_path": "p", "task_id": "admission", "stream_id": "one"}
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
	if refs := command(t, repo, "for-each-ref", "--format=%(refname)", "refs/heads/wt/admission/one"); refs != "" {
		t.Fatalf("rejected creation left a branch: %s", refs)
	}
	if body, err := os.ReadFile(exclude); err != nil || string(body) != originalExclude {
		t.Fatalf("rejected creation changed Git excludes: %q, %v", body, err)
	}

	m.SetWorktreeRootValidator(nil)
	path := call(t, m, "worktree_manage", args)["worktree"]
	m.SetWorktreeRootValidator(validate)
	args["recover"] = true
	checkDenied()
	for _, action := range []string{"verify", "list", "remove"} {
		if row := call(t, m, "worktree_manage", record{"action": action, "repo_path": "p", "path": path}); row["ok"] != true {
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
	rejected(t, m, "project_manage", record{"action": "upsert", "name": "escape", "root_path": "../"}, "outside workspace")
	if err := os.Symlink(repo, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", record{"action": "upsert", "name": "link", "root_path": "alias"}, "symlink")
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	writeFile(t, hook, "#!/bin/sh\ntouch hook-ran\n")
	if err := os.Chmod(hook, 0700); err != nil {
		t.Fatal(err)
	}
	monitor := filepath.Join(root, "monitor")
	marker := filepath.Join(root, "monitor-ran")
	writeFile(t, monitor, fmt.Sprintf("#!/bin/sh\ntouch '%s'\n", marker))
	if err := os.Chmod(monitor, 0700); err != nil {
		t.Fatal(err)
	}
	command(t, repo, "config", "core.fsmonitor", monitor)
	t.Setenv("GIT_DIR", filepath.Join(root, "invalid.git"))
	x := createTree(t, m, "task", "one")
	p := str(x, "worktree")
	if _, err := os.Stat(filepath.Join(p, "hook-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook executed: %v", err)
	}
	defineStream(t, m, "task", "one", base, "owned", nil)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fsmonitor executed: %v", err)
	}
	command(t, repo, "config", "--unset", "core.fsmonitor")
	writeFile(t, filepath.Join(p, "outside"), "forbidden")
	command(t, p, "add", "outside")
	command(t, p, "commit", "-m", "forbidden")
	command(t, p, "rm", "outside")
	writeFile(t, filepath.Join(p, "owned"), "allowed")
	command(t, p, "add", "owned")
	command(t, p, "commit", "-m", "hide forbidden change")
	rejected(t, m, "v2_verify_stream", record{"task_id": "task", "stream_id": "one", "check_commands": []string{"true"}}, "out-of-ownership")
	admin := str(x, "git_dir")
	writeFile(t, filepath.Join(admin, "gitdir"), filepath.Join(root, "unexpected")+"\n")
	rejected(t, m, "worktree_manage", record{"action": "verify", "repo_path": "p", "path": p}, "stale worktree registration")
	writeFile(t, filepath.Join(admin, "gitdir"), filepath.Join(p, ".git")+"\n")
	command(t, repo, "config", "filter.bad.smudge", "sh -c 'touch hook-ran'")
	rejected(t, m, "worktree_manage", record{"action": "list", "repo_path": "p"}, "unsafe Git config")
	command(t, repo, "config", "--unset", "filter.bad.smudge")
	u := createTree(t, m, "unbound", "clean")
	unboundPath := str(u, "worktree")
	writeFile(t, filepath.Join(unboundPath, "ignored"), "uncommitted")
	args := record{"action": "remove", "repo_path": "p", "path": unboundPath}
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
			return nil, os.WriteFile(filepath.Join(cwd, "ignored"), []byte("unexpected"), 0600)
		}
		return shell(ctx, cwd, code, readOnly)
	}
	m := start(t, root, runner)
	addTask(t, m, "cancel")
	x, y, z := createTree(t, m, "cancel", "one"), createTree(t, m, "cancel", "two"), createTree(t, m, "cancel", "chat")
	defineStream(t, m, "cancel", "one", base, "one", nil)
	defineStream(t, m, "cancel", "two", base, "two", nil)
	defineStream(t, m, "cancel", "chat", base, "chat", nil)
	s1, s2 := boundSession(t, m, "cancel", "one", str(x, "ref"), "block"), boundSession(t, m, "cancel", "two", str(y, "ref"), "block")
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("workers did not run concurrently")
		}
	}
	call(t, m, "worker_manage", record{"action": "cancel", "session_id": s1["session_id"]})
	untilStatus(t, m, str(s1, "session_id"), "cancelled")
	zpath := str(z, "worktree")
	h := getRow(call(t, m, "task_manage", record{"action": "handoff", "task_id": "cancel", "stream_id": "chat", "expected_ref": z["ref"], "handoff": "Human opens a Gemini chat and returns a summary"}), "session")
	writeFile(t, filepath.Join(zpath, "chat"), "returned changes")
	command(t, zpath, "add", "chat")
	command(t, zpath, "commit", "-m", "human checkpoint")
	ref := str(z, "branch") + "@" + command(t, zpath, "rev-parse", "HEAD")
	r := call(t, m, "task_manage", record{"action": "complete_handoff", "session_id": h["session_id"], "expected_ref": ref, "result": "reported_complete", "summary": "Human reported completion"})
	if r["independent_verification"] != false {
		t.Fatalf("handoff forged independence: %v", r)
	}
	mut := call(t, m, "v2_verify_stream", record{"task_id": "cancel", "stream_id": "chat", "check_commands": []string{"mutate"}})
	if mut["status"] != "READONLY_VIOLATION" || mut["ok"] != false {
		t.Fatalf("mutation got PASS: %v", mut)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, runner)
	untilStatus(t, m, str(s2, "session_id"), "cancelled")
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
	failure := boundSession(t, m, "sandbox", "other", str(y, "ref"), "exit 7")
	untilStatus(t, m, str(failure, "session_id"), "failed")
	overreach := boundSession(t, m, "sandbox", "other", str(y, "ref"), "printf bad > unexpected")
	finished := untilStatus(t, m, str(overreach, "session_id"), "failed")
	if !strings.Contains(str(finished, "reason"), "out-of-ownership") {
		t.Fatalf("worker escaped its post-run ownership check: %v", finished)
	}
	p := str(x, "worktree")
	script := fmt.Sprintf("set -eu; printf valid > owned; ! touch '%s/denied'; ! touch '%s/denied'; ! touch '%s/denied'; ! test -e '%s/.harness/state/workflow-go-v1/lock'", repo, str(y, "worktree"), str(x, "git_dir"), root)
	s := boundSession(t, m, "sandbox", "one", str(x, "ref"), script)
	untilStatus(t, m, str(s, "session_id"), "succeeded")
	command(t, p, "add", "owned")
	command(t, p, "commit", "-m", "operator inspected and committed")
	ref := str(x, "branch") + "@" + command(t, p, "rev-parse", "HEAD")
	v := call(t, m, "v2_verify_stream", record{"task_id": "sandbox", "stream_id": "one", "expected_ref": ref,
		"check_commands": []string{"set -eu; test -f owned; ! touch denied"}})
	if v["ok"] != true {
		t.Fatalf("read-only runner failed: %v", v)
	}
}

func TestContextSkillsAndRecovery(t *testing.T) {
	root, _, _ := fixture(t)
	writeFile(t, filepath.Join(root, ".harness/state/harness.sqlite3"), "legacy")
	writeFile(t, filepath.Join(root, "skills/guide/SKILL.md"), "---\nname: guide\ndescription: general\n---\nWorkspace body")
	writeFile(t, filepath.Join(root, "p/skills/guide/SKILL.md"), "---\nname: guide\ndescription: project\n---\nProject body")
	writeFile(t, filepath.Join(root, "p/skills/guide/references/detail.md"), "Only load on request")
	m := start(t, root, nil)
	if _, err := New(root, nil); err == nil {
		t.Fatal("second manager acquired the state lock")
	}
	call(t, m, "project_manage", record{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})
	writeFile(t, filepath.Join(root, "AGENTS.md"), "global instructions\n")
	writeFile(t, filepath.Join(root, "p/AGENTS.md"), "project instructions\n")
	writeFile(t, filepath.Join(root, "p/GEMINI.md"), "project gemini rules\n")
	writeFile(t, filepath.Join(root, "IDENTITY.md"), "ignored identity\n")
	writeFile(t, filepath.Join(root, "PERSONALITY.md"), "ignored personality\n")
	writeFile(t, filepath.Join(root, "p/MEMORY.md"), "ignored memory\n")
	rejected(t, m, "memory_manage", record{"action": "read"}, "unknown workflow tool")
	boot := call(t, m, "workspace_bootstrap", record{"project_id": "p"})
	ctxMap := getRow(boot, "effective_context")
	if got := str(getRow(ctxMap, "AGENTS.md"), "content"); !strings.Contains(got, "project instructions") {
		t.Fatalf("bad AGENTS.md context: %v", boot)
	}
	if got := str(getRow(ctxMap, "GEMINI.md"), "content"); !strings.Contains(got, "project gemini rules") {
		t.Fatalf("bad GEMINI.md context: %v", boot)
	}
	for _, removed := range []string{"IDENTITY.md", "PERSONALITY.md", "MEMORY.md"} {
		if _, exists := ctxMap[removed]; exists {
			t.Fatalf("conversational context file %s should not be loaded: %v", removed, ctxMap)
		}
	}
	if len(boot["legacy_quarantined"].([]any)) != 1 {
		t.Fatalf("legacy state not quarantined: %v", boot)
	}
	skills := call(t, m, "skill_list", record{"project_id": "p"})
	item := skills["skills"].([]any)[0].(map[string]any)
	if item["content"] != nil || item["scope"] != "project" {
		t.Fatalf("bad skill discovery: %v", item)
	}
	entry := call(t, m, "skill_manage", record{"project_id": "p", "name": "guide"})
	if !strings.Contains(str(entry, "content"), "Project body") || len(entry["references"].([]any)) != 1 {
		t.Fatalf("bad entrypoint: %v", entry)
	}
	detail := call(t, m, "skill_manage", record{"action": "read_file", "project_id": "p", "name": "guide", "path": "references/detail.md"})
	if detail["content"] != "Only load on request" {
		t.Fatalf("bad skill file: %v", detail)
	}
	if err := os.Symlink(filepath.Join(root, ".harness/state/harness.sqlite3"), filepath.Join(root, "p/skills/guide/references/leak.md")); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "skill_manage", record{"action": "read_file", "project_id": "p", "name": "guide", "path": "references/leak.md"}, "symlink")
	ledgerArgs := func(act string, v record) record {
		a := record{"task_id": "repair", "action": act}
		if act != "status" {
			a["scope"], a["evidence"] = "stream", "observed evidence"
		}
		for k, x := range v {
			a[k] = x
		}
		return a
	}
	ledgerCall := func(act string, v record) record { return call(t, m, "recovery_ledger", ledgerArgs(act, v)) }
	if ledgerCall("status", nil)["initialized"] != false {
		t.Fatal("ledger not lazy")
	}
	ledgerCall("baseline", record{"failures_csv": "broken"})
	for i := 1; i <= 2; i++ {
		ledgerCall("begin", record{"attempt": i, "kind": "edit"})
		ledgerCall("finish", record{"attempt": i, "result": "fail", "failures_csv": "broken"})
	}
	rejected(t, m, "recovery_ledger", ledgerArgs("begin", record{"attempt": 3, "kind": "edit"}), "change_strategy")
	ledgerCall("assumption", nil)
	ledgerCall("strategy", nil)
	ledgerCall("replan", nil)
	ledgerCall("begin", record{"attempt": 3, "kind": "recheck"})
	state := getRow(getRow(ledgerCall("finish", record{"attempt": 3, "result": "fail", "failures_csv": "broken"}), "scopes"), "stream")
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
