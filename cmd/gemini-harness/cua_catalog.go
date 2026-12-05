package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

// Linux input schemas from cua-driver 0.73.1's local describe command. The
// legacy proxy discovers them over its desktop socket. Embedding them keeps
// discovery dependable before an isolated desktop has started.
//
//go:embed cua_catalog.json
var cuaCatalog []byte

func desktopCatalog(names map[string]bool) ([]operation, error) {
	var snapshot map[string]struct {
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"schema"`
	}
	if err := json.Unmarshal(cuaCatalog, &snapshot); err != nil {
		return nil, err
	}
	ops := make([]operation, 0, len(snapshot))
	for name, readOnly := range names {
		if name == "desktop_manage" {
			continue
		}
		entry, present := snapshot[strings.TrimPrefix(name, "cua_")]
		if !present || !strings.HasPrefix(name, "cua_") {
			return nil, fmt.Errorf("missing CUA signature for %s", name)
		}
		var schema struct {
			Properties map[string]struct {
				Type    string `json:"type"`
				Default any    `json:"default"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(entry.Schema, &schema); err != nil {
			return nil, fmt.Errorf("invalid CUA schema for %s: %w", name, err)
		}
		description := entry.Description
		switch name {
		case "cua_browser_download", "cua_browser_set_input_files":
			description = "Disabled in the isolated desktop. Browser file transfers are unavailable."
		}
		op := signature("desktop", name, description, readOnly)
		var publicSchema map[string]json.RawMessage
		if err := json.Unmarshal(entry.Schema, &publicSchema); err != nil {
			return nil, err
		}
		var properties map[string]json.RawMessage
		if err := json.Unmarshal(publicSchema["properties"], &properties); err != nil {
			return nil, err
		}
		properties["task_id"] = json.RawMessage(`{"type":"string","description":"Optional harness task association for desktop evidence."}`)
		publicSchema["properties"], _ = json.Marshal(properties)
		op.InputSchema, _ = json.Marshal(publicSchema)
		for key, field := range schema.Properties {
			op.Arguments[key] = argument{Type: field.Type}
		}
		op.Arguments["task_id"] = argument{Type: "string"}
		for _, key := range schema.Required {
			field, exists := op.Arguments[key]
			if !exists {
				return nil, fmt.Errorf("unknown required argument %s for %s", key, name)
			}
			field.Required = true
			op.Arguments[key] = field
		}
		ops = append(ops, op)
	}
	if len(ops) != len(snapshot) {
		return nil, fmt.Errorf("CUA whitelist and schema snapshot differ")
	}
	return ops, nil
}
