package workflow_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestProjectDeletePersistsAndKeepsTaskBinding(t *testing.T) {
	root, repo, base := fixture(t)
	testutil.WriteFile(t, filepath.Join(repo, "MEMORY.md"), "Retained notes\n")
	testutil.WriteFile(t, filepath.Join(root, "other", "note"), "Another project\n")
	m := start(t, root, nil)
	for _, id := range []string{"p", "other"} {
		call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": id, "root_path": id, "name": id})
	}
	call(t, m, "task_manage", map[string]any{
		"action": "create", "task_id": "task", "title": "Keep this task", "project_id": "p",
		"state": map[string]any{"count": 3},
	})
	call(t, m, "task_manage", map[string]any{
		"action": "checkpoint", "task_id": "task", "label": "Before removal", "git_ref": base,
		"state_json": `{"legacy":true}`,
	})
	get := map[string]any{"action": "get", "task_id": "task"}
	before := call(t, m, "task_manage", get)
	deleted := call(t, m, "project_manage", map[string]any{"action": "delete", "project_id": "p"})
	if deleted["project_id"] != "p" {
		t.Fatalf("unexpected deletion response: %v", deleted)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, nil)
	rejected(t, m, "project_manage", map[string]any{"action": "get", "project_id": "p"}, "unknown project")
	if got := call(t, m, "project_manage", nil)["count"]; got != float64(1) {
		t.Fatalf("expected the unrelated registration after reopen, got count %v", got)
	}
	call(t, m, "project_manage", map[string]any{"action": "get", "project_id": "other"})
	if got := call(t, m, "task_manage", get); !reflect.DeepEqual(got, before) {
		t.Fatalf("task or checkpoint changed across reopen\n before: %v\n after: %v", before, got)
	}
	if got := call(t, m, "task_manage", map[string]any{"action": "list", "project_id": "p"})["count"]; got != float64(1) {
		t.Fatalf("old project filter lost its task, count %v", got)
	}
	if body := testutil.ReadFile(t, filepath.Join(repo, "MEMORY.md")); body != "Retained notes\n" {
		t.Fatalf("project memory changed: %q", body)
	}
	if got := testutil.Git(t, repo, "rev-parse", "HEAD"); "main@"+got != base {
		t.Fatalf("checkout moved to %s", got)
	}
	call(t, m, "task_manage", map[string]any{"action": "checkpoint", "task_id": "task", "label": "After removal", "git_ref": base})
	if err := os.Mkdir(filepath.Join(root, "different"), 0o700); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "root_path": "different", "name": "Different"}, "root binding is immutable")
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "root_path": "p", "name": "Restored"})
}

func TestProjectDeleteWriteFailureKeepsRegistration(t *testing.T) {
	root, _, _ := fixture(t)
	m, err := workflow.New(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "root_path": "p", "name": "Fixture"})
	statePath := filepath.Join(root, m.StateDir(), "state.json")
	backup := statePath + ".backup"
	if err := os.Rename(statePath, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-state-file", statePath); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", map[string]any{"action": "delete", "project_id": "p"}, "persist workflow state")
	if _, ok := m.Project("p"); !ok {
		t.Fatal("failed persistence removed the in-memory registration")
	}
	if err := m.Close(); err == nil {
		t.Fatal("expected the persistence failure on close")
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, statePath); err != nil {
		t.Fatal(err)
	}
	reopened := start(t, root, nil)
	if _, err := reopened.Call(context.Background(), "project_manage", map[string]any{"action": "get", "project_id": "p"}); err != nil {
		t.Fatalf("project unavailable after reopening the committed state: %v", err)
	}
}
