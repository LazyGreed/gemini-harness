package harness_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestRuntimeSchemaDiscovery(t *testing.T) {
	compactCfg := config.Default()
	compactCfg.ExecutionMode = config.ModeHost
	compactCfg.DisableDesktop = false
	compact := runtimeFixture(t, compactCfg)
	enabled := true
	legacyConfig := config.Default()
	legacyConfig.ExecutionMode = config.ModeHost
	legacyConfig.DisableDesktop = false
	legacyConfig.ToolMode = "legacy"
	legacyConfig.EnableWorkflowV2 = &enabled
	legacy := runtimeFixture(t, legacyConfig)
	antigravityConfig := config.Default()
	antigravityConfig.ToolMode = "antigravity"
	antigravity := runtimeFixture(t, antigravityConfig)
	compactTools, directTools := listedSchemas(t, compact), listedSchemas(t, legacy)
	if tools := listedSchemas(t, antigravity); len(tools) != 7 || tools["read_file"] == nil || tools["code_run"] == nil {
		t.Fatalf("unexpected Antigravity catalog: %v", slices.Sorted(maps.Keys(tools)))
	}
	for _, app := range []*harness.Application{compact, legacy, antigravity} {
		if _, internal := app.Dispatch().CatalogOperation("code_run"); internal {
			t.Fatal("code_run was duplicated in the operation catalog")
		}
	}
	if len(compactTools) != 6 || compactTools["code_run"] == nil || directTools["code_run"] == nil || directTools["cua_page"] != nil || directTools["cua_browser_download"] != nil || directTools["cua_browser_set_input_files"] != nil {
		t.Fatalf("unexpected catalog surfaces: compact %v, cua_page advertised %t", slices.Sorted(maps.Keys(compactTools)), directTools["cua_page"] != nil)
	}
	for _, name := range []string{"inspect", "act", "batch", "batch_read"} {
		schema := decodeTestSchema(t, compactTools[name])
		properties := schema["properties"].(map[string]any)
		if schema["additionalProperties"] != false || properties["args_json"] != nil || properties["calls_json"] != nil {
			t.Fatalf("unexpected public %s schema: %v", name, schema)
		}
		if name == "inspect" || name == "act" {
			if properties["args"].(map[string]any)["type"] != "object" {
				t.Fatalf("%s did not advertise args as an object", name)
			}
		} else {
			calls := properties["calls"].(map[string]any)
			item := calls["items"].(map[string]any)
			if calls["type"] != "array" || calls["minItems"] != float64(1) || calls["maxItems"] != float64(16) ||
				item["additionalProperties"] != false || !reflect.DeepEqual(item["required"], []any{"name"}) ||
				item["properties"].(map[string]any)["args"].(map[string]any)["type"] != "object" {
				t.Fatalf("unexpected batch calls schema: %v", calls)
			}
		}
	}
	var brief, full struct{ Operations []dispatch.Operation }
	schemaCall(t, compact, "describe", map[string]any{}, &brief)
	schemaCall(t, compact, "describe", map[string]any{"include_schemas": true}, &full)
	if len(full.Operations) == 0 || len(full.Operations) != len(brief.Operations) {
		t.Fatal("describe catalog changed when schemas were requested")
	}
	for i, op := range full.Operations {
		if op.Name == "code_run" || op.Name == "cua_page" || op.Arguments != nil || brief.Operations[i].Arguments != nil || brief.Operations[i].InputSchema != nil {
			t.Fatalf("invalid concise description for %s: %+v", op.Name, brief.Operations[i])
		}
		if string(op.InputSchema) != string(directTools[op.Name]) {
			t.Fatalf("%s describe and tools/list disagree", op.Name)
		}
		if len(op.Actions) != 0 && op.Name != "task_manage" {
			schema := decodeTestSchema(t, op.InputSchema)
			action := schema["properties"].(map[string]any)["action"].(map[string]any)
			want := slices.Sorted(maps.Keys(op.Actions))
			got := action["enum"].([]any)
			if len(want) != len(got) {
				t.Fatalf("%s action schema did not match catalog: %v", op.Name, action)
			}
			for j, value := range want {
				if value != got[j] {
					t.Fatalf("%s action enum %v, want %v", op.Name, got, want)
				}
			}
		}
	}
	for _, name := range []string{"task_manage", "cua_click", "cua_page", "code_run", "cua_get_browser_state", "describe"} {
		var item map[string]json.RawMessage
		schemaCall(t, compact, "describe", map[string]any{"name": name}, &item)
		if string(item["name"]) != `"`+name+`"` || item["input_schema"] == nil || item["arguments"] != nil ||
			(directTools[name] != nil && string(item["input_schema"]) != string(directTools[name])) {
			t.Fatalf("invalid named schema for %s: %v", name, item)
		}
	}
	for _, name := range []string{"cua_hotkey", "cua_list_apps"} {
		var op dispatch.Operation
		schemaCall(t, compact, "describe", map[string]any{"name": name}, &op)
		if !strings.HasSuffix(op.Description, ".") {
			t.Errorf("truncated %s description: %q", name, op.Description)
		}
	}
	verify := decodeTestSchema(t, directTools["v2_verify_stream"])["properties"].(map[string]any)
	checks := verify["check_commands"].(map[string]any)
	if verify["check_commands_json"] != nil || checks["items"].(map[string]any)["type"] != "string" {
		t.Fatalf("unexpected check_commands schema: %v", verify)
	}
}

