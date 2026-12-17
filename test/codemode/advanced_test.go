package codemode_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
)

func TestRunPlanVariablesConditionsParallelReadsAndSelect(t *testing.T) {
	root := t.TempDir()
	var activeReads atomic.Int32
	var peakReads atomic.Int32

	runner := codemode.New(
		root,
		func(_ context.Context, name string, args map[string]any) (any, error) {
			switch name {
			case "check_env":
				return map[string]any{
					"status": "ready",
					"meta":   map[string]any{"region": "us-east", "secret": "hidden"},
					"noise":  "ignore-me",
				}, nil
			case "file_read":
				cur := activeReads.Add(1)
				for {
					prev := peakReads.Load()
					if cur <= prev || peakReads.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer activeReads.Add(-1)
				path, _ := args["path"].(string)
				return map[string]any{
					"path":    path,
					"content": "contents-of-" + path,
					"bytes":   len(path),
				}, nil
			case "summarize":
				return map[string]any{
					"label":  args["label"],
					"region": args["region"],
					"count":  len(args["files"].([]any)),
					"debug":  "drop-me",
				}, nil
			default:
				return map[string]any{"tool": name}, nil
			}
		},
		func() []codemode.ToolSpec {
			return []codemode.ToolSpec{
				{Name: "check_env", ReadOnly: true},
				{Name: "file_read", ReadOnly: true},
				{Name: "summarize", ReadOnly: true},
			}
		},
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)

	plan := codemode.Plan{
		Vars: map[string]any{
			"prefix": "pkg",
		},
		MaxToolCalls: 10,
		TimeoutSec:   15,
		Select:       []string{"label", "region", "count"},
		Steps: []codemode.Step{
			{
				ID:     "env",
				Tool:   "check_env",
				SaveAs: "env",
				Select: []string{"status", "meta.region"},
			},
			{
				ID:   "skipped_branch",
				Tool: "summarize",
				When: &codemode.Condition{
					Var:    "env.status",
					Equals: "broken",
				},
			},
			{
				ID:             "read_files",
				ParallelReads:  []string{"${prefix}/a.go", "${prefix}/b.go", "${prefix}/c.go"},
				MaxConcurrency: 2,
				When: &codemode.Condition{
					Var:    "env.status",
					Equals: "ready",
				},
				SaveAs: "files",
				Select: []string{"content"},
			},
			{
				ID:   "final",
				Tool: "summarize",
				Args: map[string]any{
					"label":  "summary-${env.status}",
					"region": "$env.meta.region",
					"files":  "$files",
				},
			},
		},
	}

	res, err := runner.RunPlan(context.Background(), plan)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected plan OK, got error=%q steps=%+v", res.Error, res.Steps)
	}
	// 1 (check_env) + 0 (skipped) + 3 (parallel reads) + 1 (summarize) = 5 tool calls.
	if res.ToolCalls != 5 {
		t.Fatalf("expected 5 tool calls, got %d", res.ToolCalls)
	}
	if len(res.Steps) != 4 || !res.Steps[1].Skipped {
		t.Fatalf("expected step 2 to be skipped, got %+v", res.Steps)
	}
	if peakReads.Load() > 2 {
		t.Fatalf("expected bounded concurrency <= 2, observed peak %d", peakReads.Load())
	}

	// Verify deterministic path order and selective projection in parallel reads.
	filesOut := res.Steps[2].Result.([]any)
	wantPaths := []string{"pkg/a.go", "pkg/b.go", "pkg/c.go"}
	for i, want := range wantPaths {
		entry := filesOut[i].(map[string]any)
		if entry["path"] != want {
			t.Fatalf("parallel read order mismatch at %d: got %v want %s", i, entry["path"], want)
		}
		inner := entry["result"].(map[string]any)
		if _, hasBytes := inner["bytes"]; hasBytes {
			t.Fatalf("expected bytes field to be filtered out, got %+v", inner)
		}
	}

	// Verify final output projection removed debug field and preserved interpolated values.
	outMap := res.Output.(map[string]any)
	if outMap["label"] != "summary-ready" || outMap["region"] != "us-east" || outMap["count"] != 3 {
		t.Fatalf("unexpected projected final output: %+v", outMap)
	}
	if _, hasDebug := outMap["debug"]; hasDebug {
		t.Fatalf("expected debug field to be filtered out: %+v", outMap)
	}
}

