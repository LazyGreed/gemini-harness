package dispatch

import (
	"encoding/json"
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
		if arg.hidden {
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
		if arg.hidden {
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
		"handoff":          {"task_id stream_id expected_ref handoff", ""},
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
		}
		operationSchema := func(field, absent string) SchemaFields {
			return SchemaFields{
				"type": "object", "properties": operationFields, "additionalProperties": false,
				"required": []string{"name", "description", "read_only", field},
				"not":      SchemaFields{"required": []string{absent}},
			}
		}
		listed := func(item SchemaFields) SchemaFields {
			return outputObject(SchemaFields{
				"ok":         SchemaFields{"const": true},
				"operations": SchemaFields{"type": "array", "items": item},
			})
		}
		full := operationSchema("input_schema", "arguments")
		compact := outputObject(SchemaFields{
			"name":        SchemaFields{"type": "string"},
			"description": SchemaFields{"type": "string"},
			"read_only":   SchemaFields{"type": "boolean"},
		})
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
