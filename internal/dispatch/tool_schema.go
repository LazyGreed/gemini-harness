package dispatch

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// SchemaFields represents a JSON Schema object map.
type SchemaFields = map[string]any

var worktreeDerivedPathActions = []string{"verify", "remove"}

// MarshalJSON omits nil Arguments maps while preserving explicit argument maps.
func (op Operation) MarshalJSON() ([]byte, error) {
	type wireOperation Operation
	wire := struct {
		wireOperation
		Arguments *map[string]Argument `json:"arguments,omitempty"`
	}{wireOperation: wireOperation(op)}
	if op.Arguments != nil {
		wire.Arguments = &op.Arguments
	}
	return json.Marshal(wire)
}

// ActionSummary returns a focused Operation description scoped to a single action on multiplexed operations.
func (op Operation) ActionSummary(action string) (Operation, error) {
	if len(op.Actions) == 0 {
		return Operation{}, fmt.Errorf("%s does not support action-scoped schemas", op.Name)
	}
	readOnly, ok := op.Actions[action]
	if !ok {
		return Operation{}, fmt.Errorf("%s: unknown action %q (valid: %s)", op.Name, action, strings.Join(slices.Sorted(maps.Keys(op.Actions)), ", "))
	}
	out := op
	out.ReadOnly = readOnly
	out.Actions = map[string]bool{action: readOnly}
	out.Arguments = nil
	out.InputSchema = op.actionInputSchema(action)
	return out, nil
}

type actionFieldSpec struct {
	required string
	optional string
}

