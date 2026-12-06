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
				Type string `json:"type"`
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
		case "cua_hotkey":
			description = "Press a combination of keys simultaneously, such as Control and C."
		case "cua_list_apps":
			description = "List installed and running Linux applications with their current state."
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
		if field, exists := op.Arguments["session"]; exists {
			field.alias = "session"
			op.Arguments["session_id"] = field
			delete(op.Arguments, "session")
			properties["session_id"] = properties["session"]
			delete(properties, "session")
			if field.Required {
				for i, key := range schema.Required {
					if key == "session" {
						schema.Required[i] = "session_id"
					}
				}
				publicSchema["required"], _ = json.Marshal(schema.Required)
			}
		}
		if name == "cua_click" {
			for _, key := range []string{"pid", "window_id"} {
				if field := op.Arguments[key]; !field.Required {
					field.hidden = true
					op.Arguments[key] = field
					delete(properties, key)
				}
			}
		}
		if name == "cua_page" {
			op.hideFromDescribe, op.hideFromTools = true, true
		}
		publicSchema["properties"], _ = json.Marshal(properties)
		op.InputSchema, _ = json.Marshal(publicSchema)
		ops = append(ops, op)
	}
	if len(ops) != len(snapshot) {
		return nil, fmt.Errorf("CUA whitelist and schema snapshot differ")
	}
	return ops, nil
}
