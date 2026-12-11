//go:build linux

package jobs_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestJobInspectWaitWithoutCursorAndProgressControls(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{
		AllowGPU: true,
	})

	// 1. job_inspect with wait_sec > 0 WITHOUT cursor succeeds and sees new output / completion.
	id := enqueue(t, m, "echo LINE_ONE; sleep 0.15; echo LINE_TWO")
	view := call(t, m, "job_inspect", map[string]any{
		"job_id":   id,
		"wait_sec": 3,
	})
	if !strings.Contains(view["tail"].(string), "LINE_ONE") && view["status"] == string(jobs.StatusQueued) {
		t.Fatalf("expected wait without cursor to advance status or output, got: %+v", view)
	}

	// 2. job_control(action="wait") includes compact log_tail (last <=20 lines).
	done := call(t, m, "job_control", map[string]any{
		"job_id":   id,
		"action":   "wait",
		"wait_sec": 4,
	})
	logTail, ok := done["log_tail"].(string)
	if !ok || !strings.Contains(logTail, "LINE_ONE") || !strings.Contains(logTail, "LINE_TWO") {
		t.Fatalf("expected job_control(wait) to include log_tail with job output, got: %+v", done)
	}

	// 3. mode="progress" does NOT invoke nvidia-smi when allow_gpu=false and include_gpu is omitted.
	progNoGPU := call(t, m, "job_inspect", map[string]any{
		"job_id": id,
		"mode":   "progress",
	})
	if _, exists := progNoGPU["vram_used_mb"]; exists {
		t.Fatalf("expected no GPU telemetry when allow_gpu=false and include_gpu omitted, got: %+v", progNoGPU)
	}

	// 4. When host GPU is available, include_gpu=true or job allow_gpu=true includes GPU telemetry.
	gpuStatus := call(t, m, "gpu_status", nil)
	if gpuStatus["gpu_available"] == true {
		progWithGPU := call(t, m, "job_inspect", map[string]any{
			"job_id":      id,
			"mode":        "progress",
			"include_gpu": true,
		})
		if progWithGPU["vram_used_mb"] == nil {
			t.Fatalf("expected GPU telemetry when include_gpu=true, got: %+v", progWithGPU)
		}

		gpuJobID := call(t, m, "job_start", map[string]any{
			"command":   "echo GPU_JOB",
			"allow_gpu": true,
		})["id"].(string)
		_ = call(t, m, "job_control", map[string]any{"job_id": gpuJobID, "action": "wait", "wait_sec": 4})
		progAllowGPU := call(t, m, "job_inspect", map[string]any{
			"job_id": gpuJobID,
			"mode":   "progress",
		})
		if progAllowGPU["vram_used_mb"] == nil {
			t.Fatalf("expected GPU telemetry when job allow_gpu=true, got: %+v", progAllowGPU)
		}
	}

	// 5. mode="progress" honors wait_sec and cursor.
	id2 := enqueue(t, m, "echo PROG_START; sleep 0.15; echo PROG_END")
	progWait := call(t, m, "job_inspect", map[string]any{
		"job_id":   id2,
		"mode":     "progress",
		"cursor":   0,
		"wait_sec": 3,
	})
	lines, _ := progWait["tail_lines"].([]string)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "PROG_START") && progWait["status"] == string(jobs.StatusQueued) {
		t.Fatalf("expected progress wait_sec+cursor to capture output, got: %+v", progWait)
	}

	// Ensure job2 finishes cleanly.
	_, _ = m.Call(context.Background(), "job_control", map[string]any{"job_id": id2, "action": "wait", "wait_sec": 4})
}

