package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestFileSearchSafeRegexHint(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	sample := filepath.Join(app.Config().WorkspaceRoot, "sample.txt")
	if err := os.WriteFile(sample, []byte("alpha line\nbeta line\nfoo_bar\n"), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	res, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{"pattern": "alpha|beta"},
	})
	if err != nil {
		t.Fatalf("file_search literal: %v", err)
	}
	got := res.(map[string]any)
	if got["count"] != 0 {
		t.Fatalf("expected 0 literal matches, got %+v", got)
	}
	hint, _ := got["hint"].(string)
	if !strings.Contains(hint, "regex: true") {
		t.Fatalf("expected regex hint on 0-match metachar literal search, got %+v", got)
	}

	res, err = app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{"pattern": "alpha|beta", "regex": true},
	})
	if err != nil {
		t.Fatalf("file_search regex: %v", err)
	}
	got = res.(map[string]any)
	if got["count"] != 2 {
		t.Fatalf("expected 2 regex matches, got %+v", got)
	}
	if _, hasHint := got["hint"]; hasHint {
		t.Fatalf("did not expect hint when regex=true: %+v", got)
	}

	res, err = app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{"pattern": "completely_missing_word"},
	})
	if err != nil {
		t.Fatalf("file_search plain miss: %v", err)
	}
	if _, hasHint := res.(map[string]any)["hint"]; hasHint {
		t.Fatalf("did not expect hint on plain literal miss: %+v", res)
	}
}

func TestAdvisoryResourceLockAndReadOnlySplit(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	if _, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "resource_lock",
		"args": map[string]any{"action": "status", "resource": "gpu"},
	}); err != nil {
		t.Fatalf("inspect resource_lock status failed: %v", err)
	}
	if _, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "resource_lock",
		"args": map[string]any{"action": "acquire", "resource": "gpu", "holder": "a"},
	}); err == nil {
		t.Fatal("expected inspect resource_lock acquire to be rejected (mutating action)")
	}

	acq, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "resource_lock",
		"args": map[string]any{"action": "acquire", "resource": "gpu", "holder": "bench-1", "ttl_sec": 300, "note": "sweep"},
	})
	if err != nil {
		t.Fatalf("acquire gpu: %v", err)
	}
	if acq.(map[string]any)["acquired"] != true {
		t.Fatalf("expected acquired=true, got %+v", acq)
	}

	conflict, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "resource_lock",
		"args": map[string]any{"action": "acquire", "resource": "gpu", "holder": "bench-2"},
	})
	if err != nil {
		t.Fatalf("conflict acquire error: %v", err)
	}
	if conflict.(map[string]any)["conflict"] != true {
		t.Fatalf("expected conflict=true, got %+v", conflict)
	}

	boot, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "workspace_bootstrap",
		"args": map[string]any{},
	})
	if err != nil {
		t.Fatalf("workspace_bootstrap: %v", err)
	}
	state := boot.(map[string]any)["state"].(map[string]any)
	if state["active_locks"] == nil {
		t.Fatalf("expected active_locks in workspace_bootstrap state, got %+v", state)
	}

	rel, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "resource_lock",
		"args": map[string]any{"action": "release", "resource": "gpu", "holder": "bench-1"},
	})
	if err != nil {
		t.Fatalf("release gpu: %v", err)
	}
	if rel.(map[string]any)["released"] != true {
		t.Fatalf("expected released=true, got %+v", rel)
	}
}

func TestJobProgressCompactPeek(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)

	started := v020Call(t, app, "act", "job_start", map[string]any{
		"name":      "progress-test",
		"command":   "printf 'line1\\nline2\\nline3\\nline4\\n{\"step\":4,\"tps\":28.5}\\n'",
		"allow_gpu": false,
	})
	jobID := started["id"].(string)

	deadline := time.Now().Add(5 * time.Second)
	var prog map[string]any
	for time.Now().Before(deadline) {
		prog = v020Call(t, app, "inspect", "job_progress", map[string]any{
			"job_id":      jobID,
			"tail_lines":  3,
			"include_gpu": false,
		})
		if prog["status"] == "completed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if prog["status"] != "completed" {
		t.Fatalf("job did not complete in time: %+v", prog)
	}
	for _, bloated := range []string{"command", "tail", "artifact_paths", "checkpoint_paths", "metric_history"} {
		if _, exists := prog[bloated]; exists {
			t.Fatalf("job_progress should omit %q to stay low-token: %+v", bloated, prog)
		}
	}
	lines, ok := prog["tail_lines"].([]any)
	if !ok || len(lines) != 3 {
		t.Fatalf("expected 3 tail_lines, got %T %+v", prog["tail_lines"], prog["tail_lines"])
	}
	if _, hasElapsed := prog["elapsed_sec"]; !hasElapsed {
		t.Fatalf("expected elapsed_sec in job_progress: %+v", prog)
	}
	if metrics, ok := prog["latest_metrics"].(map[string]any); !ok || metrics["step"] == nil {
		t.Fatalf("expected parsed JSONL latest_metrics in job_progress: %+v", prog)
	}
}
