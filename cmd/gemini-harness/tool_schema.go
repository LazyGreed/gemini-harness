package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

type schemaFields = map[string]any

func (op operation) description(includeSchema bool) operation {
	if includeSchema {
		op.InputSchema = op.schema()
	} else {
		op.InputSchema = nil
	}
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
	for _, name := range slices.Sorted(maps.Keys(op.Arguments)) {
		arg := op.Arguments[name]
		if arg.hidden {
			continue
		}
		field := schemaFields{"type": arg.Type}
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
	if op.Actions != nil {
		properties["action"]["enum"] = slices.Sorted(maps.Keys(op.Actions))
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
	switch op.Name {
	case "task_manage":
		root["oneOf"] = taskActionSchemas(op)
	case "project_manage":
		root["if"] = schemaFields{
			"properties": schemaFields{"action": schemaFields{"const": "delete"}},
			"required":   []string{"action"},
		}
		root["then"] = schemaFields{"required": []string{"project_id"}}
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		panic(err)
	}
	return encoded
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
		properties := schemaFields{"action": schemaFields{"const": action}}
		for _, key := range strings.Fields(allowed.required + " " + allowed.optional) {
			properties[key] = schemaFields{}
		}
		branch := schemaFields{"properties": properties, "additionalProperties": false}
		if action != op.Arguments["action"].Default {
			branch["required"] = append([]string{"action"}, strings.Fields(allowed.required)...)
		}
		if action == "complete_handoff" {
			properties["result"] = schemaFields{"enum": []string{"reported_complete", "reported_failed"}}
			branch["if"] = schemaFields{"properties": schemaFields{"result": schemaFields{"const": "reported_complete"}}}
			branch["then"] = schemaFields{"required": []string{"expected_ref"}}
		}
		branches = append(branches, branch)
	}
	return branches
}
