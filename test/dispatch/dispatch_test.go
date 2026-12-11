package dispatch_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/cua"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func testDispatcher(t *testing.T, backend dispatch.CallBackend) *dispatch.Dispatcher {
	t.Helper()
	ops := dispatch.HarnessCatalog(60)
	return dispatch.New(ops, dispatch.ToolSignatures("compact", nil), map[string]dispatch.CallBackend{
		"compute": backend, "workflow": backend, "code": backend,
	}, nil, nil)
}

func TestDispatchPreflightAndOrder(t *testing.T) {
	var called []string
	d := testDispatcher(t, func(_ context.Context, name string, args map[string]any) (any, error) {
		called = append(called, name)
		if args["path"] == "missing" {
			return map[string]any{"ok": false}, nil
		}
		return args, nil
	})
	ctx := context.Background()
	for _, check := range []struct{ tool, input string }{
		{"batch", `[{"name":"file_write","args":{"path":"file","content":"write"}},{"name":"file_read","args":{"path":"first","path":"second"}}]`},
		{"batch", `[{"name":"file_write","args":{"path":"file","content":"write"}},{"name":"inspect","args":{"name":"file_read"}}]`},
	} {
		if _, err := d.Call(ctx, check.tool, map[string]any{"calls_json": check.input}); err == nil || len(called) != 0 {
			t.Fatalf("expected preflight error before side effects, got %v with calls %v", err, called)
		}
	}
	// Parallel batch_read validates per-item: valid read executes, mutating item fails without executing.
	brVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls_json": `[{"name":"file_read","args":{"path":"ok"}},{"name":"file_write","args":{"path":"file","content":"write"}}]`,
	})
	if err != nil {
		t.Fatalf("expected per-item batch_read response, got top-level error %v", err)
	}
	brResp := brVal.(dispatch.BatchResponse)
	if brResp.OK || !brResp.PartialOK || brResp.SucceededCount != 1 || brResp.FailedCount != 1 || len(called) != 1 || called[0] != "file_read" || !brResp.Results[0].OK || brResp.Results[1].OK || !strings.Contains(brResp.Results[1].Error, "read-only") {
		t.Fatalf("unexpected per-item batch_read response %+v, calls %v", brResp, called)
	}
	called = nil
	for _, check := range []struct{ name, input string }{
		{"file_write", `{"path":"test","content":"write"}`},
		{"file_read", `{"path":"test","other":1}`},
		{"file_read", `{"path":4}`},
		{"task_manage", `{"action":"new"}`},
	} {
		if _, err := d.Call(ctx, "inspect", map[string]any{"name": check.name, "args_json": check.input}); err == nil || len(called) != 0 {
			t.Fatalf("expected validation error before dispatch, got %v with calls %v", err, called)
		}
	}
	input := `[{"name":"file_write","args":{"path":"file","content":"write"}},{"name":"file_read","args":{"path":"missing"}},{"name":"file_read","args":{"path":"last"}}]`
	value, err := d.Call(ctx, "batch", map[string]any{"calls_json": input})
	if err != nil {
		t.Fatal(err)
	}
	response := value.(dispatch.BatchResponse)
	if response.OK || len(called) != 2 || !response.Results[0].OK || response.Results[1].OK || !response.Results[2].Skip {
		t.Fatalf("unexpected stop-on-error response %+v, calls %v", response, called)
	}
	called = nil
	value, err = d.Call(ctx, "batch", map[string]any{"calls_json": input, "stop_on_error": false})
	if err != nil || len(called) != 3 || !value.(dispatch.BatchResponse).Results[2].OK {
		t.Fatalf("continue-on-error response %+v, error %v, calls %v", value, err, called)
	}
	called = nil
	_, err = d.Call(ctx, "inspect", map[string]any{"name": "task_manage"})
	if err != nil || len(called) != 1 || called[0] != "task_manage" {
		t.Fatalf("default action should be a read, got %v, %v", called, err)
	}
}

