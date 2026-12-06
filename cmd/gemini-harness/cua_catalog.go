package main

import (
	"bytes"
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
		Description string         `json:"description"`
		Schema      map[string]any `json:"schema"`
	}
	decoder := json.NewDecoder(bytes.NewReader(cuaCatalog))
	decoder.UseNumber()
	if err := decoder.Decode(&snapshot); err != nil {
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
		properties, ok := entry.Schema["properties"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("missing CUA properties for %s", name)
		}
		properties["task_id"] = map[string]any{"type": "string", "description": "Optional harness task association for desktop evidence."}
		for key, raw := range properties {
			shape, _ := raw.(map[string]any)
			kind, ok := shape["type"].(string)
			if !ok {
				return nil, fmt.Errorf("missing CUA type for %s argument %s", name, key)
			}
			field := argument{Type: kind}
			if kind == "object" || kind == "array" {
				field.desktop = desktopArgumentShape(shape)
			}
			op.Arguments[key] = field
		}
		if required, present := entry.Schema["required"]; present {
			keys, ok := required.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid required CUA arguments for %s", name)
			}
			for i, raw := range keys {
				key, _ := raw.(string)
				field, exists := op.Arguments[key]
				if !exists {
					return nil, fmt.Errorf("unknown required argument %q for %s", key, name)
				}
				field.Required = true
				op.Arguments[key] = field
				if key == "session" {
					keys[i] = "session_id"
				}
			}
		}
		if field, exists := op.Arguments["session"]; exists {
			field.alias = "session"
			op.Arguments["session_id"] = field
			delete(op.Arguments, "session")
			properties["session_id"] = properties["session"]
			delete(properties, "session")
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
		op.InputSchema, _ = json.Marshal(entry.Schema)
		ops = append(ops, op)
	}
	if len(ops) != len(snapshot) {
		return nil, fmt.Errorf("CUA whitelist and schema snapshot differ")
	}
	return ops, nil
}

// desktopArgumentShape checks nested types and required keys from the pinned schema.
// The driver still interprets selectors, value constraints, and additional keys.
type desktopArgumentShape map[string]any

func (shape desktopArgumentShape) check(path string, value any) error {
	if kind, ok := shape["type"].(string); ok {
		if _, valid := checkedArgument(kind, value); !valid {
			return fmt.Errorf("%s must be %s", path, kind)
		}
	}
	switch value := value.(type) {
	case map[string]any:
		required, _ := shape["required"].([]any)
		for _, raw := range required {
			key, _ := raw.(string)
			if _, present := value[key]; !present {
				return fmt.Errorf("%s.%s is required", path, key)
			}
		}
		properties, _ := shape["properties"].(map[string]any)
		for key, field := range value {
			if child, ok := properties[key].(map[string]any); ok {
				if err := desktopArgumentShape(child).check(path+"."+key, field); err != nil {
					return err
				}
			}
		}
	case []any:
		if child, ok := shape["items"].(map[string]any); ok {
			for i, item := range value {
				if err := desktopArgumentShape(child).check(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
