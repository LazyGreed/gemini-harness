package dispatch_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestCallSucceededStatusPropagation(t *testing.T) {
	cases := []struct {
		name  string
		value any
		err   error
		want  bool
	}{
		{
			name:  "error always fails",
			value: map[string]any{"ok": true},
			err:   errors.New("boom"),
			want:  false,
		},
		{
			name:  "explicit ok true with timed_out remains true",
			value: map[string]any{"ok": true, "timed_out": true, "diagnostics": []any{}},
			want:  true,
		},
		{
			name:  "explicit ok true overrides error field",
			value: map[string]any{"ok": true, "error": "non-fatal warning"},
			want:  true,
		},
		{
			name:  "explicit ok false",
			value: map[string]any{"ok": false},
			want:  false,
		},
		{
			name:  "map without ok and non-empty error fails",
			value: map[string]any{"path": "a.bin", "type": "binary", "error": "Binary file cannot be read as UTF-8 text"},
			want:  false,
		},
		{
			name:  "map without ok and whitespace error succeeds",
			value: map[string]any{"path": "a.txt", "error": "   "},
			want:  true,
		},
		{
			name:  "monitor result timed out fails",
			value: devtools.MonitorResult{OK: false, TimedOut: true, Kind: "file"},
			want:  false,
		},
		{
			name:  "monitor result pointer timed out fails",
			value: &devtools.MonitorResult{OK: false, TimedOut: true, Kind: "file"},
			want:  false,
		},
		{
			name:  "monitor result matched succeeds",
			value: devtools.MonitorResult{OK: true, Matched: true, Kind: "file"},
			want:  true,
		},
		{
			name:  "web fetch result failed",
			value: devtools.WebFetchResult{OK: false, Status: 503},
			want:  false,
		},
		{
			name:  "workflow plan check report failed",
			value: workflow.PlanCheckReport{OK: false, Errors: []string{"cycle"}},
			want:  false,
		},
		{
			name:  "workflow join check report failed",
			value: workflow.JoinCheckReport{OK: false, Errors: []string{"unverified"}},
			want:  false,
		},
		{
			name:  "workflow verification report failed",
			value: workflow.VerificationReport{OK: false, Status: "failed"},
			want:  false,
		},
		{
			name:  "codemode plan result pointer failed",
			value: &codemode.PlanResult{OK: false, Error: "step failed"},
			want:  false,
		},
		{
			name:  "typed nil pointer does not panic",
			value: (*codemode.PlanResult)(nil),
			want:  true,
		},
		{
			name:  "batch response failed",
			value: dispatch.BatchResponse{OK: false, FailedCount: 1},
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dispatch.CallSucceeded(tc.value, tc.err); got != tc.want {
				t.Fatalf("CallSucceeded(%#v, %v) = %v, want %v", tc.value, tc.err, got, tc.want)
			}
		})
	}
}

func TestBatchReadTypedStructLspTimeoutAndSpillPreservesFailure(t *testing.T) {
	ops := dispatch.HarnessCatalog(60)
	backends := map[string]dispatch.CallBackend{
		"compute": func(_ context.Context, _ string, args map[string]any) (any, error) {
			switch args["path"] {
			case "oversized_fail.txt":
				return map[string]any{
					"ok":     false,
					"error":  "refused oversized payload",
					"detail": strings.Repeat("x", dispatch.MaxBatchResult+1024),
				}, nil
			case "binary.bin":
				return map[string]any{
					"path":      "binary.bin",
					"type":      "binary",
					"is_binary": true,
					"error":     "Binary file cannot be read as UTF-8 text",
				}, nil
			default:
				return map[string]any{"path": args["path"], "content": "ok"}, nil
			}
		},
		"devtools": func(_ context.Context, name string, _ map[string]any) (any, error) {
			if name == "web_fetch" {
				return devtools.WebFetchResult{OK: false, Status: 503, URL: "http://127.0.0.1/fail"}, nil
			}
			return devtools.MonitorResult{OK: false, Matched: false, TimedOut: true, Kind: "file", Target: "missing.txt"}, nil
		},
		"lsp": func(_ context.Context, _ string, _ map[string]any) (any, error) {
			return map[string]any{"ok": true, "timed_out": true, "diagnostics": []any{}}, nil
		},
	}
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil), backends, nil, nil)
	d.SetBatchSpiller(func(_ context.Context, opName string, _ any) (any, bool) {
		return map[string]any{
			"ok":              true,
			"context_indexed": true,
			"op":              opName,
			"summary":         "spilled to local context",
		}, true
	})

	val, err := d.Call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "binary.bin"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "oversized_fail.txt"}},
			map[string]any{"name": "monitor", "args": map[string]any{"kind": "file", "target": "missing.txt"}},
			map[string]any{"name": "web_fetch", "args": map[string]any{"url": "http://127.0.0.1/fail"}},
			map[string]any{"name": "lsp_query", "args": map[string]any{"action": "diagnostics", "path": "main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if resp.OK || !resp.PartialOK || resp.SucceededCount != 2 || resp.FailedCount != 4 {
		t.Fatalf("unexpected batch_read summary: %+v", resp)
	}

	wantOK := []bool{true, false, false, false, false, true}
	for i, want := range wantOK {
		if resp.Results[i].OK != want {
			t.Fatalf("result[%d] (%s) OK = %v, want %v (raw=%s)", i, resp.Results[i].Name, resp.Results[i].OK, want, string(resp.Results[i].Result))
		}
	}
	// Verify the oversized failed item was actually spilled yet kept OK=false.
	var spilled map[string]any
	if err := json.Unmarshal(resp.Results[2].Result, &spilled); err != nil {
		t.Fatalf("unmarshal spilled result: %v", err)
	}
	if spilled["context_indexed"] != true {
		t.Fatalf("expected oversized item to be spilled, got %+v", spilled)
	}
}

func TestSequentialBatchStopsOnTypedStructFailure(t *testing.T) {
	ops := dispatch.HarnessCatalog(60)
	calledSecond := false
	backends := map[string]dispatch.CallBackend{
		"workflow": func(_ context.Context, _ string, _ map[string]any) (any, error) {
			return workflow.PlanCheckReport{OK: false, Action: "plan_check", Errors: []string{"invalid graph"}}, nil
		},
		"compute": func(_ context.Context, _ string, _ map[string]any) (any, error) {
			calledSecond = true
			return map[string]any{"ok": true}, nil
		},
	}
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil), backends, nil, nil)

	val, err := d.Call(context.Background(), "batch", map[string]any{
		"stop_on_error": true,
		"calls": []any{
			map[string]any{"name": "v2_stream_plan", "args": map[string]any{"action": "preflight"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "after.txt"}},
		},
	})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if resp.OK || resp.SucceededCount != 0 || resp.FailedCount != 2 {
		t.Fatalf("unexpected sequential batch response: %+v", resp)
	}
	if resp.Results[0].OK {
		t.Fatalf("expected workflow_plan step OK=false, got %+v", resp.Results[0])
	}
	if !resp.Results[1].Skip || calledSecond {
		t.Fatalf("expected second step skipped on typed struct failure, got %+v (calledSecond=%v)", resp.Results[1], calledSecond)
	}
}
