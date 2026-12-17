package dispatch_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestJobControlKillAcceptsWaitSec(t *testing.T) {
	t.Parallel()

	var gotName string
	var gotArgs map[string]any
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"jobs": func(ctx context.Context, name string, args map[string]any) (any, error) {
			gotName = name
			gotArgs = args
			return map[string]any{"ok": true, "status": "killed"}, nil
		},
	})

	call, err := d.Prepare("job_control", map[string]any{
		"action":   "kill",
		"job_id":   "job-123",
		"wait_sec": 2.5,
	})
	if err != nil {
		t.Fatalf("Prepare(job_control kill with wait_sec) failed: %v", err)
	}
	if call.ReadOnly {
		t.Fatalf("expected job_control(action=kill) to be ReadOnly=false")
	}
	if got := call.Args["wait_sec"]; got != 2.5 {
		t.Fatalf("bound wait_sec = %v (%T), want 2.5", got, got)
	}

	if _, err := d.Call(context.Background(), "act", map[string]any{
		"name": "job_control",
		"args": map[string]any{
			"action":   "kill",
			"job_id":   "job-123",
			"wait_sec": 0,
		},
	}); err != nil {
		t.Fatalf("act(job_control kill with wait_sec=0) failed: %v", err)
	}
	if gotName != "job_control" {
		t.Fatalf("backend called with name=%q, want job_control", gotName)
	}
	if gotArgs["action"] != "kill" || gotArgs["job_id"] != "job-123" || gotArgs["wait_sec"] != 0.0 {
		t.Fatalf("unexpected backend args: %#v", gotArgs)
	}

	// Verify action-scoped describe schema includes wait_sec for kill.
	descAny, err := d.Call(context.Background(), "describe", map[string]any{
		"name":   "job_control",
		"action": "kill",
	})
	if err != nil {
		t.Fatalf("describe(job_control, kill) failed: %v", err)
	}
	raw, err := json.Marshal(descAny)
	if err != nil {
		t.Fatalf("marshal describe output: %v", err)
	}
	var desc struct {
		InputSchema struct {
			Properties map[string]any `json:"properties"`
		} `json:"input_schema"`
	}
	if err := json.Unmarshal(raw, &desc); err != nil {
		t.Fatalf("unmarshal describe output: %v", err)
	}
	if _, ok := desc.InputSchema.Properties["wait_sec"]; !ok {
		t.Fatalf("describe(job_control, kill) input_schema missing wait_sec: %s", string(raw))
	}
}
