package main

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
)

func listedSchemas(t *testing.T, app *application) map[string]json.RawMessage {
	t.Helper()
	var listing struct {
		Tools []struct {
			Name         string
			InputSchema  json.RawMessage
			OutputSchema json.RawMessage
			Annotations  map[string]any
			Title        json.RawMessage
		}
	}
	appRPC(t, app, "tools/list", map[string]any{}, &listing)
	schemas := make(map[string]json.RawMessage, len(listing.Tools))
	for _, tool := range listing.Tools {
		if _, exists := schemas[tool.Name]; exists {
			t.Fatalf("duplicate tool %s", tool.Name)
		}
		if _, exists := tool.Annotations["title"]; exists || tool.Title != nil {
			t.Fatalf("unexpected title for %s", tool.Name)
		}
		if app.currentConfig().StructuredOutput {
			output := decodeTestSchema(t, tool.OutputSchema)
			if output["type"] != "object" {
				t.Fatalf("tool %s does not advertise an object output: %v", tool.Name, output)
			}
			if tool.Name == "describe" {
				named := output["anyOf"].([]any)[2].(map[string]any)
				required := named["required"].([]any)
				if !slices.Contains(required, "input_schema") || slices.Contains(required, "arguments") ||
					!reflect.DeepEqual(named["not"], map[string]any{"required": []any{"arguments"}}) {
					t.Fatalf("unexpected named describe output variant: %v", named)
				}
			}
		} else if len(tool.OutputSchema) != 0 {
			t.Fatalf("tool %s unexpectedly advertised outputSchema when structured_output=false: %s", tool.Name, tool.OutputSchema)
		}
		schemas[tool.Name] = tool.InputSchema
	}
	return schemas
}

func schemaCall(t *testing.T, app *application, name string, args map[string]any, out any) (string, bool) {
	t.Helper()
	var response struct {
		Content           []struct{ Text string }
		StructuredContent json.RawMessage
		IsError           bool
	}
	appRPC(t, app, "tools/call", map[string]any{"name": name, "arguments": args}, &response)
	if len(response.Content) != 1 {
		t.Fatalf("%s response had %d content blocks", name, len(response.Content))
	}
	text := response.Content[0].Text
	if app.currentConfig().StructuredOutput {
		if string(response.StructuredContent) != text {
			t.Fatalf("%s structured content %s differs from JSON text %s", name, response.StructuredContent, text)
		}
	} else if len(response.StructuredContent) != 0 {
		t.Fatalf("%s unexpectedly returned structuredContent when structured_output=false: %s", name, response.StructuredContent)
	}
	if out != nil && (response.IsError || json.Unmarshal([]byte(text), out) != nil) {
		t.Fatalf("unexpected %s response: %s", name, text)
	}
	return text, response.IsError
}