func TestRuntimeWorkflowArgumentMetadata(t *testing.T) {
	catalog := make(map[string]dispatch.Operation)
	for _, op := range dispatch.HarnessCatalog(60) {
		catalog[op.Name] = op
	}
	for _, test := range []struct {
		name, field, action string
		want                []string
		blank               bool
	}{
		{"v2_record_verdict", "verdict", "", []string{"PASS", "FAIL", "NOT RUN", "BLOCKED"}, false},
		{"v2_record_verdict", "reviewer_kind", "", []string{"self_review", "mechanical_only"}, true},
		{"worktree_manage", "kind", "create", []string{"stream", "integration", "review"}, true},
		{"recovery_ledger", "kind", "begin", []string{"edit", "recheck"}, false},
		{"recovery_ledger", "result", "finish", []string{"pass", "fail", "abandoned"}, false},
		{"v2_stream_plan", "status", "define_stream", []string{"planned"}, true},
	} {
		op := catalog[test.name]
		schema := decodeTestSchema(t, op.Schema())
		field := schema["properties"].(map[string]any)[test.field].(map[string]any)
		if test.action != "" {
			if field["enum"] != nil || field["type"] != "string" {
				t.Fatalf("%s.%s must allow unused strings: %v", test.name, test.field, field)
			}
			field = nil
			for _, raw := range schema["allOf"].([]any) {
				constraint := raw.(map[string]any)
				condition := constraint["if"].(map[string]any)
				if test.name == "worktree_manage" {
					alternatives := condition["anyOf"].([]any)
					derived := alternatives[1].(map[string]any)
					if !reflect.DeepEqual(derived, map[string]any{
						"required": []any{"action"}, "properties": map[string]any{
							"action": map[string]any{"enum": []any{"verify", "remove"}},
							"path":   map[string]any{"const": ""},
						},
					}) {
						t.Fatalf("unexpected derived worktree condition: %v", derived)
					}
					condition = alternatives[0].(map[string]any)
				}
				action := condition["properties"].(map[string]any)["action"].(map[string]any)
				if action["const"] == test.action && reflect.DeepEqual(condition["required"], []any{"action"}) {
					field, _ = constraint["then"].(map[string]any)["properties"].(map[string]any)[test.field].(map[string]any)
					break
				}
			}
		}
		want := make([]any, 0, len(test.want)+1)
		for _, value := range test.want {
			want = append(want, value)
		}
		if test.blank {
			want = append(want, "")
		}
		summary := op.DescriptionSummary(false).Arguments[test.field]
		if !reflect.DeepEqual(field["enum"], want) || !slices.Equal(summary.Enum, test.want) || (test.blank && !strings.Contains(summary.Description, "empty string")) {
			t.Fatalf("unexpected vocabulary for %s.%s: %v", test.name, test.field, field)
		}
	}
	for name, fields := range map[string][]string{
		"shell_exec": {"credential_profile"}, "job_start": {"credential_profile", "env_profile"}, "recovery_ledger": {"scope"},
	} {
		op := catalog[name]
		properties := decodeTestSchema(t, op.Schema())["properties"].(map[string]any)
		for _, field := range fields {
			schema := properties[field].(map[string]any)
			arg := op.DescriptionSummary(false).Arguments[field]
			if schema["enum"] != nil || len(arg.Enum) != 0 || schema["description"] != arg.Description || arg.Description == "" {
				t.Fatalf("unexpected discovery for %s.%s: %v", name, field, schema)
			}
		}
	}
	for _, test := range []struct {
		name, field string
		args        map[string]any
		want        string
	}{
		{"v2_record_verdict", "reviewer_kind", map[string]any{"task_id": "task", "stream_id": "app", "verdict": "NOT RUN", "reviewer_kind": ""}, "self_review"},
		{"v2_record_verdict", "reviewer_kind", map[string]any{"task_id": "task", "stream_id": "app", "verdict": "PASS", "reviewer_kind": "external_human"}, ""},
		{"worktree_manage", "kind", map[string]any{"action": "create", "kind": ""}, "stream"},
		{"worktree_manage", "kind", map[string]any{"action": "create", "kind": "unknown"}, ""},
		{"worktree_manage", "kind", map[string]any{"kind": "unused"}, "unused"},
		{"worktree_manage", "kind", map[string]any{"action": "verify", "kind": "unknown"}, ""},
		{"worktree_manage", "kind", map[string]any{"action": "remove", "kind": "unknown", "path": ""}, ""},
		{"worktree_manage", "kind", map[string]any{"action": "remove", "kind": "", "path": ""}, "stream"},
		{"worktree_manage", "kind", map[string]any{"action": "verify", "kind": "unused", "path": "checkout"}, "unused"},
		{"recovery_ledger", "kind", map[string]any{"task_id": "task", "action": "begin", "kind": "unknown"}, ""},
		{"recovery_ledger", "kind", map[string]any{"task_id": "task", "kind": "unused"}, "unused"},
		{"recovery_ledger", "result", map[string]any{"task_id": "task", "action": "finish", "result": "unknown"}, ""},
		{"recovery_ledger", "result", map[string]any{"task_id": "task", "action": "status", "result": "unused"}, "unused"},
		{"v2_stream_plan", "status", map[string]any{"action": "define_stream"}, "planned"},
		{"v2_stream_plan", "status", map[string]any{"action": "define_stream", "status": ""}, "planned"},
		{"v2_stream_plan", "status", map[string]any{"action": "define_stream", "status": "running"}, ""},
		{"v2_stream_plan", "status", map[string]any{"action": "list", "status": "unused"}, "unused"},
	} {
		bound, _, err := catalog[test.name].Bind(test.args)
		if (test.want == "" && (err == nil || !strings.Contains(err.Error(), test.field))) ||
			(test.want != "" && (err != nil || bound[test.field] != test.want)) {
			t.Fatalf("unexpected %s binding for %v: %v, %v", test.name, test.args, bound, err)
		}
	}
}

