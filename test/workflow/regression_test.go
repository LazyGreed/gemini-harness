package workflow_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestCheckoutAuditIgnoresPermissiveGitConfig(t *testing.T) {
	root, repo, _ := fixture(t)
	if err := os.Symlink("seed", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, repo, "add", "link")
	testutil.Git(t, repo, "commit", "-m", "track a symlink")
	base := "main@" + testutil.Git(t, repo, "rev-parse", "HEAD")
	m := start(t, root, shell)
	addTask(t, m, "audit")
	x := createTree(t, m, "audit", "one")
	defineStream(t, m, "audit", "one", base, "owned", nil)
	p := strField(x, "worktree")
	testutil.Git(t, repo, "config", "core.fileMode", "false")
	testutil.Git(t, repo, "config", "core.symlinks", "false")
	testutil.Git(t, repo, "config", "core.trustctime", "false")
	testutil.Git(t, repo, "config", "core.checkStat", "minimal")
	verify := map[string]any{"task_id": "audit", "stream_id": "one", "require_changes": false, "check_commands": []string{"true"}}

	if err := os.Chmod(filepath.Join(p, "seed"), 0o755); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "v2_verify_stream", verify, "dirty worktree")
	if err := os.Chmod(filepath.Join(p, "seed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(p, "link")); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(p, "link"), "seed")
	rejected(t, m, "v2_verify_stream", verify, "dirty worktree")
	if err := os.Remove(filepath.Join(p, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("seed", filepath.Join(p, "link")); err != nil {
		t.Fatal(err)
	}

	seed := filepath.Join(p, "seed")
	testutil.Git(t, p, "update-index", "--refresh")
	info, err := os.Stat(seed)
	if err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, seed, "reed\n")
	if err := os.Chtimes(seed, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "v2_verify_stream", verify, "dirty worktree")
	testutil.WriteFile(t, seed, "seed\n")

	for _, tc := range []struct{ name, script, path, reset string }{
		{"mode", "chmod +x seed", "seed", "chmod -x seed"},
		{"symlink", "rm link && printf seed > link", "link", "rm link && ln -s seed link"},
		{"same-stat", "touch -r seed ignored && printf 'reed\\n' > seed && touch -r ignored seed && rm ignored", "seed", "printf 'seed\\n' > seed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.Git(t, p, "update-index", "--refresh")
			s := boundSession(t, m, "audit", "one", strField(x, "ref"), tc.script)
			v := untilStatus(t, m, strField(s, "session_id"), "failed")
			if !strings.Contains(strField(v, "reason"), fmt.Sprintf("out-of-ownership path %q", tc.path)) {
				t.Fatalf("worker audit missed the expected path: %v", v)
			}
			if _, err := shell(context.Background(), p, tc.reset, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStateCapacityRejectsMutationAndPreservesTerminalState(t *testing.T) {
	const (
		capMaxState  = 48 << 10
		capMaxStored = 128 << 10
	)
	root, _, base := fixture(t)
	running := make(chan struct{})
	finish := make(chan struct{})
	checking := make(chan struct{})
	finishCheck := make(chan struct{})
	checkResult := make(chan error, 1)
	m := startWithOptions(t, root, func(ctx context.Context, _, script string, readOnly bool) (any, error) {
		if readOnly {
			if script != "first-check" {
				t.Error("verification started without enough state capacity")
				return nil, fmt.Errorf("unexpected check %s", script)
			}
			close(checking)
			select {
			case <-finishCheck:
				return strings.Repeat("c", 8100), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		close(running)
		select {
		case <-finish:
			return strings.Repeat("r", 8100), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, workflow.WithStateLimits(capMaxState, capMaxStored))
	addTask(t, m, "capacity")
	x := createTree(t, m, "capacity", "one")
	y := createTree(t, m, "capacity", "two")
	createTree(t, m, "capacity", "three")
	z := createTree(t, m, "capacity", "four")
	defineStream(t, m, "capacity", "one", base, "one", nil)
	defineStream(t, m, "capacity", "two", base, "two", nil)
	defineStream(t, m, "capacity", "three", base, "three", nil)
	defineStream(t, m, "capacity", "four", base, "four", nil)
	worker := boundSession(t, m, "capacity", "one", strField(x, "ref"), "worker")
	select {
	case <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	handoff := getRow(call(t, m, "task_manage", map[string]any{"action": "handoff", "task_id": "capacity", "stream_id": "two", "expected_ref": y["ref"], "handoff": "manual chat"}), "session")
	go func() {
		value, err := m.Call(context.Background(), "v2_verify_stream", map[string]any{"task_id": "capacity", "stream_id": "three", "require_changes": false, "check_commands": []string{"first-check"}})
		if err == nil && value.(map[string]any)["ok"] != true {
			err = fmt.Errorf("verification failed: %v", value)
		}
		checkResult <- err
	}()
	select {
	case <-checking:
	case err := <-checkResult:
		t.Fatalf("verification did not start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("verification did not start")
	}

	fillTaskState(t, m, "capacity")
	before := call(t, m, "task_manage", map[string]any{"action": "poll"})["latest_cursor"]
	rejected(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "overflow", "name": "overflow", "root_path": "p"}, "state capacity")
	rejected(t, m, "project_manage", map[string]any{"action": "get", "project_id": "overflow"}, "unknown project")
	rejected(t, m, "task_manage", map[string]any{"action": "schedule", "task_id": "capacity", "stream_id": "four", "expected_ref": z["ref"], "command": "should not run"}, "state capacity")
	rejected(t, m, "v2_verify_stream", map[string]any{"task_id": "capacity", "stream_id": "four", "require_changes": false, "check_commands": []string{"unadmitted-check"}}, "state capacity")
	if current := call(t, m, "task_manage", map[string]any{"action": "poll"})["latest_cursor"]; current != before {
		t.Fatalf("rejected mutation changed cursor: %v to %v", before, current)
	}
	close(finishCheck)
	if err := testutil.WaitForChan(t, checkResult, 5*time.Second, "terminal verification evidence"); err != nil {
		t.Fatal(err)
	}
	fillTaskState(t, m, "capacity")
	close(finish)
	final := untilStatus(t, m, strField(worker, "session_id"), "succeeded")
	if len(strField(final, "result")) != 8100 {
		t.Fatal("terminal result was lost at capacity")
	}
	if info, err := os.Stat(filepath.Join(root, m.StateDir(), "state.json")); err != nil || info.Size() <= capMaxState {
		t.Fatalf("terminal transition did not use reserved storage: %v %v", info, err)
	}
	call(t, m, "task_manage", map[string]any{"action": "cancel", "session_id": handoff["session_id"]})
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := startWithOptions(t, root, nil, workflow.WithStateLimits(capMaxState, capMaxStored))
	untilStatus(t, reopened, strField(worker, "session_id"), "succeeded")
	untilStatus(t, reopened, strField(handoff, "session_id"), "cancelled")
	rejected(t, reopened, "project_manage", map[string]any{"action": "get", "project_id": "overflow"}, "unknown project")
	call(t, reopened, "task_manage", map[string]any{"action": "update", "task_id": "capacity", "state_json": `{}`})
	call(t, reopened, "project_manage", map[string]any{"action": "upsert", "project_id": "fits", "name": "fits", "root_path": "p"})
}

func TestCleanRejectsOperationMarkersInLinkedAdmin(t *testing.T) {
	root, repo, base := fixture(t)
	m := start(t, root, shell)
	addTask(t, m, "operation")
	x := createTree(t, m, "operation", "one")
	defineStream(t, m, "operation", "one", base, "owned", nil)
	verify := map[string]any{"task_id": "operation", "stream_id": "one", "require_changes": false, "check_commands": []string{"true"}}
	primaryMarker := filepath.Join(repo, ".git", "MERGE_HEAD")
	testutil.WriteFile(t, primaryMarker, strField(x, "head")+"\n")
	if ev := call(t, m, "v2_verify_stream", verify); ev["ok"] != true {
		t.Fatalf("primary operation leaked into linked checkout: %v", ev)
	}
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge", "sequencer"} {
		t.Run(marker, func(t *testing.T) {
			path := filepath.Join(strField(x, "git_dir"), marker)
			if strings.Contains(marker, "rebase-") || marker == "sequencer" {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				testutil.WriteFile(t, path, strField(x, "head")+"\n")
			}
			defer os.Remove(path)
			rejected(t, m, "v2_verify_stream", verify, "Git operation in progress: "+marker)
		})
	}
}

func TestReadDependencyCopiesAndRenamesCoverBothPaths(t *testing.T) {
	for _, tc := range []struct{ operation, read string }{
		{"copy", "input/original"}, {"copy", "input/new"}, {"rename", "input/original"}, {"rename", "input/new"},
	} {
		t.Run(tc.operation+"-"+filepath.Base(tc.read), func(t *testing.T) {
			root, _, base := fixture(t)
			m := start(t, root, shell)
			addTask(t, m, "read-change")
			x := createTree(t, m, "read-change", "writer")
			y := createTree(t, m, "read-change", "reader")
			defineStream(t, m, "read-change", "writer", base, "input/**", nil)
			defineStream(t, m, "read-change", "reader", base, "output", map[string]any{"read_depends_csv": "writer", "read_globs_csv": tc.read})
			writer, reader := strField(x, "worktree"), strField(y, "worktree")
			original, dest := filepath.Join(writer, "input/original"), filepath.Join(writer, "input/new")
			testutil.WriteFile(t, original, "copy or rename this exact content\n")
			commit := func(tree map[string]any, id string) string {
				path := strField(tree, "worktree")
				testutil.Git(t, path, "add", "-A")
				testutil.Git(t, path, "commit", "-m", id)
				return strField(tree, "branch") + "@" + testutil.Git(t, path, "rev-parse", "HEAD")
			}
			oldRef := commit(x, "create original")
			verifyPASS(t, m, "read-change", "writer", base, oldRef)
			testutil.WriteFile(t, filepath.Join(reader, "output"), "reader")
			verifyPASS(t, m, "read-change", "reader", base, commit(y, "reader output"))
			if tc.operation == "copy" {
				testutil.WriteFile(t, dest, testutil.ReadFile(t, original))
			} else if err := os.Rename(original, dest); err != nil {
				t.Fatal(err)
			}
			newRef := commit(x, tc.operation)
			verifyPASS(t, m, "read-change", "writer", base, newRef)
			got := call(t, m, "v2_stream_plan", map[string]any{"action": "invalidate", "task_id": "read-change", "stream_id": "reader"})
			if got["ok"] != false || !strings.Contains(fmt.Sprint(got["errors"]), "stale read dependency") || !strings.Contains(fmt.Sprint(got["errors"]), tc.read) {
				t.Fatalf("read dependency survived %s touching %s: %v", tc.operation, tc.read, got)
			}
			if tc.operation == "copy" {
				_, old, _ := workflow.ParseRefParts(oldRef)
				_, head, _ := workflow.ParseRefParts(newRef)
				c := workflow.Checkout{Path: writer, Head: head}
				if err := workflow.LinearOwnership(context.Background(), c, old, []string{"input/new"}, true); err != nil {
					t.Fatalf("copy source was charged as a write: %v", err)
				}
			}
		})
	}
}