var actionSchemasByOp = map[string]map[string]actionFieldSpec{
	"job_control": {
		"stop":             {"job_id", "wait_sec"},
		"kill":             {"job_id", "wait_sec"},
		"wait":             {"job_id", "wait_sec"},
		"resume_admission": {"", ""},
	},
	"skill_manage": {
		"list":              {"", "project_id query scope compact"},
		"read":              {"name", "project_id"},
		"read_file":         {"name path", "project_id"},
		"quarantine_status": {"", "name only_quarantined"},
		"quarantine_diff":   {"name", ""},
		"install_local":     {"name source", "project_id"},
		"remove":            {"name", "project_id"},
	},
	"pi_extensions": {
		"status":            {"", ""},
		"reload":            {"", ""},
		"pkg_list":          {"", ""},
		"pkg_install":       {"source", "name"},
		"pkg_remove":        {"name", ""},
		"pkg_update":        {"", "name"},
		"compat":            {"", "path source"},
		"quarantine_status": {"", ""},
		"quarantine_diff":   {"", "kind key name"},
		"call_tool":         {"name", "args"},
		"call_command":      {"name", "args"},
	},
	"project_manage": {
		"list":    {"", ""},
		"get":     {"project_id", ""},
		"upsert":  {"", "project_id name root_path repo_url description"},
		"delete":  {"project_id", ""},
		"refresh": {"project_id", ""},
	},
	"resource_lock": {
		"status":  {"", "resource project_id"},
		"list":    {"", "project_id"},
		"acquire": {"resource", "holder owner_job_id ttl_sec note force project_id"},
		"renew":   {"resource", "holder ttl_sec note project_id"},
		"release": {"resource", "holder force project_id"},
	},
	"checkpoint_manage": {
		"list":    {"", "project_id"},
		"create":  {"", "label paths project_id"},
		"restore": {"checkpoint_id", "project_id"},
		"delete":  {"checkpoint_id", "project_id"},
	},
	"context_mode": {
		"list":       {"", "source_prefix"},
		"get":        {"entry_id", ""},
		"index":      {"source content", "metadata"},
		"query":      {"query", "entry_id entry_ids source_prefix max_hits max_bytes max_output_chars context_lines regex line_numbers"},
		"read_range": {"entry_id", "start_line end_line max_bytes max_output_chars line_numbers"},
		"delete":     {"entry_id", ""},
	},
	"git_ops": {
		"status": {"", "repo_path project_id paths"},
		"diff":   {"", "repo_path project_id paths staged ref context stat"},
		"log":    {"", "repo_path project_id paths ref max_count stat grep author since until"},
		"show":   {"", "repo_path project_id ref stat paths"},
		"blame":  {"", "repo_path project_id paths ref start_line end_line"},
		"branch": {"", "repo_path project_id branch_action name start include_remote"},
		"commit": {"message", "repo_path project_id paths include_untracked amend allow_empty no_verify"},
		"fetch":  {"", "repo_path project_id remote prune tags"},
		"pull":   {"", "repo_path project_id remote name rebase"},
		"push":   {"", "repo_path project_id remote refspecs set_upstream"},
		"tag":    {"", "repo_path project_id tag_action name ref message"},
		"stash":  {"", "repo_path project_id stash_action message stash_ref include_untracked"},
	},
	"artifact_manage": {
		"list":   {"", "kind session_id name_prefix limit"},
		"get":    {"artifact_id", ""},
		"read":   {"artifact_id", "max_bytes"},
		"put":    {"name", "kind mime_type content content_base64 labels session_id"},
		"delete": {"artifact_id", ""},
	},
	"semantic_nav": {
		"symbols":        {"", "project_id query kind path limit"},
		"references":     {"symbol", "project_id path limit"},
		"dependencies":   {"", "project_id path limit"},
		"affected_files": {"changed_paths", "project_id limit"},
		"refresh":        {"", "project_id path"},
	},
	"browser_cdp": {
		"targets":                {"", "project_id backend intent"},
		"bridge_status":          {"", "intent"},
		"launch":                 {"", "project_id backend browser headless intent"},
		"close":                  {"", "project_id backend intent"},
		"close_project":          {"", "project_id backend intent"},
		"close_tab":              {"target_id", "project_id backend intent"},
		"navigate":               {"url", "project_id target_id backend new_tab observe include_screenshot intent"},
		"eval":                   {"expression", "project_id target_id backend intent"},
		"click":                  {"", "selector x y coord_space project_id target_id backend observe include_screenshot intent"},
		"double_click":           {"", "selector x y coord_space project_id target_id backend observe include_screenshot intent"},
		"right_click":            {"", "selector x y coord_space project_id target_id backend observe include_screenshot intent"},
		"hover":                  {"", "selector x y coord_space project_id target_id backend observe include_screenshot intent"},
		"drag_and_drop":          {"", "x y end_x end_y coord_space project_id target_id backend observe include_screenshot intent"},
		"type":                   {"text", "selector x y coord_space project_id target_id backend observe include_screenshot intent"},
		"scroll":                 {"", "x y coord_space delta_x delta_y selector project_id target_id backend observe include_screenshot intent"},
		"press_key":              {"key", "project_id target_id backend observe include_screenshot intent"},
		"hotkey":                 {"keys", "project_id target_id backend observe include_screenshot intent"},
		"go_back":                {"", "project_id target_id backend observe include_screenshot intent"},
		"go_forward":             {"", "project_id target_id backend observe include_screenshot intent"},
		"wait":                   {"", "wait_ms selector project_id target_id backend observe include_screenshot intent"},
		"run_steps":              {"steps", "project_id target_id backend coord_space observe include_screenshot intent"},
		"screenshot":             {"", "project_id target_id backend path inline_image intent"},
		"resize":                 {"", "project_id target_id backend width height device_scale_factor mobile intent"},
		"dom_snapshot":           {"", "project_id target_id backend selector max_chars intent"},
		"capture_dom_snapshot":   {"", "project_id target_id backend max_depth max_nodes intent"},
		"dom_diff":               {"before after", "project_id target_id backend intent"},
		"accessibility_snapshot": {"", "project_id target_id backend max_depth max_nodes interactive_only intent"},
		"console":                {"", "project_id target_id backend limit clear intent"},
		"console_errors":         {"", "project_id target_id backend limit clear include_warnings intent"},
		"network":                {"", "project_id target_id backend limit clear errors_only intent"},
		"network_body":           {"request_id", "project_id target_id backend max_bytes intent"},
		"responsive_verify":      {"", "project_id target_id backend viewports intent"},
	},
	"pty_session": {
		"list":   {"", ""},
		"open":   {"", "name command cwd project_id cols rows env"},
		"attach": {"session_id", ""},
		"read":   {"session_id", "cursor max_bytes strip_ansi wait_ms settle_ms expect_regex"},
		"write":  {"session_id", "input append_newline signal"},
		"exec":   {"session_id", "data command input max_bytes strip_ansi wait_ms settle_ms expect_regex"},
		"resize": {"session_id", "cols rows"},
		"close":  {"session_id", ""},
	},
	"lsp_query": {
		"servers":     {"", ""},
		"definition":  {"path", "project_id language server_cmd line character limit"},
		"references":  {"path", "project_id language server_cmd line character limit"},
		"hover":       {"path", "project_id language server_cmd line character"},
		"symbols":     {"", "path project_id language server_cmd root query limit"},
		"diagnostics": {"path", "project_id language server_cmd limit"},
		"rename":      {"path new_name", "project_id language server_cmd line character"},
		"format":      {"path", "project_id language server_cmd"},
		"stop":        {"", "language"},
	},
	"machine_route": {
		"list":       {"", "tag"},
		"register":   {"machine_id", "label transport host user port workspace_root tags enabled"},
		"unregister": {"machine_id", ""},
		"exec":       {"machine_id command", "args work_dir env stdin timeout_sec"},
	},
}