func TestRuntimeTaskActionSchemas(t *testing.T) {
	var op dispatch.Operation
	for _, candidate := range dispatch.HarnessCatalog(60) {
		if candidate.Name == "task_manage" {
			op = candidate
			break
		}
	}
	schema := decodeTestSchema(t, op.Schema())
	defs := schema["$defs"].(map[string]any)
	if schema["properties"] != nil || defs["state_json"] != nil || defs["state"].(map[string]any)["type"] != "object" || defs["timeout_sec"].(map[string]any)["type"] != "integer" {
		t.Fatalf("unusable task definitions: %v", schema)
	}
	want := map[string][]any{
		"list": nil, "get": {"action", "task_id"}, "list_checkpoints": {"action", "task_id"},
		"create": {"action", "title"}, "update": {"action", "task_id"}, "checkpoint": {"action", "task_id", "label"},
		"schedule": {"action", "task_id", "stream_id", "expected_ref", "command"}, "handoff": {"action", "task_id", "stream_id", "expected_ref"},
		"poll": {"action"}, "session": {"action", "session_id"}, "cancel": {"action", "session_id"},
		"complete_handoff": {"action", "session_id", "result", "summary"},
	}
	for _, item := range schema["oneOf"].([]any) {
		branch := item.(map[string]any)
		properties := branch["properties"].(map[string]any)
		action := properties["action"].(map[string]any)["const"].(string)
		required, _ := branch["required"].([]any)
		if fields, exists := want[action]; !exists || !slices.Equal(required, fields) || branch["additionalProperties"] != false {
			t.Fatalf("unexpected %s branch: %v", action, branch)
		}
		delete(want, action)
		for name, field := range properties {
			if name != "action" && (defs[name] == nil || field.(map[string]any)["$ref"] != "#/$defs/"+name) {
				t.Fatalf("%s.%s is missing its shared definition", action, name)
			}
		}
		if action == "list" && (len(properties) != 3 || properties["action"].(map[string]any)["default"] != "list" || properties["project_id"] == nil || properties["status"] == nil) {
			t.Fatalf("unexpected list filters: %v", properties)
		}
		if action == "complete_handoff" && !reflect.DeepEqual(branch["then"].(map[string]any)["required"], []any{"expected_ref"}) {
			t.Fatalf("completed handoff lacks ref condition: %v", branch)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing task branches: %v", want)
	}
}

func TestRuntimeWorkflowNativeAndPackedArguments(t *testing.T) {
	for _, mode := range []string{"compact", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			enabled := true
			cfg := config.Default()
			cfg.ToolMode = mode
			cfg.EnableWorkflowV2 = &enabled
			app := runtimeFixture(t, cfg)
			call := func(name string, args map[string]any, out any) (string, bool) {
				t.Helper()
				if mode == "compact" {
					return schemaCall(t, app, "act", map[string]any{"name": name, "args": args}, out)
				}
				return schemaCall(t, app, name, args, out)
			}
			var result map[string]any
			call("task_manage", map[string]any{"action": "create", "task_id": "fixture", "title": "Fixture", "state": map[string]any{"count": 3}}, &result)
			if got := result["task"].(map[string]any)["metadata"].(map[string]any)["count"]; got != float64(3) {
				t.Fatalf("native task state was lost: %v", result)
			}
			result = nil
			call("task_manage", map[string]any{"action": "checkpoint", "task_id": "fixture", "label": "Checkpoint", "state_json": `{"legacy":true}`}, &result)
			if got := result["checkpoint"].(map[string]any)["state"].(map[string]any)["legacy"]; got != true {
				t.Fatalf("legacy checkpoint state was lost: %v", result)
			}
			call("task_manage", map[string]any{"action": "update", "task_id": "fixture", "label": "Unused", "title": "Updated"}, &result)
			if mode == "compact" {
				schemaCall(t, app, "act", map[string]any{"name": "task_manage", "args_json": `{"action":"update","task_id":"fixture","goal":null,"state_json":null}`}, &result)
				text, failed := schemaCall(t, app, "act", map[string]any{"name": "task_manage", "args_json": `{"action":"update","task_id":"fixture","state":null}`}, nil)
				if !failed || !strings.Contains(text, "state must be object") {
					t.Fatalf("native null state accepted: %s", text)
				}
			}
			for key, checks := range map[string]any{"check_commands": []string{"true"}, "check_commands_json": `["true"]`} {
				text, failed := call("v2_verify_integration", map[string]any{"task_id": "missing", "integration_ref": "fixture", key: checks}, nil)
				if !failed || !strings.Contains(text, "verification requires a registered task") {
					t.Fatalf("%s did not pass validation through to the workflow backend: %s", key, text)
				}
			}
		})
	}
}