func TestRunPlanEnforcesCallBudget(t *testing.T) {
	runner := codemode.New(
		t.TempDir(),
		func(_ context.Context, _ string, args map[string]any) (any, error) {
			return map[string]any{"path": args["path"]}, nil
		},
		nil,
		nil,
	)

	res, err := runner.RunPlan(context.Background(), codemode.Plan{
		MaxToolCalls: 2,
		Steps: []codemode.Step{
			{
				ID:            "too_many_reads",
				ParallelReads: []string{"a.go", "b.go", "c.go"},
			},
		},
	})
	if err != nil {
		t.Fatalf("RunPlan returned unexpected error: %v", err)
	}
	if res.OK || !strings.Contains(res.Error, "max_tool_calls") {
		t.Fatalf("expected budget exceeded failure, got %+v", res)
	}
	if res.ToolCalls != 0 {
		t.Fatalf("expected 0 consumed calls when up-front budget reservation fails, got %d", res.ToolCalls)
	}
}

func TestCallSupportsStructuredPlanAndScriptAdvancedHelpers(t *testing.T) {
	runner := codemode.New(
		t.TempDir(),
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "file_read" {
				p, _ := args["path"].(string)
				return map[string]any{"path": p, "body": "body:" + p, "extra": "drop"}, nil
			}
			return map[string]any{"tool": name, "args": args}, nil
		},
		func() []codemode.ToolSpec {
			return []codemode.ToolSpec{{Name: "file_read", ReadOnly: true}}
		},
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)
	runner.SetHostMode(func() bool { return true })

	// Structured plan invoked through Call preserves backward compatibility.
	planResAny, err := runner.Call(context.Background(), "codemode", map[string]any{
		"max_tool_calls": 5,
		"plan": map[string]any{
			"steps": []map[string]any{
				{
					"id":             "reads",
					"parallel_reads": []string{"x.txt", "y.txt"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Call with plan: %v", err)
	}
	planRes := planResAny.(*codemode.PlanResult)
	if !planRes.OK || planRes.ToolCalls != 2 {
		t.Fatalf("unexpected Call(plan) result: %+v", planRes)
	}

	// Python advanced helpers: parallel_read, vars, when, select_fields + top-level select.
	if _, err := exec.LookPath("python3"); err == nil {
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "python",
			"vars":     map[string]any{"enabled": true},
			"select":   []string{"chosen", "count"},
			"code": `
vars.set("tag", "v3")
reads = when(vars.get("enabled"), lambda: parallel_read(["a.txt", "b.txt"], max_concurrency=2))
filtered = select_fields(reads[0]["result"], ["body"])
text({"chosen": filtered["body"], "count": len(reads), "tag": vars.get("tag"), "noise": "omit"})
`,
		})
		if err != nil {
			t.Fatalf("python advanced call: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != true || m["tool_calls"] != 2 {
			t.Fatalf("unexpected python advanced result: %+v", m)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(m["output"].(string)), &out); err != nil {
			t.Fatalf("unmarshal python output %q: %v", m["output"], err)
		}
		if out["chosen"] != "body:a.txt" || out["count"] != float64(2) {
			t.Fatalf("unexpected python projected output: %+v", out)
		}
		if _, hasNoise := out["noise"]; hasNoise {
			t.Fatalf("expected noise to be filtered out: %+v", out)
		}
	}

	// JS advanced helpers: parallelRead, vars, when, selectFields + top-level select.
	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"vars":     map[string]any{"enabled": true},
			"select":   []string{"chosen", "count"},
			"code": `
await vars.set("tag", "v3");
const reads = await when(await vars.get("enabled"), () => parallelRead(["a.txt", "b.txt"], { maxConcurrency: 2 }));
const filtered = await selectFields(reads[0].result, ["body"]);
return { chosen: filtered.body, count: reads.length, tag: await vars.get("tag"), noise: "omit" };
`,
		})
		if err != nil {
			t.Fatalf("js advanced call: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != true || m["tool_calls"] != 2 {
			t.Fatalf("unexpected js advanced result: %+v", m)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(m["output"].(string)), &out); err != nil {
			t.Fatalf("unmarshal js output %q: %v", m["output"], err)
		}
		if out["chosen"] != "body:a.txt" || out["count"] != float64(2) {
			t.Fatalf("unexpected js projected output: %+v", out)
		}
		if _, hasNoise := out["noise"]; hasNoise {
			t.Fatalf("expected noise to be filtered out: %+v", out)
		}
	}
}

func TestParallelReadsForwardsProjectAndRangeArgsAndJSLineOffset(t *testing.T) {
	var captured []map[string]any
	runner := codemode.New(
		t.TempDir(),
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "file_read" {
				cp := make(map[string]any, len(args))
				for k, v := range args {
					cp[k] = v
				}
				captured = append(captured, cp)
				return map[string]any{"path": args["path"], "project_id": args["project_id"]}, nil
			}
			return map[string]any{"tool": name}, nil
		},
		func() []codemode.ToolSpec {
			return []codemode.ToolSpec{{Name: "file_read", ReadOnly: true}}
		},
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)
	runner.SetHostMode(func() bool { return true })

	// 1. Structured Plan forwards project_id and start_line/end_line/max_lines in parallel_reads.
	planRes, err := runner.RunPlan(context.Background(), codemode.Plan{
		ProjectID: "proj-plan",
		Steps: []codemode.Step{
			{
				ID:            "reads",
				ParallelReads: []string{"a.go"},
				Args: map[string]any{
					"start_line": 10,
					"end_line":   25,
					"max_lines":  16,
				},
			},
		},
	})
	if err != nil || !planRes.OK {
		t.Fatalf("RunPlan failed: err=%v res=%+v", err, planRes)
	}
	if len(captured) != 1 || captured[0]["project_id"] != "proj-plan" ||
		captured[0]["start_line"] != 10 || captured[0]["end_line"] != 25 || captured[0]["max_lines"] != 16 {
		t.Fatalf("unexpected Plan parallel_reads args: %+v", captured)
	}

	// 2. Python parallel_read forwards project_id and line range options.
	if _, err := exec.LookPath("python3"); err == nil {
		captured = nil
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language":   "python",
			"project_id": "proj-py",
			"code": `
reads = parallel_read(["b.go"], start_line=3, end_line=12, max_lines=10)
text(len(reads))
`,
		})
		if err != nil || res.(map[string]any)["ok"] != true {
			t.Fatalf("python parallel_read failed: err=%v res=%+v", err, res)
		}
		if len(captured) != 1 || captured[0]["project_id"] != "proj-py" ||
			captured[0]["start_line"] != float64(3) || captured[0]["end_line"] != float64(12) || captured[0]["max_lines"] != float64(10) {
			t.Fatalf("unexpected python parallel_read args: %+v", captured)
		}
	}

	// 3. JS parallelRead forwards project_id and line range options, and JS error stacks adjust line by -2.
	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		captured = nil
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language":   "js",
			"project_id": "proj-js",
			"code": `
const reads = await parallelRead(["c.go"], { start_line: 5, end_line: 20, max_lines: 16 });
return reads.length;
`,
		})
		if err != nil || res.(map[string]any)["ok"] != true {
			t.Fatalf("js parallelRead failed: err=%v res=%+v", err, res)
		}
		if len(captured) != 1 || captured[0]["project_id"] != "proj-js" ||
			captured[0]["start_line"] != float64(5) || captured[0]["end_line"] != float64(20) || captured[0]["max_lines"] != float64(16) {
			t.Fatalf("unexpected js parallelRead args: %+v", captured)
		}

		// Error thrown on line 3 of user code must report line 3 (not line 5 from AsyncFunction wrapper).
		errRes, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"code":     "const a = 1;\nconst b = 2;\nthrow new Error('boom_line_three');",
		})
		if err != nil {
			t.Fatalf("js error call returned Go err: %v", err)
		}
		em := errRes.(map[string]any)
		if em["ok"] == true {
			t.Fatalf("expected js throw to return ok=false, got %+v", em)
		}
		stderr, _ := em["stderr"].(string)
		if !strings.Contains(stderr, ":3:") {
			t.Fatalf("expected adjusted line number :3: in JS stack trace, got stderr=%q", stderr)
		}
	}
}
