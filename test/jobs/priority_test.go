//go:build linux

package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func startJob(t *testing.T, m *jobs.Manager, args map[string]any) string {
	t.Helper()
	result, err := m.Call(context.Background(), "job_start", args)
	if err != nil {
		t.Fatal(err)
	}
	return result.(map[string]any)["id"].(string)
}

func TestPriorityOrdersQueuedLanes(t *testing.T) {
	for _, lane := range []struct {
		name string
		gpu  bool
	}{
		{name: "cpu", gpu: false},
		{name: "gpu", gpu: true},
	} {
		t.Run(lane.name, func(t *testing.T) {
			root := t.TempDir()
			options := jobs.Options{MaxRunning: 4, MaxGPU: 1, AllowGPU: true}
			if !lane.gpu {
				options.MaxRunning = 1
			}
			m := manager(t, root, mockBuilder(root), options)
			release := fmt.Sprintf("release-%s", lane.name)
			blockerArgs := map[string]any{
				"command":   fmt.Sprintf("while [ ! -f %s ]; do sleep .02; done", release),
				"allow_gpu": lane.gpu,
			}
			blocker := startJob(t, m, blockerArgs)
			waitFor(t, m, blocker, jobs.StatusRunning)

			low := startJob(t, m, map[string]any{
				"command":   "test -f high-ran && touch low-ran",
				"allow_gpu": lane.gpu,
				"priority":  1,
			})
			high := startJob(t, m, map[string]any{
				"command":   "test ! -f low-ran && touch high-ran",
				"allow_gpu": lane.gpu,
				"priority":  10,
			})
			for _, id := range []string{low, high} {
				if view := call(t, m, "job_inspect", map[string]any{"job_id": id}); view["status"] != string(jobs.StatusQueued) {
					t.Fatalf("job %s was not queued behind the lane blocker: %+v", id, view)
				}
			}

			if err := os.WriteFile(filepath.Join(root, release), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitFor(t, m, blocker, jobs.StatusCompleted)
			waitFor(t, m, high, jobs.StatusCompleted)
			waitFor(t, m, low, jobs.StatusCompleted)
			if _, err := os.Stat(filepath.Join(root, "low-ran")); err != nil {
				t.Fatalf("high-priority %s job did not run first: %v", lane.name, err)
			}
		})
	}
}

func TestProjectFilteringAndRestart(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	alpha := startJob(t, m, map[string]any{"command": "true", "project_id": "alpha", "priority": 7})
	beta := startJob(t, m, map[string]any{"command": "true", "project_id": "beta"})
	legacy := startJob(t, m, map[string]any{"command": "true"})
	for _, id := range []string{alpha, beta, legacy} {
		waitFor(t, m, id, jobs.StatusCompleted)
	}

	alphaList := call(t, m, "job_inspect", map[string]any{"project_id": "alpha"})
	if alphaList["count"] != 1 || alphaList["project_id"] != "alpha" {
		t.Fatalf("unexpected project-filtered list: %+v", alphaList)
	}
	items := alphaList["jobs"].([]map[string]any)
	if len(items) != 1 || items[0]["id"] != alpha || items[0]["project_id"] != "alpha" || items[0]["priority"] != 7 {
		t.Fatalf("project metadata was not attached to the record: %+v", items)
	}
	if betaList := call(t, m, "job_inspect", map[string]any{"project_id": "beta"}); betaList["count"] != 1 {
		t.Fatalf("beta project filter returned the wrong jobs: %+v", betaList)
	}
	if all := call(t, m, "job_inspect", nil); all["count"] != 3 {
		t.Fatalf("unfiltered listing lost jobs: %+v", all)
	}
	if _, err := m.Call(context.Background(), "job_inspect", map[string]any{"job_id": beta, "project_id": "alpha"}); err == nil {
		t.Fatal("project scoping exposed a job from another project")
	}
	if view := call(t, m, "job_inspect", map[string]any{"job_id": beta, "project_id": "beta"}); view["status"] != string(jobs.StatusCompleted) {
		t.Fatalf("project-scoped inspect failed for the owning project: %+v", view)
	}

	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, mockBuilder(root), jobs.Options{})
	reloaded := call(t, m, "job_inspect", map[string]any{"project_id": "alpha"})
	items = reloaded["jobs"].([]map[string]any)
	if reloaded["count"] != 1 || len(items) != 1 || items[0]["project_id"] != "alpha" || items[0]["priority"] != 7 {
		t.Fatalf("project priority or scope was lost on restart: %+v", reloaded)
	}
}

func TestArtifactMetricIndexPersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})
	id := startJob(t, m, map[string]any{
		"command":          `printf '{"epoch":3,"loss":0.25}\n'; printf artifact-data > result.txt; printf checkpoint-data > ckpt.bin; printf 'acc=0.88\n'`,
		"metric_regex":     `acc=(?P<acc>[0-9.]+)`,
		"artifact_paths":   []string{"result.txt"},
		"checkpoint_paths": []string{"ckpt.bin"},
	})
	done := call(t, m, "job_control", map[string]any{"job_id": id, "action": "wait", "wait_sec": 4})
	if done["status"] != string(jobs.StatusCompleted) {
		t.Fatalf("fixture job failed: %+v", done)
	}
	view := call(t, m, "job_inspect", map[string]any{"job_id": id})
	latest := view["latest_metrics"].(map[string]any)
	if latest["epoch"] != json.Number("3") || latest["loss"] != json.Number("0.25") || latest["acc"] != 0.88 {
		t.Fatalf("latest metrics were not indexed: %+v", latest)
	}
	artifacts := view["artifacts"].([]map[string]any)
	if len(artifacts) != 1 || artifacts[0]["path"] != "result.txt" || artifacts[0]["available"] != true || artifacts[0]["size_bytes"].(int64) <= 0 {
		t.Fatalf("artifact index was not populated: %+v", artifacts)
	}
	checkpoints := view["checkpoints"].([]map[string]any)
	if len(checkpoints) != 1 || checkpoints[0]["path"] != "ckpt.bin" || checkpoints[0]["available"] != true {
		t.Fatalf("checkpoint index was not populated: %+v", checkpoints)
	}

	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	// Remove the log so only the durable record can supply the metric snapshot.
	if err := os.Remove(filepath.Join(root, jobs.StoreRelPath, id+".log")); err != nil {
		t.Fatal(err)
	}
	m = manager(t, root, mockBuilder(root), jobs.Options{})
	reloaded := call(t, m, "job_inspect", nil)
	items := reloaded["jobs"].([]map[string]any)
	if len(items) != 1 || items[0]["id"] != id {
		t.Fatalf("restart lost the job record: %+v", reloaded)
	}
	latest = items[0]["latest_metrics"].(map[string]any)
	if fmt.Sprint(latest["epoch"]) != "3" || fmt.Sprint(latest["loss"]) != "0.25" || fmt.Sprint(latest["acc"]) != "0.88" {
		t.Fatalf("durable metric snapshot was lost across restart: %+v", latest)
	}
	artifacts = items[0]["artifacts"].([]map[string]any)
	if len(artifacts) != 1 || artifacts[0]["available"] != true || artifacts[0]["size_bytes"].(int64) <= 0 {
		t.Fatalf("durable artifact index was lost across restart: %+v", artifacts)
	}
	checkpoints = items[0]["checkpoints"].([]map[string]any)
	if len(checkpoints) != 1 || checkpoints[0]["available"] != true {
		t.Fatalf("durable checkpoint index was lost across restart: %+v", checkpoints)
	}
}
