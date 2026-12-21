//go:build linux

package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestHeliumReviewFixes(t *testing.T) {
	t.Run("auto_resume_unclean_default_true_with_audit_log", func(t *testing.T) {
		root := t.TempDir()
		storeDir := filepath.Join(root, jobs.StoreRelPath)
		if err := os.MkdirAll(storeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storeDir, jobs.AdmissionGuardFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := config.Default()
		if !cfg.AutoResumeUnclean {
			t.Fatal("expected config.Default().AutoResumeUnclean == true")
		}
		cfg.WorkspaceRoot = root
		cfg.DisableDesktop = true
		cfg.ExecutionMode = config.ModeHost

		app, err := harness.New(cfg, true)
		if err != nil {
			t.Fatalf("NewApplication: %v", err)
		}
		defer app.Close()

		res := v020Call(t, app, "act", "job_start", map[string]any{"command": "echo recovered-ok"})
		jobID, _ := res["job_id"].(string)
		if jobID == "" {
			t.Fatalf("expected job_start to succeed after auto-recovery, got %+v", res)
		}
		v020Call(t, app, "act", "job_control", map[string]any{"action": "wait", "job_id": jobID, "wait_sec": 15})

		auditPath := filepath.Join(cfg.AppStateDir(), "tool-audit.jsonl")
		rawAudit, err := os.ReadFile(auditPath)
		if err != nil {
			t.Fatalf("read audit log %s: %v", auditPath, err)
		}
		if !strings.Contains(string(rawAudit), `"event":"jobs_unclean_auto_recovered"`) {
			t.Fatalf("expected jobs_unclean_auto_recovered audit event, got:\n%s", string(rawAudit))
		}
	})

	t.Run("paused_code_run_surfaces_max_sync_timeout_sec_and_hint", func(t *testing.T) {
		root := t.TempDir()
		storeDir := filepath.Join(root, jobs.StoreRelPath)
		if err := os.MkdirAll(storeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storeDir, jobs.AdmissionGuardFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := config.Default()
		cfg.WorkspaceRoot = root
		cfg.DisableDesktop = true
		cfg.ExecutionMode = config.ModeHost
		cfg.AutoResumeUnclean = false

		app, err := harness.New(cfg, true)
		if err != nil {
			t.Fatalf("NewApplication: %v", err)
		}
		defer app.Close()

		// Auto-promoted timeout_sec > 45 while paused must surface max_sync_timeout_sec=45 and retry guidance.
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo hello",
			"timeout_sec": 50,
		}, nil)
		if !failed {
			t.Fatalf("expected paused auto-promoted code_run to fail, got %s", text)
		}
		var errBody map[string]any
		if err := json.Unmarshal([]byte(text), &errBody); err != nil {
			t.Fatalf("unmarshal error payload %q: %v", text, err)
		}
		if errBody["ok"] != false || errBody["max_sync_timeout_sec"] != float64(45) || errBody["auto_promoted"] != true {
			t.Fatalf("expected structured max_sync_timeout_sec=45 + auto_promoted=true, got %+v", errBody)
		}
		errMsg, _ := errBody["error"].(string)
		if !strings.Contains(errMsg, "timeout_sec <= 45") {
			t.Fatalf("expected error message to tell caller to use timeout_sec <= 45, got %q", errMsg)
		}
		retryHint, _ := errBody["retry_hint"].(string)
		if !strings.Contains(retryHint, "45") {
			t.Fatalf("expected retry_hint to mention 45, got %q", retryHint)
		}

		// Explicit background=true failure also surfaces max_sync_timeout_sec=45.
		text, failed = schemaCall(t, app, "code_run", map[string]any{
			"language":   "bash",
			"code":       "echo hello",
			"background": true,
		}, nil)
		if !failed {
			t.Fatalf("expected paused background code_run to fail, got %s", text)
		}
		var bgErr map[string]any
		if err := json.Unmarshal([]byte(text), &bgErr); err != nil {
			t.Fatalf("unmarshal bg error payload %q: %v", text, err)
		}
		if bgErr["ok"] != false || bgErr["max_sync_timeout_sec"] != float64(45) {
			t.Fatalf("expected structured max_sync_timeout_sec=45 on explicit background failure, got %+v", bgErr)
		}
	})

	t.Run("job_hint_queued_vs_started_and_completed_at_exit_code", func(t *testing.T) {
		cfg := config.Default()
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)

		var launch map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":   "bash",
			"code":       "echo build-fail; exit 7",
			"background": true,
		}, &launch)
		if failed {
			t.Fatalf("background code_run launch failed: %s", text)
		}
		jobID, _ := launch["job_id"].(string)
		if jobID == "" {
			t.Fatalf("missing job_id: %+v", launch)
		}
		hint, _ := launch["job_hint"].(string)
		if !strings.Contains(hint, `inspect(name="job_inspect"`) || !strings.Contains(hint, jobID) {
			t.Fatalf("expected job_hint referencing job_inspect and %s, got %q", jobID, hint)
		}
		if launch["queued"] != true || launch["started"] != false || launch["completed"] != false {
			t.Fatalf("expected queued=true, started=false, completed=false on initial launch, got %+v", launch)
		}

		// Poll via job_inspect(mode="progress", wait_for_exit=true) and verify completed_at, exit_code, ok=false.
		prog := v020Call(t, app, "inspect", "job_inspect", map[string]any{
			"job_id":        jobID,
			"mode":          "progress",
			"wait_for_exit": true,
			"wait_sec":      20,
		})
		if prog["status"] != "failed" || prog["ok"] != false || prog["completed"] != true {
			t.Fatalf("expected failed job progress with ok=false and completed=true, got %+v", prog)
		}
		if prog["exit_code"] != float64(7) {
			t.Fatalf("expected exit_code=7, got %+v", prog)
		}
		if compAt, _ := prog["completed_at"].(string); compAt == "" {
			t.Fatalf("expected non-empty completed_at in progress view, got %+v", prog)
		}
		if prog["job_id"] != jobID {
			t.Fatalf("expected job_id=%s in progress view, got %+v", jobID, prog)
		}

		// Full inspect view also reports completed_at, exit_code, ok=false.
		full := v020Call(t, app, "inspect", "job_inspect", map[string]any{
			"job_id": jobID,
		})
		if full["ok"] != false || full["exit_code"] != float64(7) {
			t.Fatalf("expected full job_inspect ok=false exit_code=7, got %+v", full)
		}
		if compAt, _ := full["completed_at"].(string); compAt == "" {
			t.Fatalf("expected non-empty completed_at in full view, got %+v", full)
		}
	})

	t.Run("context_mode_read_range_respects_max_output_chars_budget", func(t *testing.T) {
		cfg := config.Default()
		cfg.DisableDesktop = true
		cfg.MaxOutputChars = 2000
		app := runtimeFixture(t, cfg)

		var sb strings.Builder
		for i := 1; i <= 120; i++ {
			sb.WriteString("row-")
			raw, _ := json.Marshal(i)
			sb.Write(raw)
			sb.WriteString(" payload-abcdefghijklmnopqrstuvwxyz-0123456789\n")
		}
		idxRes := v020Call(t, app, "act", "context_mode", map[string]any{
			"action":  "index",
			"source":  "test:budget",
			"content": sb.String(),
		})
		entryID := idxRes["entry"].(map[string]any)["id"].(string)

		// Explicit max_output_chars=500 must truncate cleanly at line boundary and return next_start_line.
		page1 := v020Call(t, app, "inspect", "context_mode", map[string]any{
			"action":           "read_range",
			"entry_id":         entryID,
			"start_line":       1,
			"end_line":         120,
			"max_output_chars": 500,
		})
		content1, _ := page1["content"].(string)
		if len(content1) > 500 {
			t.Fatalf("expected content <= 500 bytes, got %d", len(content1))
		}
		if page1["truncated"] != true || page1["max_output_chars"] != float64(500) {
			t.Fatalf("expected truncated=true and max_output_chars=500, got %+v", page1)
		}
		endLine1 := int(page1["end_line"].(float64))
		nextStart := int(page1["next_start_line"].(float64))
		if nextStart != endLine1+1 {
			t.Fatalf("expected next_start_line=%d, got %d", endLine1+1, nextStart)
		}

		// Omitting max_output_chars must respect cfg.MaxOutputChars (2000).
		defaultPage := v020Call(t, app, "inspect", "context_mode", map[string]any{
			"action":     "read_range",
			"entry_id":   entryID,
			"start_line": 1,
			"end_line":   120,
		})
		defaultContent, _ := defaultPage["content"].(string)
		if len(defaultContent) > 2000 {
			t.Fatalf("expected default read_range content <= cfg.MaxOutputChars (2000), got %d", len(defaultContent))
		}
		if defaultPage["truncated"] != true {
			t.Fatalf("expected default read_range to mark truncated=true when exceeding cfg.MaxOutputChars, got %+v", defaultPage)
		}
	})
}