func TestRuntimeRunStepsValidation(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = false
	cfg.ToolMode = "compact"
	app := runtimeFixture(t, cfg)
	calls := 0
	app.Dispatch().SetRoute("desktop", func(_ context.Context, name string, args map[string]any) (any, error) {
		calls++
		steps, _ := args["steps"].([]any)
		if name != "cua_run_steps" || len(steps) == 0 {
			t.Fatalf("unexpected desktop route %s %v", name, args)
		}
		return map[string]any{"steps": len(steps), "ok": true}, nil
	})
	call := func(args map[string]any) (string, bool) {
		t.Helper()
		return schemaCall(t, app, "act", map[string]any{"name": "cua_run_steps", "args": args}, nil)
	}
	batch := func(steps ...any) map[string]any { return map[string]any{"steps": steps} }
	click := map[string]any{"role": "button", "name": "Submit"}
	withObserve := func(args map[string]any, observe any) map[string]any { args["observe"] = observe; return args }
	valid := []map[string]any{
		withObserve(batch(map[string]any{"wait_for": map[string]any{"role": "button", "name": "Submit"}, "click": click}), map[string]any{}),
		withObserve(batch(map[string]any{"click": click, "expect": []any{map[string]any{"text": "Saved"}}}), map[string]any{"include_screenshot": true, "since": nil}),
		batch(map[string]any{"tool": "click", "args": map[string]any{"element_token": "s0000002a:11"}, "expect": map[string]any{"name": "Thanks"}}),
		withObserve(batch(map[string]any{"wait_for": map[string]any{"text": "Loading", "gone": true}}), true),
		withObserve(batch(map[string]any{"tool": "hotkey", "args": map[string]any{"keys": "Control+k"}}), map[string]any{"pid": 12, "window_id": 7}),
		batch(map[string]any{"double_click": map[string]any{"target": map[string]any{"kind": "window", "pid": 12, "window_id": 7}, "x": 1, "y": 2, "coordinate_frame": "desktop"}}),
	}
	valid[4]["delivery_mode"] = "foreground"
	for i, args := range valid {
		before := calls
		text, failed := call(args)
		if failed || calls != before+1 {
			t.Fatalf("valid run_steps %d refused before routing: %s", i, text)
		}
	}
	invalid := map[string]map[string]any{
		"unknown step field":    batch(map[string]any{"clik": map[string]any{"role": "button"}}),
		"unknown check field":   batch(map[string]any{"wait_for": map[string]any{"role": "button", "nmae": "x"}}),
		"empty expect":          batch(map[string]any{"click": click, "expect": []any{}}),
		"two actions":           batch(map[string]any{"click": click, "scroll": map[string]any{"direction": "down"}}),
		"args and flat fields":  batch(map[string]any{"tool": "click", "args": map[string]any{"role": "button"}, "role": "button"}),
		"drag selector":         batch(map[string]any{"drag": map[string]any{"role": "button", "from_x": 1, "from_y": 2, "to_x": 3, "to_y": 4}}),
		"negative window":       batch(map[string]any{"tool": "click", "args": map[string]any{"x": 1, "y": 2, "window_id": -1}}),
		"fractional window":     batch(map[string]any{"tool": "click", "args": map[string]any{"x": 1, "y": 2, "window_id": 1.5}}),
		"unlisted tool":         batch(map[string]any{"tool": "move_cursor", "args": map[string]any{}}),
		"double desktop target": batch(map[string]any{"double_click": map[string]any{"target": map[string]any{"kind": "desktop", "display_id": "primary"}, "x": 1, "y": 2}}),
		"wait and state field":  batch(map[string]any{"wait_for": map[string]any{"text": "x", "value": "y"}}),
	}
	invalid["string observe"] = withObserve(batch(map[string]any{"click": click}), "true")
	invalid["array observe"] = withObserve(batch(map[string]any{"click": click}), []any{})
	invalid["expect over four"] = batch(map[string]any{"click": click, "expect": []any{map[string]any{"text": "a"}, map[string]any{"text": "b"}, map[string]any{"text": "c"}, map[string]any{"text": "d"}, map[string]any{"text": "e"}}})
	runStepsOp, _ := app.Dispatch().CatalogOperation("cua_run_steps")
	schema := decodeTestSchema(t, runStepsOp.InputSchema)
	defs := schema["$defs"].(map[string]any)
	observe := schema["properties"].(map[string]any)["observe"].(map[string]any)
	if !reflect.DeepEqual(observe["anyOf"], []any{map[string]any{"type": "boolean", "const": true}, map[string]any{"$ref": "#/$defs/observation"}}) {
		t.Fatalf("unexpected observe schema: %v", observe)
	}
	for _, action := range []string{"double_click", "right_click"} {
		target := defs[action].(map[string]any)["properties"].(map[string]any)["target"].(map[string]any)
		if target["oneOf"] != nil || target["type"] != "object" || target["additionalProperties"] != false {
			t.Fatalf("unexpected %s target: %v", action, target)
		}
	}
	for name, args := range invalid {
		before := calls
		text, failed := call(args)
		if !failed || calls != before || !strings.Contains(strings.ToLower(text), "run_steps") {
			t.Fatalf("%s not refused before routing: %s", name, text)
		}
	}
}