func TestDispatchNativeValidationAndPreflight(t *testing.T) {
	called := 0
	d := testDispatcher(t, func(_ context.Context, _ string, args map[string]any) (any, error) {
		called++
		return args, nil
	})
	ctx := context.Background()
	first := map[string]any{"name": "file_write", "args": map[string]any{"path": "first", "content": "ok"}}
	for _, test := range []struct {
		tool string
		args map[string]any
	}{
		{"inspect", map[string]any{"name": "file_read", "args": map[string]any{"path": "ok"}, "args_json": `{"path":"ok"}`}},
		{"inspect", map[string]any{"name": "file_read", "args": map[string]any{"path": "ok", "unknown": true}}},
		{"inspect", map[string]any{"name": "file_read", "args": map[string]any{"path": strings.Repeat("x", dispatch.MaxArgumentJSON)}}},
		{"inspect", map[string]any{"name": "file_read", "args": nil}},
		{"batch", map[string]any{"calls": []any{first}, "calls_json": `[]`}},
		{"batch", map[string]any{"calls": []any{first, map[string]any{"name": "file_read", "args": []any{}}}}},
		{"batch", map[string]any{"calls": []any{first, map[string]any{"name": "file_read", "extra": true}}}},
		{"batch", map[string]any{"calls": []any{first, map[string]any{"name": "file_read", "args": map[string]any{"path": 3}}}}},
		{"batch", map[string]any{"calls": []any{first, map[string]any{"name": "file_read", "args": map[string]any{"path": strings.Repeat("x", dispatch.MaxArgumentJSON)}}}}},
		{"batch", map[string]any{"calls": make([]any, dispatch.MaxBatchCalls+1)}},
		{"batch_read", map[string]any{"calls": []any{}}},
		{"batch_read", map[string]any{"calls": make([]any, dispatch.MaxBatchCalls+1)}},
		{"act", map[string]any{"name": "task_manage", "args": map[string]any{"action": "create", "title": "fixture", "state": []any{}}}},
		{"act", map[string]any{"name": "task_manage", "args": map[string]any{"action": "create", "title": "fixture", "state": map[string]any{}, "state_json": `{}`}}},
		{"act", map[string]any{"name": "v2_verify_integration", "args": map[string]any{"task_id": "fixture", "integration_ref": "ref", "check_commands": []any{"true", 4}}}},
	} {
		if _, err := d.Call(ctx, test.tool, test.args); err == nil || called != 0 {
			t.Fatalf("invalid %s dispatched %d calls: %v", test.tool, called, err)
		}
	}
	second := map[string]any{"name": "file_read", "args": map[string]any{"path": "second"}}
	value, err := d.Call(ctx, "batch", map[string]any{"calls": []any{first, second}})
	if err != nil || !value.(dispatch.BatchResponse).OK || called != 2 || value.(dispatch.BatchResponse).Results[1].Name != "file_read" {
		t.Fatalf("native batch failed: %+v, %v", value, err)
	}
	d.EmergencyStop()
	if _, err := d.Call(ctx, "act", first); !errors.Is(err, dispatch.ErrEmergencyStop) || called != 2 {
		t.Fatalf("native action skipped mutating latch: %v (%d calls)", err, called)
	}
	if _, err := d.Call(ctx, "inspect", second); err != nil || called != 3 {
		t.Fatalf("native read failed after stop: %v (%d calls)", err, called)
	}
}

func TestDispatchPiToolValidationAndAfterToolError(t *testing.T) {
	called := 0
	d := dispatch.New(dispatch.HarnessCatalog(60), dispatch.ToolSignatures("compact", nil), map[string]dispatch.CallBackend{
		"compute": func(_ context.Context, _ string, args map[string]any) (any, error) {
			called++
			return args, nil
		},
		"piext_direct": func(_ context.Context, _ string, args map[string]any) (any, error) {
			called++
			return args, nil
		},
	}, nil, nil)
	d.SetPiExtLookup(func(toolName string) (dispatch.Operation, bool) {
		if toolName == "typed_tool" {
			return dispatch.NewPiToolOperation("typed_tool", "typed pi tool", map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"who"},
				"properties": map[string]any{
					"who": map[string]any{"type": "string"},
				},
			}), true
		}
		return dispatch.Operation{}, false
	})

	ctx := context.Background()
	if _, err := d.Prepare("pi:", nil); err == nil {
		t.Fatal("expected error for empty pi: tool name")
	}
	if _, err := d.Call(ctx, "act", map[string]any{"name": "pi:typed_tool", "args": map[string]any{}}); err == nil || called != 0 {
		t.Fatalf("expected missing required pi: arg validation error before execution, got err=%v called=%d", err, called)
	}
	if _, err := d.Call(ctx, "act", map[string]any{"name": "pi:typed_tool", "args": map[string]any{"who": 123}}); err == nil || called != 0 {
		t.Fatalf("expected wrong type pi: arg validation error before execution, got err=%v called=%d", err, called)
	}
	if _, err := d.Call(ctx, "act", map[string]any{"name": "pi:typed_tool", "args": map[string]any{"who": "ok", "extra": true}}); err == nil || called != 0 {
		t.Fatalf("expected additionalProperties rejection for pi: tool, got err=%v called=%d", err, called)
	}
	if _, err := d.Call(ctx, "act", map[string]any{"name": "pi:typed_tool", "args": map[string]any{"who": "gemini"}}); err != nil || called != 1 {
		t.Fatalf("valid pi: tool call failed: err=%v called=%d", err, called)
	}

	d.SetAfterTool(func(context.Context, string, map[string]any, any) (any, error) {
		return nil, errors.New("redaction hook crashed")
	})
	if _, err := d.Call(ctx, "inspect", map[string]any{"name": "file_read", "args": map[string]any{"path": "a.txt"}}); err == nil || !strings.Contains(err.Error(), "redaction hook crashed") {
		t.Fatalf("expected afterTool hook error to fail closed instead of being swallowed, got %v", err)
	}
}