func TestRuntimeSchemaDiscovery(t *testing.T) {
	compact := runtimeFixture(t, defaultConfig())
	enabled := true
	legacyConfig := defaultConfig()
	legacyConfig.ToolMode = "legacy"
	legacyConfig.EnableWorkflowV2 = &enabled
	legacy := runtimeFixture(t, legacyConfig)
	antigravityConfig := defaultConfig()
	antigravityConfig.ToolMode = "antigravity"
	antigravity := runtimeFixture(t, antigravityConfig)
	compactTools, directTools := listedSchemas(t, compact), listedSchemas(t, legacy)
	if tools := listedSchemas(t, antigravity); len(tools) != 7 || tools["read_file"] == nil || tools["code_run"] == nil {
		t.Fatalf("unexpected Antigravity catalog: %v", slices.Sorted(maps.Keys(tools)))
	}
	for _, app := range []*application{compact, legacy, antigravity} {
		if _, internal := app.dispatch.catalog["code_run"]; internal {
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
	var brief, full struct{ Operations []operation }
	schemaCall(t, compact, "describe", map[string]any{}, &brief)
	schemaCall(t, compact, "describe", map[string]any{"include_schemas": true}, &full)
	if len(full.Operations) == 0 || len(full.Operations) != len(brief.Operations) {
		t.Fatal("describe catalog changed when schemas were requested")
	}
	for i, op := range full.Operations {
		if op.Name == "code_run" || op.Name == "cua_page" || op.Arguments != nil || brief.Operations[i].Arguments == nil || brief.Operations[i].InputSchema != nil {
			t.Fatalf("invalid compact description for %s: %+v", op.Name, brief.Operations[i])
		}
		if string(op.InputSchema) != string(directTools[op.Name]) {
			t.Fatalf("%s describe and tools/list disagree", op.Name)
		}
		if len(op.Actions) != 0 && op.Name != "task_manage" {
			schema := decodeTestSchema(t, op.InputSchema)
			action := schema["properties"].(map[string]any)["action"].(map[string]any)
			want := slices.Sorted(maps.Keys(op.Actions))
			got := action["enum"].([]any)
			if len(want) != len(got) || action["default"] != brief.Operations[i].Arguments["action"].Default {
				t.Fatalf("%s action schema did not match catalog: %v", op.Name, action)
			}
			for i, value := range want {
				if value != got[i] {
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
		var op operation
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
	catalog := make(map[string]operation)
	for _, op := range harnessCatalog(60) {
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
		schema := decodeTestSchema(t, op.schema())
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
		summary := op.description(false).Arguments[test.field]
		if !reflect.DeepEqual(field["enum"], want) || !slices.Equal(summary.Enum, test.want) || (test.blank && !strings.Contains(summary.Description, "empty string")) {
			t.Fatalf("unexpected vocabulary for %s.%s: %v", test.name, test.field, field)
		}
	}
	for name, fields := range map[string][]string{
		"shell_exec": {"credential_profile"}, "job_start": {"credential_profile", "env_profile"}, "recovery_ledger": {"scope"},
	} {
		op := catalog[name]
		properties := decodeTestSchema(t, op.schema())["properties"].(map[string]any)
		for _, field := range fields {
			schema := properties[field].(map[string]any)
			arg := op.description(false).Arguments[field]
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
		bound, _, err := catalog[test.name].bind(test.args)
		if (test.want == "" && (err == nil || !strings.Contains(err.Error(), test.field))) ||
			(test.want != "" && (err != nil || bound[test.field] != test.want)) {
			t.Fatalf("unexpected %s binding for %v: %v, %v", test.name, test.args, bound, err)
		}
	}
}

func decodeTestSchema(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestRuntimeTaskActionSchemas(t *testing.T) {
	op := operation{}
	for _, candidate := range harnessCatalog(60) {
		if candidate.Name == "task_manage" {
			op = candidate
			break
		}
	}
	schema := decodeTestSchema(t, op.schema())
	defs := schema["$defs"].(map[string]any)
	if schema["properties"] != nil || defs["state_json"] != nil || defs["state"].(map[string]any)["type"] != "object" || defs["timeout_sec"].(map[string]any)["type"] != "integer" {
		t.Fatalf("unusable task definitions: %v", schema)
	}
	want := map[string][]any{
		"list": nil, "get": {"action", "task_id"}, "list_checkpoints": {"action", "task_id"},
		"create": {"action", "title"}, "update": {"action", "task_id"}, "checkpoint": {"action", "task_id", "label"},
		"schedule": {"action", "task_id", "stream_id", "expected_ref", "command"}, "handoff": {"action", "task_id", "stream_id", "expected_ref", "handoff"},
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

func TestRuntimeDesktopSelectorSchemas(t *testing.T) {
	cfg := defaultConfig()
	cfg.ToolMode = "legacy"
	listing := listedSchemas(t, runtimeFixture(t, cfg))
	window := map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"kind", "pid", "window_id"},
		"properties": map[string]any{
			"kind":      map[string]any{"type": "string", "const": "window"},
			"pid":       map[string]any{"type": "integer", "minimum": float64(1), "maximum": float64(2147483647)},
			"window_id": map[string]any{"type": "integer", "minimum": float64(1)},
		},
	}
	desktop := map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"kind", "display_id"},
		"properties": map[string]any{
			"kind":       map[string]any{"type": "string", "const": "desktop"},
			"display_id": map[string]any{"type": "string", "minLength": float64(1)},
		},
	}
	for _, test := range []struct {
		name          string
		windowOnly    bool
		required      []any
		tokenFallback []any
	}{
		{"cua_click", false, nil, []any{"target", "x", "y"}},
		{"cua_double_click", true, nil, []any{"target", "x", "y"}},
		{"cua_right_click", true, nil, []any{"target", "x", "y"}},
		{"cua_drag", false, []any{"from_x", "from_y", "to_x", "to_y", "target"}, nil},
		{"cua_hotkey", false, []any{"keys"}, []any{"target"}},
		{"cua_press_key", false, []any{"key"}, []any{"target"}},
		{"cua_scroll", false, []any{"direction"}, []any{"target"}},
		{"cua_type_text", false, []any{"text"}, []any{"target"}},
		{"cua_set_value", true, []any{"value", "element_token"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema := decodeTestSchema(t, listing[test.name])
			props := schema["properties"].(map[string]any)
			want := window
			if !test.windowOnly {
				want = map[string]any{"type": "object", "oneOf": []any{window, desktop}}
			}
			if !reflect.DeepEqual(props["target"], want) || schema["additionalProperties"] != false || props["session_id"] == nil {
				t.Fatalf("invalid target or session discovery: %v", schema)
			}
			for _, key := range []string{"pid", "window_id", "scope", "session"} {
				if props[key] != nil {
					t.Errorf("public selector exposes legacy field %s", key)
				}
			}
			required, _ := schema["required"].([]any)
			if !slices.Equal(required, test.required) {
				t.Errorf("required fields %v, want %v", required, test.required)
			}
			if test.tokenFallback != nil {
				want := []any{map[string]any{"required": []any{"element_token"}}, map[string]any{"required": test.tokenFallback}}
				if !reflect.DeepEqual(schema["anyOf"], want) || props["element_token"].(map[string]any)["pattern"] == nil {
					t.Errorf("missing token or target condition: %v", schema)
				}
			}
			if len(test.tokenFallback) == 3 && !reflect.DeepEqual(schema["dependentRequired"], map[string]any{"x": []any{"y"}, "y": []any{"x"}}) {
				t.Errorf("click coordinates lack paired dependency: %v", schema)
			}
		})
	}
}

func TestRuntimeDesktopCompatibility(t *testing.T) {
	for _, mode := range []string{"compact", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.ToolMode = mode
			app := runtimeFixture(t, cfg)
			app.dispatch.routes["desktop"] = func(_ context.Context, name string, args map[string]any) (any, error) {
				return map[string]any{"name": name, "args": args}, nil
			}
			call := func(route, operation string, args map[string]any) map[string]any {
				t.Helper()
				var response struct {
					Name string
					Args map[string]any
				}
				if mode == "compact" {
					schemaCall(t, app, route, map[string]any{"name": operation, "args": args}, &response)
				} else {
					schemaCall(t, app, operation, args, &response)
				}
				if response.Name != operation {
					t.Fatalf("forwarded to %s instead of %s", response.Name, operation)
				}
				return response.Args
			}
			page := call("inspect", "cua_page", map[string]any{"action": "get_text", "session": "old"})
			if page["session"] != "old" || page["action"] != "get_text" {
				t.Fatalf("old browser page route changed: %v", page)
			}
			click := call("act", "cua_click", map[string]any{"target": map[string]any{"kind": "window", "pid": 12, "window_id": 7}, "x": 5, "y": 10, "session_id": "new"})
			if click["session"] != "new" || click["session_id"] != nil || click["target"].(map[string]any)["window_id"] != float64(7) {
				t.Fatalf("nested selector or session changed before desktop routing: %v", click)
			}
			click = call("act", "cua_click", map[string]any{"pid": 12, "window_id": 7, "x": 5, "y": 10, "session": "old"})
			if click["session"] != "old" || click["pid"] != float64(12) || click["window_id"] != float64(7) || click["target"] != nil {
				t.Fatalf("flat selectors changed before desktop routing: %v", click)
			}
			for _, test := range []struct{ input, clamped int }{{0, 1}, {2, 2}, {4, 3}} {
				click = call("act", "cua_click", map[string]any{
					"scope": "desktop", "x": 5, "y": 10, "count": test.input, "button": "LEFT", "delivery_mode": "FOREGROUND", "session": "old",
				})
				if click["count"] != float64(test.clamped) || click["session"] != "old" || click["scope"] != "desktop" {
					t.Fatalf("historical click behavior changed: %v", click)
				}
			}
			for _, sessionKey := range []string{"session_id", "session"} {
				pointer := call("act", "cua_browser_pointer", map[string]any{"target_id": "browser", "tab_id": "tab", "action": "hover", sessionKey: "required"})
				if pointer["session"] != "required" || pointer["session_id"] != nil {
					t.Fatalf("required session alias changed: %v", pointer)
				}
			}
			for _, test := range []struct {
				name string
				args map[string]any
			}{
				{"cua_double_click", map[string]any{"x": 5, "y": 10, "from_zoom": true, "cursor_id": "cursor", "coordinate_frame": "desktop"}},
				{"cua_right_click", map[string]any{"x": 5, "y": 10, "modifier": []any{"shift"}, "delivery_mode": "foreground"}},
				{"cua_set_value", map[string]any{"element_token": "s0000002a:11", "value": ""}},
			} {
				test.args["session"] = "old"
				test.args["pid"], test.args["window_id"] = 12, 7
				flat := call("act", test.name, test.args)
				delete(test.args, "pid")
				delete(test.args, "window_id")
				test.args["target"] = map[string]any{"kind": "window", "pid": 12, "window_id": 7}
				nested := call("act", test.name, test.args)
				if flat["pid"] != float64(12) || flat["window_id"] != float64(7) || nested["target"] != nil || !reflect.DeepEqual(flat, nested) {
					t.Fatalf("%s routed nested %v and flat %v", test.name, nested, flat)
				}
			}
			var op operation
			schemaCall(t, app, "describe", map[string]any{"name": "cua_browser_pointer"}, &op)
			if !slices.Contains(decodeTestSchema(t, op.InputSchema)["required"].([]any), "session_id") {
				t.Fatal("required desktop session_id disappeared from discovery")
			}
		})
	}
}

func TestRuntimeWorkflowNativeAndPackedArguments(t *testing.T) {
	for _, mode := range []string{"compact", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			enabled := true
			cfg := defaultConfig()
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
			// A label was historically ignored on update.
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
	cfg := defaultConfig()
	cfg.ToolMode = "compact"
	app := runtimeFixture(t, cfg)
	calls := 0
	app.dispatch.routes["desktop"] = func(_ context.Context, name string, args map[string]any) (any, error) {
		calls++
		steps, _ := args["steps"].([]any)
		if name != "cua_run_steps" || len(steps) == 0 {
			t.Fatalf("unexpected desktop route %s %v", name, args)
		}
		return map[string]any{"steps": len(steps), "ok": true}, nil
	}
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
	schema := decodeTestSchema(t, app.dispatch.catalog["cua_run_steps"].InputSchema)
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
	app := runtimeFixture(t, defaultConfig())
	folder := filepath.Join(app.cfg.WorkspaceRoot, "fixture")
	if err := os.Mkdir(folder, 0700); err != nil {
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

func TestV019ErrorHintsAndCatalog(t *testing.T) {
	app := runtimeFixture(t, defaultConfig())

	// 1. job_stop registered in catalog, plus v0.1.9 optional args on file_read, job_inspect, job_start
	jobStop, ok := app.dispatch.catalog["job_stop"]
	if !ok {
		t.Fatal("job_stop is not registered in catalog")
	}
	if jobStop.ReadOnly || !jobStop.Arguments["job_id"].Required || jobStop.backend != "jobs" {
		t.Fatalf("unexpected job_stop registration: %+v", jobStop)
	}
	if _, ok := app.dispatch.catalog["file_read"].Arguments["end_line"]; !ok {
		t.Fatal("file_read missing end_line argument")
	}
	if _, ok := app.dispatch.catalog["job_inspect"].Arguments["include_command"]; !ok {
		t.Fatal("job_inspect missing include_command argument")
	}
	jobStart := app.dispatch.catalog["job_start"]
	if _, ok := jobStart.Arguments["cancel_active"]; !ok {
		t.Fatal("job_start missing cancel_active argument")
	}
	if _, ok := jobStart.Arguments["allow_gpu"]; !ok {
		t.Fatal("job_start missing allow_gpu argument")
	}

	// 2. unknown argument error includes (valid: ...) and (takes no arguments)
	_, err := app.dispatch.prepare("file_read", map[string]any{"path": "a.txt", "bogus": 1})
	if err == nil || !strings.Contains(err.Error(), `unknown argument "bogus"`) || !strings.Contains(err.Error(), "(valid: end_line, max_lines, path, project_id, start_line)") {
		t.Fatalf("expected valid args hint for file_read, got: %v", err)
	}
	_, err = app.dispatch.prepare("gpu_status", map[string]any{"bogus": 1})
	if err == nil || !strings.Contains(err.Error(), `unknown argument "bogus" (takes no arguments)`) {
		t.Fatalf("expected takes-no-arguments hint for gpu_status, got: %v", err)
	}

	// 3. unknown operation error includes (did you mean: ...)
	_, err = app.dispatch.prepare("job_cancel", nil)
	if err == nil || !strings.Contains(err.Error(), `unknown operation "job_cancel"`) || !strings.Contains(err.Error(), "(did you mean:") || !strings.Contains(err.Error(), "job_stop") || !strings.Contains(err.Error(), "job_control") {
		t.Fatalf("expected did-you-mean hint from prepare, got: %v", err)
	}
	_, err = app.dispatch.call(context.Background(), "describe", map[string]any{"name": "job_cancel"})
	if err == nil || !strings.Contains(err.Error(), `unknown operation "job_cancel"`) || !strings.Contains(err.Error(), "(did you mean:") {
		t.Fatalf("expected did-you-mean hint from describe, got: %v", err)
	}
}
