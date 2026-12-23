// Package cua builds and validates CUA desktop tool schemas, targets, and batch step envelopes.
package cua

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

// SchemaFields is a JSON Schema object map.
type SchemaFields = map[string]any

// Linux input schemas from cua-driver 0.73.1's local describe command.
// Embedding them keeps discovery dependable before an isolated desktop has started.
//
//go:embed cua_catalog.json
var cuaCatalog []byte

// RawCatalogJSON returns a copy of the embedded cua-driver schema snapshot.
func RawCatalogJSON() []byte {
	return slices.Clone(cuaCatalog)
}

// ArgDef describes a single CUA operation argument produced by Catalog.
type ArgDef struct {
	Type     string
	Required bool
	Alias    string
	Hidden   bool
	Shape    ArgumentShape
}

// ToolSpec describes a single CUA desktop tool definition.
type ToolSpec struct {
	Name             string
	Description      string
	ReadOnly         bool
	Arguments        map[string]ArgDef
	InputSchema      json.RawMessage
	RunStepsSchema   SchemaFields
	HideFromDescribe bool
	HideFromTools    bool
}

// Selector identifies the target/token selector semantics of a CUA operation.
type Selector uint8

const (
	NoSelector Selector = iota
	ClickSelector
	TargetSelector
	TargetOrTokenSelector
	TokenSelector
)

var flatDesktopTarget = [...]string{"pid", "window_id", "scope"}

var clickValueFields = []string{"button", "coordinate_frame", "delivery_mode", "count", "ui_tree_revision"}

var desktopElementToken = regexp.MustCompile(`^s[0-9a-f]{8}:[0-9]+$`)

var windowTargetSchema = SchemaFields{
	"type": "object", "additionalProperties": false,
	"required": []any{"kind", "pid", "window_id"},
	"properties": SchemaFields{
		"kind":      SchemaFields{"type": "string", "const": "window"},
		"pid":       SchemaFields{"type": "integer", "minimum": 1, "maximum": math.MaxInt32},
		"window_id": SchemaFields{"type": "integer", "minimum": 1},
	},
}

var desktopTargetSchema = SchemaFields{
	"type": "object", "additionalProperties": false,
	"required": []any{"kind", "display_id"},
	"properties": SchemaFields{
		"kind":       SchemaFields{"type": "string", "const": "desktop"},
		"display_id": SchemaFields{"type": "string", "minLength": 1},
	},
}

