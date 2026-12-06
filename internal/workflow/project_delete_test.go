package workflow

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestProjectDeletePersistsAndKeepsTaskBinding(t *testing.T) {
	root, repo, base := fixture(t)
	writeFile(t, filepath.Join(repo, "MEMORY.md"), "Retained notes\n")
	writeFile(t, filepath.Join(root, "other", "note"), "Another project\n")
	m := start(t, root, nil)
	for _, id := range []string{"p", "other"} {
		call(t, m, "project_manage", record{"action": "upsert", "project_id": id, "root_path": id, "name": id})
	}
	call(t, m, "task_manage", record{"action": "create", "task_id": "task", "title": "Keep this task", "project_id": "p",
		"state": record{"count": 3}})
	call(t, m, "task_manage", record{"action": "checkpoint", "task_id": "task", "label": "Before removal", "git_ref": base,
		"state_json": `{"legacy":true}`})
	get := record{"action": "get", "task_id": "task"}
	before := call(t, m, "task_manage", get)
	deleted := call(t, m, "project_manage", record{"action": "delete", "project_id": "p"})
	if deleted["project_id"] != "p" {
		t.Fatalf("unexpected deletion response: %v", deleted)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, nil)
	rejected(t, m, "project_manage", record{"action": "get", "project_id": "p"}, "unknown project")
	if got := call(t, m, "project_manage", nil)["count"]; got != float64(1) {
		t.Fatalf("expected the unrelated registration after reopen, got count %v", got)
	}
	call(t, m, "project_manage", record{"action": "get", "project_id": "other"})
	if got := call(t, m, "task_manage", get); !reflect.DeepEqual(got, before) {
		t.Fatalf("task or checkpoint changed across reopen\n before: %v\n after: %v", before, got)
	}
	if got := call(t, m, "task_manage", record{"action": "list", "project_id": "p"})["count"]; got != float64(1) {
		t.Fatalf("old project filter lost its task, count %v", got)
	}
	if body, err := os.ReadFile(filepath.Join(repo, "MEMORY.md")); err != nil || string(body) != "Retained notes\n" {
		t.Fatalf("project memory changed: %q, %v", body, err)
	}
	if got := command(t, repo, "rev-parse", "HEAD"); "main@"+got != base {
		t.Fatalf("checkout moved to %s", got)
	}
	call(t, m, "task_manage", record{"action": "checkpoint", "task_id": "task", "label": "After removal", "git_ref": base})
	if err := os.Mkdir(filepath.Join(root, "different"), 0700); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", record{"action": "upsert", "project_id": "p", "root_path": "different", "name": "Different"}, "root binding is immutable")
	call(t, m, "project_manage", record{"action": "upsert", "project_id": "p", "root_path": "p", "name": "Restored"})
}

func TestProjectDeleteWriteFailureKeepsRegistration(t *testing.T) {
	root, _, _ := fixture(t)
	m, err := New(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	call(t, m, "project_manage", record{"action": "upsert", "project_id": "p", "root_path": "p", "name": "Fixture"})
	statePath := filepath.Join(root, m.dir, "state.json")
	backup := statePath + ".backup"
	if err := os.Rename(statePath, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-state-file", statePath); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", record{"action": "delete", "project_id": "p"}, "persist workflow state")
	if m.state.Projects["p"] == nil {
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
	if _, err := reopened.Call(context.Background(), "project_manage", record{"action": "get", "project_id": "p"}); err != nil {
		t.Fatalf("project unavailable after reopening the committed state: %v", err)
	}
}