func TestRuntimeProjectDelete(t *testing.T) {
	app := runtimeFixture(t, config.Default())
	folder := filepath.Join(app.Config().WorkspaceRoot, "fixture")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	project := func(route string, args map[string]any, wantError string) {
		t.Helper()
		text, failed := schemaCall(t, app, route, map[string]any{"name": "project_manage", "args": args}, nil)
		if failed != (wantError != "") || (failed && !strings.Contains(text, wantError)) {
			t.Fatalf("project arguments %v returned %s", args, text)
		}
	}
	project("act", map[string]any{"action": "upsert", "project_id": "fixture", "name": "Fixture", "root_path": "fixture"}, "")
	project("act", map[string]any{"action": "delete"}, "project_id required")
	project("inspect", map[string]any{"action": "delete", "project_id": "fixture"}, "must be called through act")
	project("act", map[string]any{"action": "delete", "project_id": "fixture"}, "")
	project("act", map[string]any{"action": "delete", "project_id": "fixture"}, "unknown project")
	project("inspect", map[string]any{"action": "get", "project_id": "fixture"}, "unknown project")
	if _, err := os.Stat(folder); err != nil {
		t.Fatal(err)
	}
}

func TestErrorHintsAndCatalog(t *testing.T) {
	app := runtimeFixture(t, config.Default())

	jobStop, ok := app.Dispatch().CatalogOperation("job_stop")
	if !ok {
		t.Fatal("job_stop is not registered in catalog")
	}
	if jobStop.ReadOnly || !jobStop.Arguments["job_id"].Required || jobStop.Backend() != "jobs" {
		t.Fatalf("unexpected job_stop registration: %+v", jobStop)
	}
	fileRead, _ := app.Dispatch().CatalogOperation("file_read")
	if _, ok := fileRead.Arguments["end_line"]; !ok {
		t.Fatal("file_read missing end_line argument")
	}
	jobInspect, _ := app.Dispatch().CatalogOperation("job_inspect")
	if _, ok := jobInspect.Arguments["include_command"]; !ok {
		t.Fatal("job_inspect missing include_command argument")
	}
	jobStart, _ := app.Dispatch().CatalogOperation("job_start")
	if _, ok := jobStart.Arguments["cancel_active"]; !ok {
		t.Fatal("job_start missing cancel_active argument")
	}
	if _, ok := jobStart.Arguments["allow_gpu"]; !ok {
		t.Fatal("job_start missing allow_gpu argument")
	}

	_, err := app.Dispatch().Prepare("file_read", map[string]any{"path": "a.txt", "bogus": 1})
	if err == nil || !strings.Contains(err.Error(), `unknown argument "bogus"`) || !strings.Contains(err.Error(), "(valid: end_line, max_entries, max_lines, path, project_id, start_line)") {
		t.Fatalf("expected valid args hint for file_read, got: %v", err)
	}
	_, err = app.Dispatch().Prepare("gpu_status", map[string]any{"bogus": 1})
	if err == nil || !strings.Contains(err.Error(), `unknown argument "bogus" (takes no arguments)`) {
		t.Fatalf("expected takes-no-arguments hint for gpu_status, got: %v", err)
	}

	_, err = app.Dispatch().Prepare("job_cancel", nil)
	if err == nil || !strings.Contains(err.Error(), `unknown operation "job_cancel"`) || !strings.Contains(err.Error(), "(did you mean:") || !strings.Contains(err.Error(), "job_control") {
		t.Fatalf("expected did-you-mean hint from Prepare, got: %v", err)
	}
	_, err = app.Dispatch().Call(context.Background(), "describe", map[string]any{"name": "job_cancel"})
	if err == nil || !strings.Contains(err.Error(), `unknown operation "job_cancel"`) || !strings.Contains(err.Error(), "(did you mean:") {
		t.Fatalf("expected did-you-mean hint from describe, got: %v", err)
	}
}
