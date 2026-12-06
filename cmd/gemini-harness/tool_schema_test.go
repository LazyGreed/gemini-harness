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
		}
	}
	appRPC(t, app, "tools/list", map[string]any{}, &listing)
	schemas := make(map[string]json.RawMessage, len(listing.Tools))
	for _, tool := range listing.Tools {
		if _, exists := schemas[tool.Name]; exists {
			t.Fatalf("duplicate tool %s", tool.Name)
		}
		if _, exists := tool.Annotations["title"]; exists {
			t.Fatalf("unexpected annotation title for %s", tool.Name)
		}
		if output := decodeTestSchema(t, tool.OutputSchema); output["type"] != "object" {
			t.Fatalf("tool %s does not advertise an object output: %v", tool.Name, output)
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
	if string(response.StructuredContent) != text {
		t.Fatalf("%s structured content %s differs from JSON text %s", name, response.StructuredContent, text)
	}
	if out != nil && (response.IsError || json.Unmarshal([]byte(text), out) != nil) {
		t.Fatalf("unexpected %s response: %s", name, text)
	}
	return text, response.IsError
}

func TestRuntimeSchemaDiscovery(t *testing.T) {
	compact := runtimeFixture(t, defaultConfig())
	legacyConfig := defaultConfig()
	legacyConfig.ToolMode = "legacy"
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
	if len(compactTools) != 6 || compactTools["code_run"] == nil || directTools["code_run"] == nil || directTools["cua_page"] != nil {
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
	for _, name := range []string{"task_manage", "cua_click", "cua_page", "code_run", "cua_get_browser_state"} {
		var op operation
		schemaCall(t, compact, "describe", map[string]any{"name": name}, &op)
		if op.Name != name || op.InputSchema == nil || op.Arguments == nil || (directTools[name] != nil && string(op.InputSchema) != string(directTools[name])) {
			t.Fatalf("missing named schema for %s", name)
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
			var op operation
			for _, name := range []string{"cua_click", "cua_drag", "cua_hotkey", "cua_press_key", "cua_scroll", "cua_type_text"} {
				var described operation
				schemaCall(t, app, "describe", map[string]any{"name": name}, &described)
				properties := decodeTestSchema(t, described.InputSchema)["properties"].(map[string]any)
				target := properties["target"].(map[string]any)
				if !reflect.DeepEqual(target["oneOf"], []any{
					map[string]any{"required": []any{"kind", "pid", "window_id"}, "properties": map[string]any{
						"kind": map[string]any{"const": "window"}, "pid": map[string]any{"minimum": float64(1), "maximum": float64(2147483647)}, "window_id": map[string]any{"minimum": float64(1)},
					}},
					map[string]any{"required": []any{"kind", "display_id"}, "properties": map[string]any{
						"kind": map[string]any{"const": "desktop"}, "display_id": map[string]any{"minLength": float64(1)},
					}},
				}) {
					t.Fatalf("unexpected %s target variants: %v", name, target)
				}
				for _, key := range flatDesktopTarget {
					if _, exists := described.Arguments[key]; exists || properties[key] != nil || properties["target"] == nil {
						t.Fatalf("%s targets are not nested in discovery: %v", name, properties)
					}
				}
			}
			schemaCall(t, app, "describe", map[string]any{"name": "cua_click"}, &op)
			props := decodeTestSchema(t, op.InputSchema)["properties"].(map[string]any)
			target := props["target"].(map[string]any)
			if props["session_id"] == nil || props["session"] != nil || props["pid"] != nil || props["window_id"] != nil ||
				!reflect.DeepEqual(target["required"], []any{"kind"}) || props["element_token"].(map[string]any)["pattern"] == nil {
				t.Fatalf("pinned selector schema changed: %v", props)
			}
			schemaCall(t, app, "describe", map[string]any{"name": "cua_browser_pointer"}, &op)
			if !op.Arguments["session_id"].Required || !slices.Contains(decodeTestSchema(t, op.InputSchema)["required"].([]any), "session_id") {
				t.Fatal("required desktop session_id disappeared from discovery")
			}
		})
	}
}

func TestRuntimeWorkflowNativeAndPackedArguments(t *testing.T) {
	for _, mode := range []string{"compact", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.ToolMode = mode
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