func (op Operation) actionInputSchema(action string) json.RawMessage {
	table, hasTable := actionSchemasByOp[op.Name]
	if !hasTable {
		return op.Schema()
	}
	spec, ok := table[action]
	if !ok {
		return op.Schema()
	}
	props := SchemaFields{
		"action": SchemaFields{"type": "string", "const": action},
	}
	req := []string{"action"}
	for _, key := range strings.Fields(spec.required) {
		if a, exists := op.Arguments[key]; exists && !a.Hidden {
			props[key] = argumentSchemaField(a)
			req = append(req, key)
		}
	}
	for _, key := range strings.Fields(spec.optional) {
		if a, exists := op.Arguments[key]; exists && !a.Hidden {
			props[key] = argumentSchemaField(a)
		}
	}
	root := SchemaFields{
		"type":                 "object",
		"properties":           props,
		"required":             req,
		"additionalProperties": false,
	}
	return encodeSchema(root)
}

func argumentSchemaField(arg Argument) SchemaFields {
	field := SchemaFields{"type": arg.Type}
	if len(arg.Enum) > 0 && arg.enumAction == "" {
		values := slices.Clone(arg.Enum)
		if arg.blankDefault {
			values = append(values, "")
		}
		field["enum"] = values
	}
	if arg.Description != "" {
		field["description"] = arg.Description
	}
	if arg.Default != nil {
		field["default"] = arg.Default
	}
	if arg.items != "" {
		field["items"] = SchemaFields{"type": arg.items}
	}
	if arg.minItems > 0 {
		field["minItems"] = arg.minItems
	}
	if arg.maxItems > 0 {
		field["maxItems"] = arg.maxItems
	}
	return field
}

// DescriptionSummary returns a copy of op formatted either with full InputSchema or with Argument metadata.
func (op Operation) DescriptionSummary(includeSchema bool) Operation {
	if includeSchema {
		op.InputSchema = op.Schema()
		op.Arguments = nil
		return op
	}
	op.InputSchema = nil
	op.Arguments = maps.Clone(op.Arguments)
	for name, arg := range op.Arguments {
		if arg.Hidden {
			delete(op.Arguments, name)
		}
	}
	return op
}

// Schema returns the JSON Schema InputSchema for op.
func (op Operation) Schema() json.RawMessage {
	if len(op.InputSchema) != 0 {
		return op.InputSchema
	}
	properties := make(map[string]SchemaFields, len(op.Arguments))
	required := []string{}
	var scopedEnums []SchemaFields
	for _, name := range slices.Sorted(maps.Keys(op.Arguments)) {
		arg := op.Arguments[name]
		if arg.Hidden {
			continue
		}
		field := SchemaFields{"type": arg.Type}
		if len(arg.Enum) > 0 {
			values := slices.Clone(arg.Enum)
			if arg.blankDefault {
				values = append(values, "")
			}
			if arg.enumAction == "" || op.Name == "task_manage" {
				field["enum"] = values
			} else {
				condition := SchemaFields{"properties": SchemaFields{"action": SchemaFields{"const": arg.enumAction}}}
				if arg.enumAction != op.Arguments["action"].Default {
					condition["required"] = []string{"action"}
				}
				if op.Name == "worktree_manage" && name == "kind" {
					condition = SchemaFields{"anyOf": []SchemaFields{condition, {
						"required": []string{"action"},
						"properties": SchemaFields{
							"action": SchemaFields{"enum": worktreeDerivedPathActions},
							"path":   SchemaFields{"const": ""},
						},
					}}}
				}
				scopedEnums = append(scopedEnums, SchemaFields{
					"if": condition, "then": SchemaFields{"properties": SchemaFields{name: SchemaFields{"enum": values}}},
				})
			}
		}
		if arg.Description != "" {
			field["description"] = arg.Description
		}
		if arg.Default != nil {
			field["default"] = arg.Default
		}
		if arg.items != "" {
			field["items"] = SchemaFields{"type": arg.items}
		}
		if arg.minItems > 0 {
			field["minItems"] = arg.minItems
		}
		if arg.maxItems > 0 {
			field["maxItems"] = arg.maxItems
		}
		if arg.Required {
			required = append(required, name)
		}
		properties[name] = field
	}
	if calls := properties["calls"]; op.backend == "gateway" && calls != nil {
		calls["items"] = SchemaFields{
			"type": "object", "additionalProperties": false, "required": []string{"name"},
			"properties": SchemaFields{
				"name": SchemaFields{"type": "string", "minLength": 1},
				"args": SchemaFields{"type": "object"},
			},
		}
	}
	root := SchemaFields{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		root["required"] = required
	}
	if len(scopedEnums) > 0 {
		root["allOf"] = scopedEnums
	}
	switch op.Name {
	case "task_manage":
		delete(properties, "action")
		root = SchemaFields{"type": "object", "$defs": properties, "oneOf": taskActionSchemas(op)}
	case "project_manage":
		root["if"] = SchemaFields{
			"properties": SchemaFields{"action": SchemaFields{"enum": []string{"delete", "refresh"}}},
			"required":   []string{"action"},
		}
		root["then"] = SchemaFields{"required": []string{"project_id"}}
	case "job_control":
		root["if"] = SchemaFields{
			"properties": SchemaFields{"action": SchemaFields{"enum": []string{"stop", "kill", "wait"}}},
		}
		root["then"] = SchemaFields{"required": []string{"job_id"}}
	}
	return encodeSchema(root)
}