// Catalog constructs validated ToolSpec entries for the given desktop tool whitelist.
func Catalog(names map[string]bool) ([]ToolSpec, error) {
	var snapshot map[string]struct {
		Description string         `json:"description"`
		Schema      map[string]any `json:"schema"`
	}
	decoder := json.NewDecoder(bytes.NewReader(cuaCatalog))
	decoder.UseNumber()
	if err := decoder.Decode(&snapshot); err != nil {
		return nil, err
	}
	driverSchemas := make(map[string]SchemaFields, len(snapshot))
	for name, entry := range snapshot {
		schema := maps.Clone(entry.Schema)
		rawProps, ok := entry.Schema["properties"].(SchemaFields)
		if !ok {
			return nil, fmt.Errorf("missing properties map for snapshot %s", name)
		}
		schema["properties"] = maps.Clone(rawProps)
		driverSchemas[name] = schema
	}
	ops := make([]ToolSpec, 0, len(snapshot))
	for name, readOnly := range names {
		if name == "desktop_manage" {
			continue
		}
		entry, present := snapshot[strings.TrimPrefix(name, "cua_")]
		if !present || !strings.HasPrefix(name, "cua_") {
			return nil, fmt.Errorf("missing CUA signature for %s", name)
		}
		op, err := buildToolSpec(name, readOnly, entry.Description, entry.Schema, driverSchemas)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	if len(ops) != len(snapshot) {
		return nil, fmt.Errorf("CUA whitelist and schema snapshot differ")
	}
	return ops, nil
}

func buildToolSpec(name string, readOnly bool, description string, schema SchemaFields, driverSchemas map[string]SchemaFields) (ToolSpec, error) {
	switch name {
	case "cua_browser_download", "cua_browser_set_input_files":
		description = "Disabled in the isolated desktop. Browser file transfers are unavailable."
	case "cua_hotkey":
		description = "Press a combination of keys simultaneously, such as Control and C."
	case "cua_list_apps":
		description = "List installed and running Linux applications with their current state."
	}
	op := ToolSpec{
		Name:        name,
		Description: description,
		ReadOnly:    readOnly,
		Arguments:   make(map[string]ArgDef),
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return ToolSpec{}, fmt.Errorf("missing CUA properties for %s", name)
	}
	properties["task_id"] = map[string]any{"type": "string", "description": "Optional harness task association for desktop evidence."}
	properties["intent"] = map[string]any{"type": "string", "description": "Optional human-readable intent explaining why this desktop action is being performed, persisted in desktop evidence."}
	sel := SelectorFor(name)
	for key, raw := range properties {
		shape, ok := raw.(map[string]any)
		if !ok {
			return ToolSpec{}, fmt.Errorf("invalid CUA argument schema for %s.%s", name, key)
		}
		kind, ok := shape["type"].(string)
		if !ok {
			return ToolSpec{}, fmt.Errorf("missing CUA type for %s argument %s", name, key)
		}
		field := ArgDef{Type: kind}
		if kind == "object" || kind == "array" || (sel == ClickSelector && slices.Contains(clickValueFields, key)) {
			field.Shape = ArgumentShape(shape)
		}
		op.Arguments[key] = field
	}
	if required, present := schema["required"]; present {
		keys, ok := required.([]any)
		if !ok {
			return ToolSpec{}, fmt.Errorf("invalid required CUA arguments for %s", name)
		}
		for i, raw := range keys {
			key, ok := raw.(string)
			if !ok {
				return ToolSpec{}, fmt.Errorf("invalid required CUA argument entry for %s", name)
			}
			field, exists := op.Arguments[key]
			if !exists {
				return ToolSpec{}, fmt.Errorf("unknown required argument %q for %s", key, name)
			}
			field.Required = true
			op.Arguments[key] = field
			if key == "session" {
				keys[i] = "session_id"
			}
		}
	}
	if field, exists := op.Arguments["session"]; exists {
		field.Alias = "session"
		op.Arguments["session_id"] = field
		delete(op.Arguments, "session")
		properties["session_id"] = properties["session"]
		delete(properties, "session")
	}
	if NestedTarget(name) {
		for _, key := range flatDesktopTarget {
			if field, exists := op.Arguments[key]; exists {
				if field.Required {
					return ToolSpec{}, fmt.Errorf("required flat CUA target %s for %s", key, name)
				}
				field.Hidden = true
				op.Arguments[key] = field
				delete(properties, key)
			}
		}
		op.Arguments["target"] = ArgDef{Type: "object"}
		properties["target"] = windowTargetSchema
		if !FlatDriverTarget(name) {
			properties["target"] = SchemaFields{"type": "object", "oneOf": targetSchemas(name)}
		}
		if err := addSelectorSchema(&op, schema); err != nil {
			return ToolSpec{}, err
		}
	}
	if name == "cua_click" {
		op.Description = "Click an element token from the current window snapshot or provide both coordinates and an explicit target. Coordinates are window-local unless coordinate_frame is desktop."
	}
	switch name {
	case "cua_double_click", "cua_right_click":
		op.Description += " Use a window target and both x and y for coordinate input. Set coordinate_frame to desktop for absolute desktop coordinates within the selected window."
		cf, ok := properties["coordinate_frame"].(SchemaFields)
		if !ok {
			return ToolSpec{}, fmt.Errorf("missing coordinate_frame schema for %s", name)
		}
		cf["description"] = "Window-local screenshot coordinates by default. Use desktop for absolute desktop coordinates within the selected window."
	case "cua_run_steps":
		if err := configureRunSteps(&op, schema, driverSchemas); err != nil {
			return ToolSpec{}, err
		}
		op.Arguments["observe"] = ArgDef{Type: "boolean|object"}
	}
	if name == "cua_page" || name == "cua_browser_download" || name == "cua_browser_set_input_files" {
		op.HideFromDescribe, op.HideFromTools = true, true
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return ToolSpec{}, fmt.Errorf("marshal CUA schema for %s: %w", name, err)
	}
	op.InputSchema = encoded
	return op, nil
}

// SelectorFor returns the selector classification for a CUA operation name.
func SelectorFor(name string) Selector {
	switch name {
	case "cua_click", "cua_double_click", "cua_right_click":
		return ClickSelector
	case "cua_drag":
		return TargetSelector
	case "cua_hotkey", "cua_press_key", "cua_scroll", "cua_type_text":
		return TargetOrTokenSelector
	case "cua_set_value":
		return TokenSelector
	default:
		return NoSelector
	}
}

// NestedTarget reports whether name uses nested target/token selector validation.
func NestedTarget(name string) bool {
	return SelectorFor(name) != NoSelector
}

// FlatDriverTarget reports whether name forwards window selectors as flat pid/window_id fields to cua-driver.
func FlatDriverTarget(name string) bool {
	switch name {
	case "cua_double_click", "cua_right_click", "cua_set_value":
		return true
	default:
		return false
	}
}

func targetSchemas(name string) []SchemaFields {
	if FlatDriverTarget(name) {
		return []SchemaFields{windowTargetSchema}
	}
	return []SchemaFields{windowTargetSchema, desktopTargetSchema}
}

func addSelectorSchema(op *ToolSpec, schema SchemaFields) error {
	token := SchemaFields{"required": []string{"element_token"}}
	appendRequired := func(field string) error {
		if schema["required"] == nil {
			schema["required"] = []any{field}
			return nil
		}
		req, ok := schema["required"].([]any)
		if !ok {
			return fmt.Errorf("invalid required list for %s", op.Name)
		}
		schema["required"] = append(req, field)
		return nil
	}
	switch SelectorFor(op.Name) {
	case ClickSelector:
		schema["dependentRequired"] = SchemaFields{"x": []string{"y"}, "y": []string{"x"}}
		schema["anyOf"] = []SchemaFields{token, {"required": []string{"target", "x", "y"}}}
	case TargetOrTokenSelector:
		schema["anyOf"] = []SchemaFields{token, {"required": []string{"target"}}}
	case TargetSelector:
		return appendRequired("target")
	case TokenSelector:
		if err := appendRequired("element_token"); err != nil {
			return err
		}
		field := op.Arguments["element_token"]
		field.Required = true
		op.Arguments["element_token"] = field
	}
	return nil
}

// ValidateTarget validates desktop targets, tokens, and click parameters for a CUA operation.
func ValidateTarget(name string, args map[string]any, clickShapes map[string]ArgumentShape) error {
	target, nested := args["target"].(map[string]any)
	if nested {
		for _, key := range flatDesktopTarget {
			if _, present := args[key]; present {
				return fmt.Errorf("supply target or flat selectors, not both (found %s)", key)
			}
		}
		if err := checkDesktopTarget(name, target); err != nil {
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
	switch SelectorFor(name) {
	case ClickSelector:
		if err := validateClickValues(args, clickShapes); err != nil {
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
			if FlatDriverTarget(name) {
				if !nested && !pid {
					return fmt.Errorf("click coordinates require a window target or flat pid")
				}
			} else if !hasTarget && !desktopFrame {
				return fmt.Errorf("click coordinates require a desktop target or a window_id")
			}
		}
	case TargetSelector:
		if !hasTarget {
			return fmt.Errorf("drag requires a target or flat selectors")
		}
	case TargetOrTokenSelector:
		if (name == "cua_press_key" || name == "cua_type_text") && desktopFrame {
			hasTarget = true
		}
		if !hasTarget && !hasToken {
			return fmt.Errorf("requires a target, flat selectors, or element_token")
		}
	}
	if nested && FlatDriverTarget(name) {
		// Forward the window selector in the flat format cua-driver 0.73.1 expects.
		args["pid"], _ = CheckedArgument("integer", target["pid"])
		args["window_id"], _ = CheckedArgument("integer", target["window_id"])
		delete(args, "target")
	}
	return nil
}

func checkDesktopTarget(name string, target map[string]any) error {
	kind, _ := target["kind"].(string)
	for _, branch := range targetSchemas(name) {
		properties, ok := branch["properties"].(SchemaFields)
		if !ok {
			continue
		}
		kindProp, ok := properties["kind"].(SchemaFields)
		if !ok || kind != kindProp["const"] {
			continue
		}
		for key := range target {
			if _, known := properties[key]; !known {
				return fmt.Errorf("unknown field target.%s", key)
			}
		}
		return ArgumentShape(branch).Check("target", target)
	}
	return fmt.Errorf("unsupported target.kind %q", kind)
}

func validateClickValues(args map[string]any, clickShapes map[string]ArgumentShape) error {
	for _, key := range clickValueFields {
		shape := clickShapes[key]
		switch value := args[key].(type) {
		case string:
			allowed, _ := shape["enum"].([]any)
			if key == "button" || key == "delivery_mode" {
				value = strings.ToLower(value)
				args[key] = value
			}
			if value != "" && !slices.Contains(allowed, any(value)) {
				return fmt.Errorf("invalid %s %q, expected one of %v", key, args[key], allowed)
			}
		case int:
			if bound, ok := shape["minimum"].(json.Number); ok {
				lower, err := bound.Int64()
				if err == nil && int64(value) < lower {
					if key != "count" {
						return fmt.Errorf("%s must be at least %d", key, lower)
					}
					value = int(lower)
				}
			}
			if bound, ok := shape["maximum"].(json.Number); ok {
				if upper, err := bound.Int64(); err == nil {
					value = min(value, int(upper))
				}
			}
			// The driver clamps count to its supported press-train range.
			args[key] = value
		}
	}
	return nil
}

// ArgumentShape checks nested JSON-Schema-like argument values safely.
type ArgumentShape map[string]any

// Check validates value against shape at the diagnostic field path.
func (shape ArgumentShape) Check(path string, value any) error {
	if kind, ok := shape["type"].(string); ok {
		checked, valid := CheckedArgument(kind, value)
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
			key, ok := raw.(string)
			if !ok {
				continue
			}
			if _, present := value[key]; !present {
				return fmt.Errorf("%s.%s is required", path, key)
			}
		}
		properties, _ := shape["properties"].(map[string]any)
		for key, field := range value {
			if child, ok := properties[key].(map[string]any); ok {
				if err := ArgumentShape(child).Check(path+"."+key, field); err != nil {
					return err
				}
			} else if shape["additionalProperties"] == false {
				return fmt.Errorf("unknown field %s.%s", path, key)
			}
		}
	case []any:
		if child, ok := shape["items"].(map[string]any); ok {
			for i, item := range value {
				if err := ArgumentShape(child).Check(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CheckedArgument coerces and validates value against a JSON schema type string (including union types like "boolean|object").
func CheckedArgument(kind string, value any) (any, bool) {
	if kinds := strings.Split(kind, "|"); len(kinds) > 1 {
		for _, option := range kinds {
			if checked, ok := CheckedArgument(option, value); ok {
				return checked, true
			}
		}
		return nil, false
	}
	switch kind {
	case "string":
		_, ok := value.(string)
		return value, ok
	case "boolean":
		_, ok := value.(bool)
		return value, ok
	case "integer":
		switch n := value.(type) {
		case int:
			return n, true
		case json.Number:
			i, err := n.Int64()
			return int(i), err == nil && int64(int(i)) == i
		case float64:
			if n >= -math.Exp2(63) && n < math.Exp2(63) && math.Trunc(n) == n {
				i := int64(n)
				return int(i), int64(int(i)) == i
			}
		}
	case "number":
		switch n := value.(type) {
		case json.Number:
			f, err := n.Float64()
			return f, err == nil
		case float64:
			return n, !math.IsInf(n, 0) && !math.IsNaN(n)
		case int:
			return float64(n), true
		}
	case "array":
		_, ok := value.([]any)
		return value, ok
	case "object":
		_, ok := value.(map[string]any)
		return value, ok
	}
	return nil, false
}