func TestBatchPrevalidatesTaskStateAndDesktopShapes(t *testing.T) {
	cuaOps, err := dispatch.DesktopCatalog(desktop.Names())
	if err != nil {
		t.Fatal(err)
	}
	ops := append(dispatch.HarnessCatalog(60), cuaOps...)
	called := 0
	backend := func(context.Context, string, map[string]any) (any, error) {
		called++
		return nil, nil
	}
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil), map[string]dispatch.CallBackend{
		"compute": backend, "workflow": backend, "desktop": backend, "code": backend,
	}, nil, nil)
	first := map[string]any{"name": "file_write", "args": map[string]any{"path": "first", "content": "ok"}}
	for _, test := range []struct {
		label, tool, want string
		args              map[string]any
	}{
		{"malformed packed create", "task_manage", "state_json", map[string]any{"action": "create", "title": "Fixture", "state_json": "[1]"}},
		{"oversized native update", "task_manage", "state", map[string]any{"action": "update", "task_id": "fixture", "state": map[string]any{"payload": strings.Repeat("x", 64<<10)}}},
		{"malformed packed checkpoint", "task_manage", "state_json", map[string]any{"action": "checkpoint", "task_id": "fixture", "label": "Fixture", "state_json": "{\x00}"}},
		{"oversized packed checkpoint", "task_manage", "state_json", map[string]any{"action": "checkpoint", "task_id": "fixture", "label": "Fixture", "state_json": "{" + strings.Repeat(" ", 64<<10) + "}"}},
		{"invalid target pid", "cua_click", "target.pid", map[string]any{"target": map[string]any{"kind": "window", "pid": "123", "window_id": 7}}},
		{"missing target kind", "cua_click", "target.kind", map[string]any{"target": map[string]any{"pid": 123}}},
		{"bad schedule timeout", "task_manage", "timeout_sec", map[string]any{"action": "schedule", "timeout_sec": "120"}},
		{"native null task state", "task_manage", "state", map[string]any{"action": "update", "state": nil}},
		{"null click target", "cua_click", "target must be object", map[string]any{"target": nil, "element_token": "s0000002a:11"}},
		{"click token with incomplete window target", "cua_click", "target.pid", map[string]any{"target": map[string]any{"kind": "window", "window_id": 7}, "element_token": "s0000002a:11"}},
		{"drag with missing display", "cua_drag", "target.display_id", map[string]any{"target": map[string]any{"kind": "desktop"}, "from_x": 3, "from_y": 4, "to_x": 5, "to_y": 6}},
		{"hotkey with oversized pid", "cua_hotkey", "target.pid", map[string]any{"target": map[string]any{"kind": "window", "pid": json.Number("2147483648"), "window_id": 7}, "keys": []any{"Ctrl", "C"}}},
		{"key with empty display", "cua_press_key", "target.display_id", map[string]any{"target": map[string]any{"kind": "desktop", "display_id": ""}, "key": "Enter"}},
		{"scroll with zero window", "cua_scroll", "target.window_id", map[string]any{"target": map[string]any{"kind": "window", "pid": 1, "window_id": 0}, "direction": "down"}},
		{"text with unknown kind", "cua_type_text", "target.kind", map[string]any{"target": map[string]any{"kind": "app"}, "text": "fixture"}},
		{"completed handoff without ref", "task_manage", "expected_ref", map[string]any{"action": "complete_handoff", "result": "reported_complete"}},
		{"plan status on define", "v2_stream_plan", "status must be one of planned", map[string]any{"action": "define_stream", "status": "running"}},
		{"unknown window field with valid token", "cua_click", "target.future", map[string]any{"target": map[string]any{"kind": "window", "pid": 3, "window_id": 7, "future": true}, "element_token": "s0000002a:11"}},
		{"cross-branch desktop field with valid token", "cua_scroll", "target.window_id", map[string]any{"target": map[string]any{"kind": "desktop", "display_id": "primary", "window_id": 7}, "direction": "down", "element_token": "s0000002a:11"}},
		{"cross-branch window field with valid token", "cua_right_click", "target.display_id", map[string]any{"target": map[string]any{"kind": "window", "pid": 3, "window_id": 7, "display_id": "primary"}, "element_token": "s0000002a:11"}},
		{"click without input", "cua_click", "click requires", map[string]any{}},
		{"double click without input", "cua_double_click", "click requires", map[string]any{}},
		{"partial double click", "cua_double_click", "both x and y", map[string]any{"y": 3, "element_token": "s0000002a:11"}},
		{"right click coordinates without selector", "cua_right_click", "window target", map[string]any{"x": 3, "y": 4}},
		{"right click with desktop target", "cua_right_click", "target.kind", map[string]any{"target": map[string]any{"kind": "desktop", "display_id": "primary"}, "x": 3, "y": 4}},
		{"drag without selector", "cua_drag", "drag requires", map[string]any{"from_x": 3, "from_y": 4, "to_x": 5, "to_y": 6}},
		{"drag without endpoint", "cua_drag", "to_y", map[string]any{"window_id": 7, "from_x": 3, "from_y": 4, "to_x": 5}},
		{"hotkey without selector", "cua_hotkey", "requires a target", map[string]any{"keys": []any{"Ctrl", "C"}}},
		{"key without selector", "cua_press_key", "requires a target", map[string]any{"key": "Enter"}},
		{"scroll without selector", "cua_scroll", "requires a target", map[string]any{"direction": "down"}},
		{"text without selector", "cua_type_text", "requires a target", map[string]any{"text": "fixture"}},
		{"set value target without token", "cua_set_value", "element_token", map[string]any{"target": map[string]any{"kind": "window", "pid": 3, "window_id": 7}, "value": "fixture"}},
		{"set value token without value", "cua_set_value", "value", map[string]any{"element_token": "s0000002a:11"}},
		{"set value malformed token", "cua_set_value", "snapshot token", map[string]any{"element_token": "bad", "value": "fixture"}},
		{"partial click", "cua_click", "both x and y", map[string]any{"x": 3, "element_token": "s0000002a:11"}},
		{"click with invalid token", "cua_click", "snapshot token", map[string]any{"element_token": "unbound"}},
		{"click with no destination", "cua_click", "require a desktop target or a window_id", map[string]any{"x": 3, "y": 4}},
		{"click with invalid button", "cua_click", "button", map[string]any{"target": map[string]any{"kind": "window", "pid": 3, "window_id": 7}, "x": 3, "y": 4, "button": "invalid"}},
		{"click with invalid coordinate frame", "cua_click", "coordinate_frame", map[string]any{"window_id": 7, "x": 3, "y": 4, "coordinate_frame": "invalid"}},
		{"click with invalid delivery mode", "cua_click", "delivery_mode", map[string]any{"element_token": "s0000002a:11", "delivery_mode": "invalid"}},
		{"click with negative UI tree revision", "cua_click", "ui_tree_revision", map[string]any{"element_token": "s0000002a:11", "ui_tree_revision": -1}},
		{"invalid hotkey entry", "cua_hotkey", "keys[1]", map[string]any{"keys": []any{"Ctrl", 2}}},
		{"mixed click target", "cua_click", "flat selectors", map[string]any{"target": map[string]any{"kind": "desktop"}, "scope": "desktop", "x": 3, "y": 4}},
		{"mixed drag target", "cua_drag", "flat selectors", map[string]any{"target": map[string]any{"kind": "desktop"}, "pid": 1, "from_x": 3, "from_y": 4, "to_x": 5, "to_y": 6}},
		{"mixed hotkey target", "cua_hotkey", "flat selectors", map[string]any{"target": map[string]any{"kind": "desktop"}, "window_id": 7, "keys": []any{"Ctrl", "C"}}},
		{"mixed key target", "cua_press_key", "flat selectors", map[string]any{"target": map[string]any{"kind": "desktop"}, "scope": "desktop", "key": "Enter"}},
		{"mixed scroll target", "cua_scroll", "flat selectors", map[string]any{"target": map[string]any{"kind": "desktop"}, "pid": 1, "direction": "down"}},
		{"mixed text target", "cua_type_text", "flat selectors", map[string]any{"target": map[string]any{"kind": "desktop"}, "window_id": 7, "text": "fixture"}},
	} {
		t.Run(test.label, func(t *testing.T) {
			called = 0
			second := map[string]any{"name": test.tool, "args": test.args}
			_, err := d.Call(context.Background(), "batch", map[string]any{"calls": []any{first, second}})
			if err == nil || !strings.Contains(err.Error(), test.want) || called != 0 {
				t.Fatalf("invalid second call dispatched %d backend calls: %v", called, err)
			}
		})
	}
	for _, call := range []struct {
		tool, name string
		args       map[string]any
	}{
		{"inspect", "task_manage", map[string]any{"action": "list", "state_json": "ignored"}},
		{"inspect", "v2_stream_plan", map[string]any{"action": "list", "status": "unused"}},
		{"act", "cua_click", map[string]any{"target": map[string]any{"kind": "window", "pid": 3, "window_id": 7}, "session": "legacy", "x": 3, "y": 4}},
		{"act", "cua_click", map[string]any{"coordinate_frame": "desktop", "x": 3, "y": 4}},
		{"act", "cua_double_click", map[string]any{"element_token": "s0000002a:11"}},
		{"act", "cua_double_click", map[string]any{"pid": 3, "x": 3, "y": 4}},
		{"act", "cua_right_click", map[string]any{"element_token": "s0000002a:11", "session": "legacy"}},
		{"act", "cua_right_click", map[string]any{"pid": 3, "x": 3, "y": 4}},
		{"act", "cua_drag", map[string]any{"pid": 3, "from_x": 3, "from_y": 4, "to_x": 5, "to_y": 6}},
		{"act", "cua_hotkey", map[string]any{"element_token": "s0000002a:11", "keys": []any{"Ctrl", "C"}}},
		{"act", "cua_hotkey", map[string]any{"pid": 3, "keys": []any{"Escape"}}},
		{"act", "cua_press_key", map[string]any{"target": map[string]any{"kind": "desktop", "display_id": "primary"}, "key": "Enter", "x": 1}},
		{"act", "cua_press_key", map[string]any{"coordinate_frame": "desktop", "key": "Enter"}},
		{"act", "cua_scroll", map[string]any{"scope": "desktop", "direction": "down"}},
		{"act", "cua_type_text", map[string]any{"pid": 3, "text": "fixture"}},
		{"act", "cua_type_text", map[string]any{"coordinate_frame": "desktop", "text": "fixture"}},
		{"act", "cua_set_value", map[string]any{"element_token": "s0000002a:11", "value": "fixture"}},
		{"act", "cua_click", map[string]any{"target": map[string]any{"kind": "desktop", "display_id": "primary"}, "x": 3, "y": 4}},
		{"act", "cua_click", map[string]any{"element_token": "s0000002a:11"}},
		{"act", "cua_click", map[string]any{"scope": "desktop", "x": 3, "y": 4}},
		{"act", "cua_click", map[string]any{"scope": "", "pid": 3, "window_id": 7, "x": 3, "y": 4, "session": "legacy", "button": "LEFT", "delivery_mode": "FOREGROUND", "coordinate_frame": "", "count": 0}},
		{"act", "cua_click", map[string]any{"window_id": 7, "x": 3, "y": 4, "button": "", "delivery_mode": "", "count": 4, "ui_tree_revision": 0}},
		{"act", "code_run", map[string]any{"code": "true"}},
	} {
		if _, err := d.Call(context.Background(), call.tool, map[string]any{"name": call.name, "args": call.args}); err != nil {
			t.Fatalf("compatibility call %s: %v", call.name, err)
		}
	}
}