func taskActionSchemas(op Operation) []SchemaFields {
	fields := map[string]struct{ required, optional string }{
		"list":             {"", "project_id status"},
		"get":              {"task_id", ""},
		"create":           {"title", "task_id project_id status goal root_path state"},
		"update":           {"task_id", "title status goal state"},
		"list_checkpoints": {"task_id", ""},
		"checkpoint":       {"task_id label", "git_ref state"},
		"schedule":         {"task_id stream_id expected_ref command", "timeout_sec"},
		"handoff":          {"task_id stream_id expected_ref", "handoff goal scope forbidden acceptance_commands"},
		"poll":             {"", "task_id session_id cursor limit"},
		"session":          {"session_id", "task_id"},
		"cancel":           {"session_id", "task_id"},
		"complete_handoff": {"session_id result summary", "task_id expected_ref"},
	}
	branches := make([]SchemaFields, 0, len(op.Actions))
	for _, action := range slices.Sorted(maps.Keys(op.Actions)) {
		allowed := fields[action]
		actionField := SchemaFields{"type": "string", "const": action}
		properties := SchemaFields{"action": actionField}
		for _, key := range strings.Fields(allowed.required + " " + allowed.optional) {
			properties[key] = SchemaFields{"$ref": "#/$defs/" + key}
		}
		branch := SchemaFields{"properties": properties, "additionalProperties": false}
		if action == op.Arguments["action"].Default {
			actionField["default"] = action
		} else {
			branch["required"] = append([]string{"action"}, strings.Fields(allowed.required)...)
		}
		if action == "complete_handoff" {
			branch["if"] = SchemaFields{"properties": SchemaFields{"result": SchemaFields{"const": "reported_complete"}}}
			branch["then"] = SchemaFields{"required": []string{"expected_ref"}}
		}
		branches = append(branches, branch)
	}
	return branches
}