func TestJobInspectStripANSIAndRegexPattern(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})

	id := enqueue(t, m, `printf '\033[31mERR_RED\033[0m\n\033[32mINFO_GREEN\033[0m\n\033[33mERR_YELLOW\033[0m\n'`)
	_ = call(t, m, "job_control", map[string]any{"job_id": id, "action": "wait", "wait_sec": 4})

	// 1. Default strip_ansi=true strips escape codes from both tail and tail_lines.
	defView := call(t, m, "job_inspect", map[string]any{"job_id": id})
	defTail, _ := defView["tail"].(string)
	defLines, _ := defView["tail_lines"].([]string)
	if strings.Contains(defTail, "\x1b[") || !strings.Contains(defTail, "ERR_RED") || !strings.Contains(defTail, "INFO_GREEN") {
		t.Fatalf("expected ANSI-stripped tail by default, got %q", defTail)
	}
	if strings.Contains(strings.Join(defLines, "\n"), "\x1b[") || len(defLines) < 3 {
		t.Fatalf("expected ANSI-stripped tail_lines by default, got %#v", defLines)
	}

	// 2. strip_ansi=false preserves raw ANSI escape codes.
	rawView := call(t, m, "job_inspect", map[string]any{"job_id": id, "strip_ansi": false})
	rawTail, _ := rawView["tail"].(string)
	if !strings.Contains(rawTail, "\x1b[31mERR_RED") {
		t.Fatalf("expected raw ANSI codes when strip_ansi=false, got %q", rawTail)
	}

	// 3. pattern regex filters both tail and tail_lines (after ANSI stripping by default).
	filtView := call(t, m, "job_inspect", map[string]any{"job_id": id, "pattern": `^ERR_`})
	filtTail, _ := filtView["tail"].(string)
	filtLines, _ := filtView["tail_lines"].([]string)
	if !strings.Contains(filtTail, "ERR_RED") || !strings.Contains(filtTail, "ERR_YELLOW") || strings.Contains(filtTail, "INFO_GREEN") {
		t.Fatalf("expected pattern-filtered tail with only ERR_* lines, got %q", filtTail)
	}
	if len(filtLines) != 2 || filtLines[0] != "ERR_RED" || filtLines[1] != "ERR_YELLOW" {
		t.Fatalf("expected pattern-filtered tail_lines=[ERR_RED ERR_YELLOW], got %#v", filtLines)
	}

	// 4. mode="progress" also applies strip_ansi and pattern.
	progView := call(t, m, "job_inspect", map[string]any{"job_id": id, "mode": "progress", "pattern": `^ERR_YELLOW$`})
	progLines, _ := progView["tail_lines"].([]string)
	if len(progLines) != 1 || progLines[0] != "ERR_YELLOW" {
		t.Fatalf("expected progress tail_lines=[ERR_YELLOW], got %#v", progLines)
	}

	// 5. Invalid regex pattern returns an error.
	if _, err := m.Call(context.Background(), "job_inspect", map[string]any{"job_id": id, "pattern": "[unclosed"}); err == nil {
		t.Fatal("expected invalid regex pattern to fail")
	}
}

func TestJobInspectWaitForExitTailCharsAndLargeCommand(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{})

	// 1. wait_for_exit=true ignores intermediate stdout flushes and blocks until exit.
	id := enqueue(t, m, "echo FLUSH_ONE; sleep 0.2; echo FLUSH_TWO; sleep 0.2; echo DONE_EXIT")
	view := call(t, m, "job_inspect", map[string]any{
		"job_id":        id,
		"wait_sec":      5,
		"wait_for_exit": true,
	})
	if view["status"] != string(jobs.StatusCompleted) {
		t.Fatalf("expected wait_for_exit=true to wait until completed, got status=%v view=%+v", view["status"], view)
	}
	tail, _ := view["tail"].(string)
	if !strings.Contains(tail, "DONE_EXIT") {
		t.Fatalf("expected final output DONE_EXIT in tail, got %q", tail)
	}

	// 2. tail_chars bounds output cleanly in both full and progress modes.
	bounded := call(t, m, "job_inspect", map[string]any{
		"job_id":     id,
		"tail_chars": 12,
	})
	boundedTail, _ := bounded["tail"].(string)
	if len([]rune(boundedTail)) > 12 || !strings.Contains(boundedTail, "DONE_EXIT") {
		t.Fatalf("expected tail_chars=12 to bound tail to <=12 runes ending with DONE_EXIT, got %q", boundedTail)
	}
	progBounded := call(t, m, "job_inspect", map[string]any{
		"job_id":     id,
		"mode":       "progress",
		"tail_chars": 12,
	})
	progLines, _ := progBounded["tail_lines"].([]string)
	if len([]rune(strings.Join(progLines, "\n"))) > 12 {
		t.Fatalf("expected progress tail_chars=12 to bound tail_lines, got %#v", progLines)
	}

	// 3. Large inline command (>16KB, <96KB) accepted by job_start (used by code_run background=true).
	largeCmd := "echo LARGE_OK # " + strings.Repeat("x", 24*1024)
	largeID := enqueue(t, m, largeCmd)
	largeDone := call(t, m, "job_inspect", map[string]any{
		"job_id":        largeID,
		"wait_sec":      5,
		"wait_for_exit": true,
	})
	if largeDone["status"] != string(jobs.StatusCompleted) {
		t.Fatalf("expected >16KB job to complete, got %+v", largeDone)
	}
}
