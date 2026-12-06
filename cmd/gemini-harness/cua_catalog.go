package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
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
			if kind == "object" || kind == "array" || (name == "cua_click" && slices.Contains(clickValueFields, key)) {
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
		if op.nestedDesktopTarget() {
			for _, key := range flatDesktopTarget {
				if field, exists := op.Arguments[key]; exists {
					if field.Required {
						return nil, fmt.Errorf("required flat CUA target %s for %s", key, name)
					}
					field.hidden = true
					op.Arguments[key] = field
					delete(properties, key)
				}
			}
			target, ok := properties["target"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("missing nested CUA target for %s", name)
			}
			target["oneOf"] = desktopTargetSchemas()
		}
		if name == "cua_click" {
			op.Description = "Click an element token from the current window snapshot or provide both coordinates and an explicit target. Coordinates are window-local unless coordinate_frame is desktop."
			addClickSchema(entry.Schema, properties)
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

var flatDesktopTarget = [...]string{"pid", "window_id", "scope"}

var clickValueFields = []string{"button", "coordinate_frame", "delivery_mode", "count", "ui_tree_revision"}

var clickToken = regexp.MustCompile(`^s[0-9a-f]{8}:[0-9]+$`)

func (op operation) nestedDesktopTarget() bool {
	switch op.Name {
	case "cua_click", "cua_drag", "cua_hotkey", "cua_press_key", "cua_scroll", "cua_type_text":
		return true
	default:
		return false
	}
}

func desktopTargetSchemas() []schemaFields {
	return []schemaFields{
		{
			"required": []string{"kind", "pid", "window_id"},
			"properties": schemaFields{
				"kind": schemaFields{"const": "window"}, "pid": schemaFields{"minimum": 1, "maximum": math.MaxInt32},
				"window_id": schemaFields{"minimum": 1},
			},
		},
		{
			"required": []string{"kind", "display_id"},
			"properties": schemaFields{
				"kind": schemaFields{"const": "desktop"}, "display_id": schemaFields{"minLength": 1},
			},
		},
	}
}

func addClickSchema(schema, properties schemaFields) {
	properties["element_token"].(map[string]any)["pattern"] = clickToken.String()
	schema["dependentRequired"] = schemaFields{"x": []string{"y"}, "y": []string{"x"}}
	schema["anyOf"] = []schemaFields{
		{"required": []string{"element_token"}},
		{"required": []string{"target", "x", "y"}},
	}
}

func (op operation) validateDesktopTarget(args map[string]any) error {
	target, nested := args["target"].(map[string]any)
	if nested {
		for _, key := range flatDesktopTarget {
			if _, present := args[key]; present {
				return fmt.Errorf("supply target or flat selectors, not both (found %s)", key)
			}
		}
		switch target["kind"] {
		case "window":
			pid, _ := checkedArgument("integer", target["pid"])
			if n, _ := pid.(int); n < 1 || n > math.MaxInt32 {
				return fmt.Errorf("target.pid must be a positive 32-bit integer")
			}
			windowID, _ := checkedArgument("integer", target["window_id"])
			if n, _ := windowID.(int); n < 1 {
				return fmt.Errorf("target.window_id must be a positive integer")
			}
		case "desktop":
			if display, _ := target["display_id"].(string); display == "" {
				return fmt.Errorf("target.display_id must be a nonempty string")
			}
		default:
			return fmt.Errorf("target.kind must be window or desktop")
		}
	}
	if op.Name != "cua_click" {
		return nil
	}
	if err := op.validateClickValues(args); err != nil {
		return err
	}
	_, hasX := args["x"]
	_, hasY := args["y"]
	if hasX != hasY {
		return fmt.Errorf("click coordinates require both x and y")
	}
	if token, present := args["element_token"].(string); present {
		if !clickToken.MatchString(token) {
			return fmt.Errorf("element_token must be a snapshot token such as s0000002a:11")
		}
		return nil
	}
	if !hasX {
		return fmt.Errorf("click requires element_token or both x and y with a target")
	}
	_, window := args["window_id"]
	if nested || window || args["scope"] == "desktop" || args["coordinate_frame"] == "desktop" {
		return nil
	}
	return fmt.Errorf("click coordinates require a desktop target or a window_id")
}

func (op operation) validateClickValues(args map[string]any) error {
	for _, key := range clickValueFields {
		shape := op.Arguments[key].desktop
		switch value := args[key].(type) {
		case string:
			allowed, _ := shape["enum"].([]any)
			if key == "button" || key == "delivery_mode" {
				value = strings.ToLower(value)
			}
			if value != "" && !slices.Contains(allowed, any(value)) {
				return fmt.Errorf("invalid %s %q, expected one of %v", key, args[key], allowed)
			}
		case int:
			if bound, ok := shape["minimum"].(json.Number); ok {
				lower, _ := bound.Int64()
				if int64(value) < lower {
					if key != "count" {
						return fmt.Errorf("%s must be at least %d", key, lower)
					}
					value = int(lower)
				}
			}
			if bound, ok := shape["maximum"].(json.Number); ok {
				upper, _ := bound.Int64()
				value = min(value, int(upper))
			}
			// The driver clamps count to its supported press-train range.
			args[key] = value
		}
	}
	return nil
}

// desktopArgumentShape checks types and nested required keys from the pinned schema.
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