// OutputSchema returns the JSON Schema OutputSchema for op when structured output is enabled.
func (op Operation) OutputSchema() json.RawMessage {
	root := SchemaFields{"type": "object"}
	var variants []SchemaFields
	switch op.Name {
	case "describe":
		operationFields := SchemaFields{
			"name": SchemaFields{"type": "string"}, "description": SchemaFields{"type": "string"},
			"read_only": SchemaFields{"type": "boolean"}, "input_schema": SchemaFields{"type": "object"},
			"arguments":         SchemaFields{"type": "object"},
			"actions_read_only": SchemaFields{"type": "object", "additionalProperties": SchemaFields{"type": "boolean"}},
			"read_actions":      SchemaFields{"type": "array", "items": SchemaFields{"type": "string"}},
			"write_actions":     SchemaFields{"type": "array", "items": SchemaFields{"type": "string"}},
			"args_hint":         SchemaFields{"type": "string"},
		}
		operationSchema := func(field, absent string) SchemaFields {
			return SchemaFields{
				"type": "object", "properties": operationFields, "additionalProperties": false,
				"required": []string{"name", "description", "read_only", field},
				"not":      SchemaFields{"required": []string{absent}},
			}
		}
		listed := func(item SchemaFields) SchemaFields {
			return SchemaFields{
				"type": "object",
				"properties": SchemaFields{
					"ok":            SchemaFields{"const": true},
					"operations":    SchemaFields{"type": "array", "items": item},
					"pi_extensions": SchemaFields{"type": "object"},
				},
				"required":             []string{"ok", "operations"},
				"additionalProperties": false,
			}
		}
		full := operationSchema("input_schema", "arguments")
		compact := SchemaFields{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"name", "description", "read_only"},
			"properties": SchemaFields{
				"name":              SchemaFields{"type": "string"},
				"description":       SchemaFields{"type": "string"},
				"read_only":         SchemaFields{"type": "boolean"},
				"actions_read_only": SchemaFields{"type": "object", "additionalProperties": SchemaFields{"type": "boolean"}},
				"read_actions":      SchemaFields{"type": "array", "items": SchemaFields{"type": "string"}},
				"write_actions":     SchemaFields{"type": "array", "items": SchemaFields{"type": "string"}},
				"args_hint":         SchemaFields{"type": "string"},
			},
		}
		variants = []SchemaFields{listed(operationSchema("arguments", "input_schema")), listed(full), full, listed(compact)}
	case "batch", "batch_read":
		item := SchemaFields{
			"type": "object", "required": []string{"name", "ok"}, "additionalProperties": false,
			"properties": SchemaFields{
				"name": SchemaFields{"type": "string"}, "ok": SchemaFields{"type": "boolean"},
				"result": SchemaFields{}, "error": SchemaFields{"type": "string"}, "skipped": SchemaFields{"type": "boolean"},
			},
		}
		variants = []SchemaFields{{
			"type": "object",
			"properties": SchemaFields{
				"ok":              SchemaFields{"type": "boolean"},
				"succeeded_count": SchemaFields{"type": "integer"},
				"failed_count":    SchemaFields{"type": "integer"},
				"partial_ok":      SchemaFields{"type": "boolean"},
				"results":         SchemaFields{"type": "array", "items": item, "minItems": 1, "maxItems": MaxBatchCalls},
			},
			"required":             []string{"ok", "results"},
			"additionalProperties": false,
		}}
	case "code_run":
		fields := SchemaFields{
			"exit_code": SchemaFields{"type": "integer"}, "duration_sec": SchemaFields{"type": "number"},
			"spill_path": SchemaFields{"type": []string{"string", "null"}},
		}
		for _, name := range []string{"cwd", "stdout", "stderr"} {
			fields[name] = SchemaFields{"type": "string"}
		}
		for _, name := range []string{"ok", "timed_out", "canceled", "truncated", "read_only", "allow_network", "allow_gpu", "used_systemd_scope"} {
			fields[name] = SchemaFields{"type": "boolean"}
		}
		variants = []SchemaFields{{
			"type":                 "object",
			"properties":           fields,
			"required":             []string{"allow_gpu", "allow_network", "cwd", "duration_sec", "exit_code", "ok", "stdout"},
			"additionalProperties": false,
		}, {
			"type": "object",
			"properties": SchemaFields{
				"ok":                   SchemaFields{"type": "boolean"},
				"background":           SchemaFields{"const": true},
				"id":                   SchemaFields{"type": "string"},
				"job_id":               SchemaFields{"type": "string"},
				"status":               SchemaFields{"type": "string"},
				"auto_promoted":        SchemaFields{"type": "boolean"},
				"auto_promoted_reason": SchemaFields{"type": "string"},
			},
			"required":             []string{"ok", "background", "id", "job_id", "status"},
			"additionalProperties": true,
		}}
	}
	if len(variants) != 0 {
		root["anyOf"] = append(variants, outputObject(SchemaFields{
			"ok": SchemaFields{"const": false}, "error": SchemaFields{"type": "string"},
		}))
	}
	return encodeSchema(root)
}

func outputObject(properties SchemaFields) SchemaFields {
	return SchemaFields{
		"type": "object", "properties": properties, "required": slices.Sorted(maps.Keys(properties)),
		"additionalProperties": false,
	}
}

func encodeSchema(root SchemaFields) json.RawMessage {
	encoded, err := json.Marshal(root)
	if err != nil {
		panic(err)
	}
	return encoded
}
