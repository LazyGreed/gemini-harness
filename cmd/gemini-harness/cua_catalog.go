package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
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
	driverSchemas := make(map[string]schemaFields, len(snapshot))
	for name, entry := range snapshot {
		schema := maps.Clone(entry.Schema)
		schema["properties"] = maps.Clone(entry.Schema["properties"].(schemaFields))
		driverSchemas[name] = schema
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
			if kind == "object" || kind == "array" || (op.desktopSelector() == clickSelector && slices.Contains(clickValueFields, key)) {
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
			op.Arguments["target"] = argument{Type: "object"}
			properties["target"] = windowTargetSchema
			if !op.flatDriverTarget() {
				properties["target"] = schemaFields{"type": "object", "oneOf": op.desktopTargetSchemas()}
			}
			op.addDesktopSelectorSchema(entry.Schema)
		}
		if name == "cua_click" {
			op.Description = "Click an element token from the current window snapshot or provide both coordinates and an explicit target. Coordinates are window-local unless coordinate_frame is desktop."
		}
		switch name {
		case "cua_double_click", "cua_right_click":
			op.Description += " Use a window target and both x and y for coordinate input. Set coordinate_frame to desktop for absolute desktop coordinates within the selected window."
			properties["coordinate_frame"].(schemaFields)["description"] = "Window-local screenshot coordinates by default. Use desktop for absolute desktop coordinates within the selected window."
		case "cua_run_steps":
			op.configureRunSteps(entry.Schema, driverSchemas)
			op.Arguments["observe"] = argument{Type: "boolean|object"}
		}
		if name == "cua_page" || name == "cua_browser_download" || name == "cua_browser_set_input_files" {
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

var desktopElementToken = regexp.MustCompile(`^s[0-9a-f]{8}:[0-9]+$`)

type desktopSelector uint8

const (
	noDesktopSelector desktopSelector = iota
	clickSelector
	targetSelector
	targetOrTokenSelector
	tokenSelector
)

func (op operation) desktopSelector() desktopSelector {
	switch op.Name {
	case "cua_click", "cua_double_click", "cua_right_click":
		return clickSelector
	case "cua_drag":
		return targetSelector
	case "cua_hotkey", "cua_press_key", "cua_scroll", "cua_type_text":
		return targetOrTokenSelector
	case "cua_set_value":
		return tokenSelector
	default:
		return noDesktopSelector
	}
}

func (op operation) nestedDesktopTarget() bool {
	return op.desktopSelector() != noDesktopSelector
}

func (op operation) flatDriverTarget() bool {
	switch op.Name {
	case "cua_double_click", "cua_right_click", "cua_set_value":
		return true
	default:
		return false
	}
}

var windowTargetSchema = schemaFields{
	"type": "object", "additionalProperties": false,
	"required": []any{"kind", "pid", "window_id"},
	"properties": schemaFields{
		"kind":      schemaFields{"type": "string", "const": "window"},
		"pid":       schemaFields{"type": "integer", "minimum": 1, "maximum": math.MaxInt32},
		"window_id": schemaFields{"type": "integer", "minimum": 1},
	},
}

var desktopTargetSchema = schemaFields{
	"type": "object", "additionalProperties": false,
	"required": []any{"kind", "display_id"},
	"properties": schemaFields{
		"kind":       schemaFields{"type": "string", "const": "desktop"},
		"display_id": schemaFields{"type": "string", "minLength": 1},
	},
}

func (op operation) desktopTargetSchemas() []schemaFields {
	if op.flatDriverTarget() {
		return []schemaFields{windowTargetSchema}
	}
	return []schemaFields{windowTargetSchema, desktopTargetSchema}
}

func (op *operation) addDesktopSelectorSchema(schema schemaFields) {
	token := schemaFields{"required": []string{"element_token"}}
	switch op.desktopSelector() {
	case clickSelector:
		schema["dependentRequired"] = schemaFields{"x": []string{"y"}, "y": []string{"x"}}
		schema["anyOf"] = []schemaFields{token, {"required": []string{"target", "x", "y"}}}
	case targetOrTokenSelector:
		schema["anyOf"] = []schemaFields{token, {"required": []string{"target"}}}
	case targetSelector:
		schema["required"] = append(schema["required"].([]any), "target")
	case tokenSelector:
		schema["required"] = append(schema["required"].([]any), "element_token")
		field := op.Arguments["element_token"]
		field.Required = true
		op.Arguments["element_token"] = field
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
		if err := op.checkDesktopTarget(target); err != nil {
			return err
		}
	}
	_, window := args["window_id"]
	_, pid := args["pid"]
	desktopFrame := args["coordinate_frame"] == "desktop"
	hasTarget := nested || pid || window || args["scope"] == "desktop"
	token, hasToken := args["element_token"].(string)
	if hasToken && !desktopElementToken.MatchString(token) {
		return fmt.Errorf("element_token must be a snapshot token such as s0000002a:11")
	}
	switch op.desktopSelector() {
	case clickSelector:
		if err := op.validateClickValues(args); err != nil {
			return err
		}
		_, hasX := args["x"]
		_, hasY := args["y"]
		if hasX != hasY {
			return fmt.Errorf("click coordinates require both x and y")
		}
		if !hasToken {
			if !hasX {
				return fmt.Errorf("click requires element_token or both x and y with a target")
			}
			if op.flatDriverTarget() {
				if !nested && !pid {
					return fmt.Errorf("click coordinates require a window target or flat pid")
				}
			} else if !hasTarget && !desktopFrame {
				return fmt.Errorf("click coordinates require a desktop target or a window_id")
			}
		}
	case targetSelector:
		if !hasTarget {
			return fmt.Errorf("drag requires a target or flat selectors")
		}
	case targetOrTokenSelector:
		if (op.Name == "cua_press_key" || op.Name == "cua_type_text") && desktopFrame {
			hasTarget = true
		}
		if !hasTarget && !hasToken {
			return fmt.Errorf("requires a target, flat selectors, or element_token")
		}
	}
	if nested && op.flatDriverTarget() {
		// Keep the driver's native aliases and forward their window selector in the format 0.73.1 expects.
		args["pid"], _ = checkedArgument("integer", target["pid"])
		args["window_id"], _ = checkedArgument("integer", target["window_id"])
		delete(args, "target")
	}
	return nil
}

func (op operation) checkDesktopTarget(target map[string]any) error {
	kind, _ := target["kind"].(string)
	for _, branch := range op.desktopTargetSchemas() {
		properties := branch["properties"].(schemaFields)
		if kind != properties["kind"].(schemaFields)["const"] {
			continue
		}
		for key := range target {
			if _, known := properties[key]; !known {
				return fmt.Errorf("unknown field target.%s", key)
			}
		}
		return desktopArgumentShape(branch).check("target", target)
	}
	return fmt.Errorf("unsupported target.kind %q", kind)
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

// desktopArgumentShape checks nested driver arguments and the harness's closed target variants.
type desktopArgumentShape map[string]any

func (shape desktopArgumentShape) check(path string, value any) error {
	if kind, ok := shape["type"].(string); ok {
		checked, valid := checkedArgument(kind, value)
		if !valid {
			return fmt.Errorf("%s must be %s", path, kind)
		}
		value = checked
	}
	switch value := value.(type) {
	case int:
		if lower, ok := shape["minimum"].(int); ok && value < lower {
			return fmt.Errorf("%s must be at least %d", path, lower)
		}
		if upper, ok := shape["maximum"].(int); ok && value > upper {
			return fmt.Errorf("%s must be at most %d", path, upper)
		}
	case string:
		if shape["minLength"] == 1 && value == "" {
			return fmt.Errorf("%s must be a nonempty string", path)
		}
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