func TestBatchReadConcurrencyAndStableOrder(t *testing.T) {
	var active, peak atomic.Int32
	started := make(chan string, dispatch.MaxParallelReads)
	release := make(chan struct{})
	d := testDispatcher(t, func(ctx context.Context, _ string, args map[string]any) (any, error) {
		n := active.Add(1)
		for previous := peak.Load(); n > previous && !peak.CompareAndSwap(previous, n); previous = peak.Load() {
		}
		defer active.Add(-1)
		select {
		case started <- args["path"].(string):
		default:
		}
		select {
		case <-release:
			return args["path"], nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	calls := make([]string, dispatch.MaxBatchCalls)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"name":"file_read","args":{"path":"%d"}}`, i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	responses := make(chan dispatch.BatchResponse, 1)
	go func() {
		value, err := d.Call(ctx, "batch_read", map[string]any{"calls_json": "[" + strings.Join(calls, ",") + "]"})
		if err != nil {
			t.Error(err)
			responses <- dispatch.BatchResponse{}
			return
		}
		responses <- value.(dispatch.BatchResponse)
	}()
	for range dispatch.MaxParallelReads {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("parallel reads did not start")
		}
	}
	close(release)
	response := <-responses
	if !response.OK || peak.Load() != dispatch.MaxParallelReads || len(response.Results) != len(calls) {
		t.Fatalf("unexpected parallel result %+v, peak %d", response, peak.Load())
	}
	for i, item := range response.Results {
		if string(item.Result) != fmt.Sprintf(`"%d"`, i) {
			t.Fatalf("result %d is out of order: %s", i, item.Result)
		}
	}
}

func TestDashboardStopGuardsAndAuditRedaction(t *testing.T) {
	active := make(chan struct{})
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	auditLog := audit.New(auditPath, 2048)
	ops := dispatch.HarnessCatalog(60)
	backend := func(ctx context.Context, name string, args map[string]any) (any, error) {
		if name == "file_read" {
			return args, nil
		}
		close(active)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil), map[string]dispatch.CallBackend{
		"compute": backend, "workflow": backend, "code": backend,
	}, auditLog, nil)

	const host = "127.0.0.1:8766"
	dash, err := dashboard.New(host, d, func(context.Context) dashboard.Data {
		return dashboard.Data{JobsStopFailed: true, Sections: []dashboard.Section{{Title: "Tasks", Rows: []dashboard.Row{{Title: "<script>alert(1)</script>"}}}}}
	})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, host, origin, path, form string, forwarded ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(form))
		req.RemoteAddr = "127.0.0.1:12345"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, header := range forwarded {
			req.Header.Set(header, "127.0.0.1")
		}
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
		return w
	}
	page := request("GET", host, "", "/", "")
	if page.Code != 200 || strings.Contains(page.Body.String(), "<script>") || !strings.Contains(page.Body.String(), "&lt;script&gt;") || page.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected dashboard response %d %s", page.Code, page.Body.String())
	}
	token := dash.Token()
	form := url.Values{"token": {token}}.Encode()
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "CF-Connecting-IP", "Via"} {
		if w := request("GET", host, "", "/", "", name); w.Code != 403 {
			t.Fatalf("GET with %s returned %d", name, w.Code)
		}
		if w := request("POST", host, "http://"+host, "/emergency-stop", form, name); w.Code != 403 || d.IsStopped() {
			t.Fatalf("POST with %s returned %d", name, w.Code)
		}
	}
	for _, tc := range []struct {
		host, origin, path, body string
	}{
		{"other.test:8766", "http://" + host, "/emergency-stop", form},
		{host, "", "/emergency-stop", form},
		{host, "http://other.test", "/emergency-stop", form},
		{host, "http://" + host, "/emergency-stop", "token=invalid"},
		{host, "http://" + host, "/emergency-stop?" + form, ""},
	} {
		w := request("POST", tc.host, tc.origin, tc.path, tc.body)
		if w.Code != 403 || d.IsStopped() {
			t.Fatalf("unexpected stop request result %d", w.Code)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := d.Call(ctx, "code_run", map[string]any{"code": "private input"})
		finished <- err
	}()
	select {
	case <-active:
	case <-ctx.Done():
		t.Fatal("mutation did not start")
	}
	if w := request("POST", host, "http://"+host, "/emergency-stop", form); w.Code != 303 {
		t.Fatalf("valid stop got %d", w.Code)
	}
	if page := request("GET", host, "", "/", ""); !strings.Contains(page.Body.String(), "Job cancellation failed.") {
		t.Fatal("dashboard hid a job cancellation failure")
	}
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled mutation, got %v", err)
	}
	if _, err := d.Call(ctx, "code_run", map[string]any{"code": "private input"}); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("latch did not block mutation: %v", err)
	}
	if _, err := d.Call(ctx, "inspect", map[string]any{"name": "file_read", "args_json": `{"path":"private input"}`}); err != nil {
		t.Fatalf("latch blocked read: %v", err)
	}
	content, err := os.ReadFile(auditPath)
	if err != nil || strings.Contains(string(content), "private input") || strings.Contains(string(content), token) {
		t.Fatalf("audit read or redaction failure: %v", err)
	}
	entries, err := auditLog.Recent(10)
	if err != nil || len(entries) != 5 {
		t.Fatalf("unexpected audit entries %v, %v", entries, err)
	}
}

func TestDiscoveryCatalogAndConfig(t *testing.T) {
	d := testDispatcher(t, nil)
	value, err := d.Call(context.Background(), "describe", map[string]any{"name": "task_manage"})
	if err != nil || !value.(dispatch.Operation).Actions["get"] || value.(dispatch.Operation).Actions["create"] {
		t.Fatalf("unexpected task discovery response %+v, %v", value, err)
	}
	encoded, err := json.Marshal(value)
	if err != nil || !strings.Contains(string(encoded), `"default":"list"`) {
		t.Fatalf("missing argument default in discovery %s, %v", encoded, err)
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(cua.RawCatalogJSON(), &entries); err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool, len(entries))
	for name := range entries {
		names["cua_"+name] = true
	}
	cuaOps, err := dispatch.DesktopCatalog(names)
	if err != nil || len(cuaOps) != 42 {
		t.Fatalf("expected 42 CUA signatures, got %d, %v", len(cuaOps), err)
	}
	root, other := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".harness", "config.toml")
	if err := os.WriteFile(path, []byte("port=9876\ntool_mode='legacy'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{config.EnvPrefix + "WORKSPACE_ROOT": other, config.EnvPrefix + "ALLOW_GPU": "off", config.EnvPrefix + "PORT": "9877"}
	cfg, gotPath, err := config.Load(root, "", func(key string) string { return env[key] })
	if err != nil || gotPath != path || cfg.WorkspaceRoot != root || cfg.Port != 9877 || cfg.ToolMode != "legacy" || cfg.AllowGPU {
		t.Fatalf("incorrect precedence: %+v %s %v", cfg, gotPath, err)
	}
	if err := config.EnsureStateDir(cfg); err != nil {
		t.Fatal(err)
	}
	if err := config.Write(cfg, path, false); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), "port=9876") {
		t.Fatalf("existing config replaced without --overwrite-config: %v", err)
	}
}

func TestRecordValueByteCountMatchesJSONMarshalAndSkipsNilAudit(t *testing.T) {
	// Nil audit must not panic or fail even with unmarshalable values (no marshaling work done).
	nilDisp := testDispatcher(t, nil)
	nilDisp.RecordValue("tool_request", "noop", true, time.Now(), make(chan int))

	// Non-nil audit must record exact byte count matching json.Marshal(value).
	auditPath := filepath.Join(t.TempDir(), "audit-bytes.jsonl")
	auditLog := audit.New(auditPath, 4096)
	d := dispatch.New(nil, nil, nil, auditLog, nil)
	payload := map[string]any{
		"ok":    true,
		"items": []string{"alpha", "beta", "gamma"},
		"count": 42,
	}
	wantRaw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	d.RecordValue("tool_request", "sample", true, time.Now(), payload)

	entries, err := auditLog.Recent(10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected audit entries: %+v, err=%v", entries, err)
	}
	if entries[0].RespBytes != len(wantRaw) {
		t.Fatalf("RespBytes = %d, want %d", entries[0].RespBytes, len(wantRaw))
	}
}

func TestBatchReadPerItemValidation(t *testing.T) {
	var executed atomic.Int32
	d := testDispatcher(t, func(_ context.Context, _ string, args map[string]any) (any, error) {
		executed.Add(1)
		return map[string]any{"ok": true, "path": args["path"]}, nil
	})
	ctx := context.Background()

	// Mixed valid and invalid items in batch_read: valid reads still run, invalid items record per-slot errors.
	calls := []any{
		map[string]any{"name": "file_read", "args": map[string]any{"path": "a.go"}},
		map[string]any{"name": "no_such_op"},
		map[string]any{"name": "file_read", "extra": true},
		map[string]any{"name": ""},
		map[string]any{"name": "file_read", "args": "not-an-object"},
		map[string]any{"name": "file_read", "args": map[string]any{"path": "b.go", "bogus": 1}},
		map[string]any{"name": "file_write", "args": map[string]any{"path": "c.go", "content": "nope"}},
		map[string]any{"name": "file_read", "args": map[string]any{"path": "d.go"}},
	}
	val, err := d.Call(ctx, "batch_read", map[string]any{"calls": calls})
	if err != nil {
		t.Fatalf("batch_read returned unexpected top-level error: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if resp.OK || !resp.PartialOK || resp.SucceededCount != 2 || resp.FailedCount != 6 || len(resp.Results) != 8 {
		t.Fatalf("unexpected batch_read summary: %+v", resp)
	}
	if !resp.Results[0].OK || !resp.Results[7].OK {
		t.Fatalf("expected valid slots 0 and 7 to succeed: %+v", resp.Results)
	}
	for _, idx := range []int{1, 2, 3, 4, 5, 6} {
		if resp.Results[idx].OK || resp.Results[idx].Error == "" {
			t.Fatalf("expected slot %d to fail with error, got %+v", idx, resp.Results[idx])
		}
	}
	if resp.Results[6].Name != "file_write" || !strings.Contains(resp.Results[6].Error, "read-only") {
		t.Fatalf("expected slot 6 read-only error, got %+v", resp.Results[6])
	}
	if executed.Load() != 2 {
		t.Fatalf("expected only 2 valid calls executed, got %d", executed.Load())
	}

	// batch with parallel=true behaves identically to batch_read for per-item validation.
	executed.Store(0)
	val, err = d.Call(ctx, "batch", map[string]any{
		"parallel": true,
		"calls": []any{
			map[string]any{"name": "file_write", "args": map[string]any{"path": "x", "content": "y"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "ok.go"}},
		},
	})
	if err != nil {
		t.Fatalf("parallel batch returned unexpected top-level error: %v", err)
	}
	resp = val.(dispatch.BatchResponse)
	if resp.OK || !resp.PartialOK || resp.SucceededCount != 1 || resp.FailedCount != 1 || !resp.Results[1].OK || resp.Results[0].OK {
		t.Fatalf("unexpected parallel batch response: %+v", resp)
	}

	// All-invalid batch_read sets OK=false, PartialOK=false, FailedCount=len, SucceededCount=0.
	val, err = d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_write", "args": map[string]any{"path": "x", "content": "y"}},
		},
	})
	if err != nil {
		t.Fatalf("all-invalid batch_read returned top-level error: %v", err)
	}
	resp = val.(dispatch.BatchResponse)
	if resp.OK || resp.PartialOK || resp.SucceededCount != 0 || resp.FailedCount != 1 {
		t.Fatalf("unexpected all-invalid batch_read summary: %+v", resp)
	}
}

func TestPathArgAliasesAndSchemaDefaults(t *testing.T) {
	ops := dispatch.HarnessCatalog(60)
	var lastArgs map[string]any
	backend := func(_ context.Context, _ string, args map[string]any) (any, error) {
		lastArgs = args
		return args, nil
	}
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil), map[string]dispatch.CallBackend{
		"compute": backend, "workflow": backend, "code": backend, "gitops": backend,
	}, nil, nil)

	// 1. Path-arg aliases normalize path -> canonical key across all 4 operations.
	for _, tc := range []struct {
		op        string
		canonical string
		baseArgs  map[string]any
	}{
		{"git_ops", "repo_path", map[string]any{"action": "status"}},
		{"test_run", "repo_path", map[string]any{}},
		{"shell_exec", "cwd", map[string]any{"command": "pwd"}},
		{"code_run", "cwd", map[string]any{"code": "print(1)"}},
		{"project_manage", "root_path", map[string]any{"action": "upsert", "name": "demo"}},
	} {
		t.Run(tc.op, func(t *testing.T) {
			withPath := make(map[string]any, len(tc.baseArgs)+1)
			for k, v := range tc.baseArgs {
				withPath[k] = v
			}
			withPath["path"] = "/tmp/demo"
			call, err := d.Prepare(tc.op, withPath)
			if err != nil {
				t.Fatalf("Prepare(%s) with path alias failed: %v", tc.op, err)
			}
			if call.Args[tc.canonical] != "/tmp/demo" {
				t.Fatalf("%s: expected %s=/tmp/demo, got %+v", tc.op, tc.canonical, call.Args)
			}
			if _, hasPath := call.Args["path"]; hasPath {
				t.Fatalf("%s: alias key path should not remain in bound args: %+v", tc.op, call.Args)
			}

			// Conflict when both canonical and path are supplied.
			withBoth := make(map[string]any, len(withPath)+1)
			for k, v := range withPath {
				withBoth[k] = v
			}
			withBoth[tc.canonical] = "/tmp/other"
			if _, err := d.Prepare(tc.op, withBoth); err == nil || !strings.Contains(err.Error(), "supply only one") {
				t.Fatalf("%s: expected conflict error when both %s and path provided, got %v", tc.op, tc.canonical, err)
			}

			// Arbitrary unknown args still rejected.
			withUnknown := make(map[string]any, len(withPath)+1)
			for k, v := range withPath {
				withUnknown[k] = v
			}
			withUnknown["bogus_flag"] = true
			if _, err := d.Prepare(tc.op, withUnknown); err == nil || !strings.Contains(err.Error(), "unknown argument") {
				t.Fatalf("%s: expected unknown argument rejection, got %v", tc.op, err)
			}
		})
	}

	// Published code_run direct Call also normalizes path -> cwd.
	lastArgs = nil
	if _, err := d.Call(context.Background(), "code_run", map[string]any{"code": "print(1)", "path": "/tmp/code"}); err != nil {
		t.Fatalf("published code_run with path alias failed: %v", err)
	}
	if lastArgs["cwd"] != "/tmp/code" {
		t.Fatalf("published code_run did not normalize path -> cwd: %+v", lastArgs)
	}

	// 2. MaxParallelReads bumped to 8.
	if dispatch.MaxParallelReads != 8 {
		t.Fatalf("MaxParallelReads = %d, want 8", dispatch.MaxParallelReads)
	}

	// 3. file_read max_lines schema default is 400; omitted when end_line is provided.
	fileReadOp, ok := d.CatalogOperation("file_read")
	if !ok {
		t.Fatal("file_read missing from catalog")
	}
	var frSchema map[string]any
	if err := json.Unmarshal(fileReadOp.Schema(), &frSchema); err != nil {
		t.Fatal(err)
	}
	frProps := frSchema["properties"].(map[string]any)
	maxLinesProp := frProps["max_lines"].(map[string]any)
	if maxLinesProp["default"] != float64(400) {
		t.Fatalf("file_read max_lines schema default = %v, want 400", maxLinesProp["default"])
	}
	boundDefault, err := d.Prepare("file_read", map[string]any{"path": "a.go"})
	if err != nil || boundDefault.Args["max_lines"] != 400 {
		t.Fatalf("file_read default max_lines = %v (err=%v), want 400", boundDefault.Args["max_lines"], err)
	}
	boundEndLine, err := d.Prepare("file_read", map[string]any{"path": "a.go", "start_line": 1, "end_line": 500})
	if err != nil {
		t.Fatalf("file_read with end_line failed: %v", err)
	}
	if _, present := boundEndLine.Args["max_lines"]; present {
		t.Fatalf("file_read with end_line should not inject default max_lines, got %+v", boundEndLine.Args)
	}

	// 4. file_tree schema includes include_ignored boolean defaulting to false.
	fileTreeOp, ok := d.CatalogOperation("file_tree")
	if !ok {
		t.Fatal("file_tree missing from catalog")
	}
	var ftSchema map[string]any
	if err := json.Unmarshal(fileTreeOp.Schema(), &ftSchema); err != nil {
		t.Fatal(err)
	}
	ftProps := ftSchema["properties"].(map[string]any)
	incProp, ok := ftProps["include_ignored"].(map[string]any)
	if !ok || incProp["type"] != "boolean" || incProp["default"] != false {
		t.Fatalf("file_tree include_ignored schema = %+v, want boolean default false", incProp)
	}
	boundTree, err := d.Prepare("file_tree", map[string]any{"include_ignored": true})
	if err != nil || boundTree.Args["include_ignored"] != true {
		t.Fatalf("file_tree include_ignored bind failed: %+v, err=%v", boundTree.Args, err)
	}
}
