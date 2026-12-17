package codemode_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
)

func TestRunPlanPropagatesParallelReadSoftFailures(t *testing.T) {
	secondStepRan := false
	runner := codemode.New(
		t.TempDir(),
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "after" {
				secondStepRan = true
				return map[string]any{"ok": true}, nil
			}
			switch args["path"] {
			case "good.txt":
				return map[string]any{"path": "good.txt", "content": "hello"}, nil
			case "binary.bin":
				return map[string]any{
					"path":      "binary.bin",
					"type":      "binary",
					"is_binary": true,
					"error":     "Binary file cannot be read as UTF-8 text",
				}, nil
			default:
				return map[string]any{"ok": false, "error": "refused"}, nil
			}
		},
		nil,
		nil,
	)

	res, err := runner.RunPlan(context.Background(), codemode.Plan{
		Steps: []codemode.Step{
			{
				ID:            "reads",
				ParallelReads: []string{"good.txt", "binary.bin", "denied.txt"},
			},
			{
				ID:   "next",
				Tool: "after",
			},
		},
	})
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if res.OK {
		t.Fatalf("expected plan OK=false when parallel_reads contains soft failures, got %+v", res)
	}
	if secondStepRan || len(res.Steps) != 1 {
		t.Fatalf("expected plan to stop after failed parallel_reads step, secondStepRan=%v steps=%+v", secondStepRan, res.Steps)
	}
	if res.Steps[0].OK || !strings.Contains(res.Steps[0].Error, "Binary file") {
		t.Fatalf("unexpected step status: %+v", res.Steps[0])
	}

	items := res.Steps[0].Result.([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 parallel read items, got %d", len(items))
	}
	if items[0].(map[string]any)["ok"] != true {
		t.Fatalf("expected good.txt ok=true, got %+v", items[0])
	}
	if items[1].(map[string]any)["ok"] != false || !strings.Contains(items[1].(map[string]any)["error"].(string), "Binary file") {
		t.Fatalf("expected binary.bin ok=false with error, got %+v", items[1])
	}
	if items[2].(map[string]any)["ok"] != false || items[2].(map[string]any)["error"] != "refused" {
		t.Fatalf("expected denied.txt ok=false with error, got %+v", items[2])
	}
}

func TestRunPlanPropagatesStepTypedStructAndRespectsExplicitOKTrue(t *testing.T) {
	thirdStepRan := false
	runner := codemode.New(
		t.TempDir(),
		func(_ context.Context, name string, _ map[string]any) (any, error) {
			switch name {
			case "lsp_query":
				return map[string]any{"ok": true, "timed_out": true, "diagnostics": []any{}}, nil
			case "soft_continue":
				return map[string]any{"ok": false, "error": "recoverable"}, nil
			case "monitor":
				return devtools.MonitorResult{OK: false, TimedOut: true, Kind: "file"}, nil
			default:
				thirdStepRan = true
				return map[string]any{"ok": true}, nil
			}
		},
		nil,
		nil,
	)

	res, err := runner.RunPlan(context.Background(), codemode.Plan{
		Steps: []codemode.Step{
			{ID: "lsp", Tool: "lsp_query"},
			{ID: "soft", Tool: "soft_continue", ContinueOnError: true},
			{ID: "mon", Tool: "monitor"},
			{ID: "never", Tool: "after"},
		},
	})
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if res.OK {
		t.Fatalf("expected plan OK=false on timed-out monitor step, got %+v", res)
	}
	if thirdStepRan || len(res.Steps) != 3 {
		t.Fatalf("expected plan to stop at monitor step, thirdStepRan=%v steps=%+v", thirdStepRan, res.Steps)
	}
	if !res.Steps[0].OK {
		t.Fatalf("expected explicit ok:true lsp_query step to remain OK=true, got %+v", res.Steps[0])
	}
	if res.Steps[1].OK || res.Steps[1].Error != "recoverable" {
		t.Fatalf("expected soft_continue step OK=false with error, got %+v", res.Steps[1])
	}
	if res.Steps[2].OK {
		t.Fatalf("expected monitor typed struct OK=false step to fail, got %+v", res.Steps[2])
	}
}
