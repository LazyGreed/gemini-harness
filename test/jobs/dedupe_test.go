//go:build linux

package jobs_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestJobStartDeduplicationActiveAndCompleted(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 2})

	releasePath := filepath.Join(root, "release")
	cmd := "while [ ! -f release ]; do sleep .05; done; echo done"

	first := call(t, m, "job_start", map[string]any{
		"command":    cmd,
		"dedupe_key": "train-run-1",
	})
	firstID := first["id"].(string)
	if first["deduplicated"] == true {
		t.Fatalf("first job_start should not be deduplicated: %+v", first)
	}
	if first["dedupe_key"] != "train-run-1" {
		t.Fatalf("expected dedupe_key in view, got %+v", first)
	}

	waitFor(t, m, firstID, jobs.StatusRunning)

	// Duplicate start while active returns the existing job with deduplicated: true.
	dup := call(t, m, "job_start", map[string]any{
		"command":    "echo should-not-run",
		"dedupe_key": "train-run-1",
	})
	if dup["id"] != firstID || dup["deduplicated"] != true {
		t.Fatalf("expected deduplicated existing job %s, got %+v", firstID, dup)
	}

	// Confirm only 1 job exists in the manager.
	listed := call(t, m, "job_inspect", map[string]any{})
	jobsList := listed["jobs"].([]map[string]any)
	if len(jobsList) != 1 {
		t.Fatalf("expected 1 job, got %d: %+v", len(jobsList), jobsList)
	}

	// Let the first job complete.
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := call(t, m, "job_control", map[string]any{"job_id": firstID, "action": "wait", "wait_sec": 4})
	if done["status"] != string(jobs.StatusCompleted) {
		t.Fatalf("expected completed, got %+v", done)
	}

	// After completion, starting with the same dedupe_key spawns a new job.
	second := call(t, m, "job_start", map[string]any{
		"command":    "echo fresh",
		"dedupe_key": "train-run-1",
	})
	secondID := second["id"].(string)
	if secondID == firstID || second["deduplicated"] == true {
		t.Fatalf("completed job should allow new start: first=%s second=%+v", firstID, second)
	}
	secondDone := call(t, m, "job_control", map[string]any{"job_id": secondID, "action": "wait", "wait_sec": 4})
	if secondDone["status"] != string(jobs.StatusCompleted) {
		t.Fatalf("expected second job completed, got %+v", secondDone)
	}
}

func TestJobStartDeduplicationOwnerAndProjectScope(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 4})

	alice := jobs.WithOwner(context.Background(), "issuer:alice")
	bob := jobs.WithOwner(context.Background(), "issuer:bob")

	res1, err := m.Call(alice, "job_start", map[string]any{
		"command":    "sleep 30",
		"project_id": "proj-a",
		"dedupe_key": "build-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	id1 := res1.(map[string]any)["id"].(string)

	// Same owner + same project_id + same dedupe_key => deduplicated.
	resDup, err := m.Call(alice, "job_start", map[string]any{
		"command":    "sleep 30",
		"project_id": "proj-a",
		"dedupe_key": "build-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	dupView := resDup.(map[string]any)
	if dupView["id"] != id1 || dupView["deduplicated"] != true {
		t.Fatalf("expected deduplication for same owner/project, got %+v", dupView)
	}

	// Same owner + different project_id => separate job.
	resProjB, err := m.Call(alice, "job_start", map[string]any{
		"command":    "sleep 30",
		"project_id": "proj-b",
		"dedupe_key": "build-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	projBView := resProjB.(map[string]any)
	if projBView["id"] == id1 || projBView["deduplicated"] == true {
		t.Fatalf("different project_id should not deduplicate: %+v", projBView)
	}

	// Different owner + same project_id => separate job.
	resBob, err := m.Call(bob, "job_start", map[string]any{
		"command":    "sleep 30",
		"project_id": "proj-a",
		"dedupe_key": "build-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	bobView := resBob.(map[string]any)
	if bobView["id"] == id1 || bobView["deduplicated"] == true {
		t.Fatalf("different owner should not deduplicate: %+v", bobView)
	}
}

func TestJobStartDeduplicationPersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	m1, err := jobs.NewWithOptions(root, mockBuilder(root), jobs.Options{MaxRunning: 2})
	if err != nil {
		t.Fatal(err)
	}

	first := call(t, m1, "job_start", map[string]any{
		"command":    "sleep 30",
		"project_id": "proj-persist",
		"dedupe_key": "persist-key",
	})
	firstID := first["id"].(string)
	waitFor(t, m1, firstID, jobs.StatusRunning)

	// Close manager cleanly without stopping the running job; reopen to adopt it.
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}

	m2 := manager(t, root, mockBuilder(root), jobs.Options{MaxRunning: 2})
	inspected := call(t, m2, "job_inspect", map[string]any{"job_id": firstID})
	if inspected["dedupe_key"] != "persist-key" {
		t.Fatalf("dedupe_key not persisted across restart: %+v", inspected)
	}

	dup := call(t, m2, "job_start", map[string]any{
		"command":    "echo should-not-spawn",
		"project_id": "proj-persist",
		"dedupe_key": "persist-key",
	})
	if dup["id"] != firstID || dup["deduplicated"] != true {
		t.Fatalf("expected deduplication after restart for %s, got %+v", firstID, dup)
	}
}
