package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

type schemaFields = map[string]any

var worktreeDerivedPathActions = []string{"verify", "remove"}

func (op operation) MarshalJSON() ([]byte, error) {
	type wireOperation operation
	wire := struct {
		wireOperation
		Arguments *map[string]argument `json:"arguments,omitempty"`
	}{wireOperation: wireOperation(op)}
	if op.Arguments != nil {
		wire.Arguments = &op.Arguments
	}
	return json.Marshal(wire)
}

func (op operation) description(includeSchema bool) operation {
	if includeSchema {
		op.InputSchema = op.schema()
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

func (op operation) schema() json.RawMessage {
	if len(op.InputSchema) != 0 {
		return op.InputSchema
	}
	properties := make(map[string]schemaFields, len(op.Arguments))
	required := []string{}
	var scopedEnums []schemaFields
	for _, name := range slices.Sorted(maps.Keys(op.Arguments)) {
		arg := op.Arguments[name]
		if arg.hidden {
			continue
		}
		field := schemaFields{"type": arg.Type}
		if len(arg.Enum) > 0 {
			values := slices.Clone(arg.Enum)
			if arg.blankDefault {
				values = append(values, "")
			}
			if arg.enumAction == "" || op.Name == "task_manage" {
				field["enum"] = values
			} else {
				condition := schemaFields{"properties": schemaFields{"action": schemaFields{"const": arg.enumAction}}}
				if arg.enumAction != op.Arguments["action"].Default {
					condition["required"] = []string{"action"}
				}
				if op.Name == "worktree_manage" && name == "kind" {
					condition = schemaFields{"anyOf": []schemaFields{condition, {
						"required": []string{"action"},
						"properties": schemaFields{
							"action": schemaFields{"enum": worktreeDerivedPathActions},
							"path":   schemaFields{"const": ""},
						},
					}}}
				}
				scopedEnums = append(scopedEnums, schemaFields{
					"if": condition, "then": schemaFields{"properties": schemaFields{name: schemaFields{"enum": values}}},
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
			field["items"] = schemaFields{"type": arg.items}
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
		calls["items"] = schemaFields{
			"type": "object", "additionalProperties": false, "required": []string{"name"},
			"properties": schemaFields{
				"name": schemaFields{"type": "string", "minLength": 1},
				"args": schemaFields{"type": "object"},
			},
		}
	}
	root := schemaFields{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		root["required"] = required
	}
	if len(scopedEnums) > 0 {
		root["allOf"] = scopedEnums
	}
	switch op.Name {
	case "task_manage":
		delete(properties, "action")
		root = schemaFields{"type": "object", "$defs": properties, "oneOf": taskActionSchemas(op)}
	case "project_manage":
		root["if"] = schemaFields{
			"properties": schemaFields{"action": schemaFields{"enum": []string{"delete", "refresh"}}},
			"required":   []string{"action"},
		}
		root["then"] = schemaFields{"required": []string{"project_id"}}
	case "job_control":
		root["if"] = schemaFields{
			"properties": schemaFields{"action": schemaFields{"enum": []string{"stop", "kill", "wait"}}},
		}
		root["then"] = schemaFields{"required": []string{"job_id"}}
	}
	return encodeSchema(root)
}

func taskActionSchemas(op operation) []schemaFields {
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
	branches := make([]schemaFields, 0, len(op.Actions))
	for _, action := range slices.Sorted(maps.Keys(op.Actions)) {
		allowed := fields[action]
		actionField := schemaFields{"type": "string", "const": action}
		properties := schemaFields{"action": actionField}
		for _, key := range strings.Fields(allowed.required + " " + allowed.optional) {
			properties[key] = schemaFields{"$ref": "#/$defs/" + key}
		}
		branch := schemaFields{"properties": properties, "additionalProperties": false}
		if action == op.Arguments["action"].Default {
			actionField["default"] = action
		} else {
			branch["required"] = append([]string{"action"}, strings.Fields(allowed.required)...)
		}
		if action == "complete_handoff" {
			branch["if"] = schemaFields{"properties": schemaFields{"result": schemaFields{"const": "reported_complete"}}}
			branch["then"] = schemaFields{"required": []string{"expected_ref"}}
		}
		branches = append(branches, branch)
	}
	return branches
}

func (op operation) outputSchema() json.RawMessage {
	root := schemaFields{"type": "object"}
	var variants []schemaFields
	switch op.Name {
	case "describe":
		operationFields := schemaFields{
			"name": schemaFields{"type": "string"}, "description": schemaFields{"type": "string"},
			"read_only": schemaFields{"type": "boolean"}, "input_schema": schemaFields{"type": "object"},
			"arguments":         schemaFields{"type": "object"},
			"actions_read_only": schemaFields{"type": "object", "additionalProperties": schemaFields{"type": "boolean"}},
		}
		operationSchema := func(field, absent string) schemaFields {
			return schemaFields{
				"type": "object", "properties": operationFields, "additionalProperties": false,
				"required": []string{"name", "description", "read_only", field},
				"not":      schemaFields{"required": []string{absent}},
			}
		}
		listed := func(item schemaFields) schemaFields {
			return outputObject(schemaFields{
				"ok":         schemaFields{"const": true},
				"operations": schemaFields{"type": "array", "items": item},
			})
		}
		full := operationSchema("input_schema", "arguments")
		compact := outputObject(schemaFields{
			"name":        schemaFields{"type": "string"},
			"description": schemaFields{"type": "string"},
			"read_only":   schemaFields{"type": "boolean"},
		})
		variants = []schemaFields{listed(operationSchema("arguments", "input_schema")), listed(full), full, listed(compact)}
	case "batch", "batch_read":
		item := schemaFields{
			"type": "object", "required": []string{"name", "ok"}, "additionalProperties": false,
			"properties": schemaFields{
				"name": schemaFields{"type": "string"}, "ok": schemaFields{"type": "boolean"},
				"result": schemaFields{}, "error": schemaFields{"type": "string"}, "skipped": schemaFields{"type": "boolean"},
			},
		}
		variants = []schemaFields{{
			"type": "object",
			"properties": schemaFields{
				"ok":              schemaFields{"type": "boolean"},
				"succeeded_count": schemaFields{"type": "integer"},
				"failed_count":    schemaFields{"type": "integer"},
				"partial_ok":      schemaFields{"type": "boolean"},
				"results":         schemaFields{"type": "array", "items": item, "minItems": 1, "maxItems": maxBatchCalls},
			},
			"required":             []string{"ok", "results"},
			"additionalProperties": false,
		}}
	case "code_run":
		fields := schemaFields{
			"exit_code": schemaFields{"type": "integer"}, "duration_sec": schemaFields{"type": "number"},
			"spill_path": schemaFields{"type": []string{"string", "null"}},
		}
		for _, name := range []string{"cwd", "stdout", "stderr"} {
			fields[name] = schemaFields{"type": "string"}
		}
		for _, name := range []string{"ok", "timed_out", "canceled", "truncated", "read_only", "allow_network", "allow_gpu", "used_systemd_scope"} {
			fields[name] = schemaFields{"type": "boolean"}
		}
		variants = []schemaFields{{
			"type":                 "object",
			"properties":           fields,
			"required":             []string{"allow_gpu", "allow_network", "cwd", "duration_sec", "exit_code", "ok", "stdout"},
			"additionalProperties": false,
		}}
	}
	if len(variants) != 0 {
		root["anyOf"] = append(variants, outputObject(schemaFields{
			"ok": schemaFields{"const": false}, "error": schemaFields{"type": "string"},
		}))
	}
	return encodeSchema(root)
}

func outputObject(properties schemaFields) schemaFields {
	return schemaFields{
		"type": "object", "properties": properties, "required": slices.Sorted(maps.Keys(properties)),
		"additionalProperties": false,
	}
}

func encodeSchema(root schemaFields) json.RawMessage {
	encoded, err := json.Marshal(root)
	if err != nil {
		panic(err)
	}
	return encoded
}
