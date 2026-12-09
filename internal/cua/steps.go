package cua

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/desktop"
)

// The pinned driver's batch_tools.rs and batch_tools/locate.rs define the
// batch envelope. Each action retains the Linux driver signature inside it.
func configureRunSteps(op *ToolSpec, root SchemaFields, driver map[string]SchemaFields) error {
	props, ok := root["properties"].(SchemaFields)
	if !ok {
		return fmt.Errorf("run_steps root schema missing properties")
	}
	def := SchemaFields{}
	root["$defs"] = def
	root["$schema"] = "https://json-schema.org/draft/2020-12/schema"

	name := nullableStepField(SchemaFields{"type": "string", "pattern": `\S`})
	unsigned := SchemaFields{"type": "integer", "minimum": 0}
	timeout := SchemaFields{"type": "integer", "minimum": 0, "maximum": 10000}
	selector := SchemaFields{"app": name, "window": name}
	element := SchemaFields{"role": name, "name": name, "label": name, "nth": nullableStepField(unsigned)}
	checkFields := maps.Clone(selector)
	maps.Copy(checkFields, element)
	checkFields["pid"] = nullableStepField(SchemaFields{"type": "integer"})
	checkFields["window_id"] = nullableStepField(unsigned)
	checkFields["text"] = name
	checkFields["timeout_ms"] = nullableStepField(timeout)
	for _, field := range []string{"value", "value_contains"} {
		checkFields[field] = name
	}
	for _, field := range []string{"enabled", "selected", "gone"} {
		checkFields[field] = nullableStepField(SchemaFields{"type": "boolean"})
	}
	stateFields := stepPresentAny("value", "value_contains", "enabled", "selected")
	identity := stepPresentAny("role", "name", "label")
	check := stepObject(checkFields)
	check["allOf"] = []SchemaFields{
		stepPresentAny("role", "name", "label", "text"),
		stepForbidTogether(stepPresent("name"), stepPresent("label")),
		stepForbidTogether(stateFields, SchemaFields{"required": []string{"gone"}, "properties": SchemaFields{"gone": SchemaFields{"const": true}}}),
		stepForbidTogether(stateFields, SchemaFields{"not": identity}),
	}
	def["check"] = check
	def["expect"] = SchemaFields{"anyOf": []SchemaFields{stepRef("check"), {
		"type": "array", "minItems": 1, "maxItems": 4, "items": stepRef("check"),
	}}}
	def["waitFor"] = nullableStepField(stepRef("check"))
	def["expectCondition"] = nullableStepField(stepRef("expect"))

	rawObserveProps, ok := driver["get_window_state"]["properties"].(SchemaFields)
	if !ok {
		return fmt.Errorf("run_steps driver schema get_window_state missing properties")
	}
	observe := maps.Clone(rawObserveProps)
	delete(observe, "screenshot_out_file")
	sinceSchema, ok := observe["since"].(SchemaFields)
	if !ok {
		return fmt.Errorf("run_steps driver schema get_window_state missing since property")
	}
	observe["since"] = nullableStepField(sinceSchema)
	observe["window_id"] = unsigned
	def["observation"] = stepObject(observe)
	props["observe"] = SchemaFields{
		"anyOf":       []SchemaFields{{"type": "boolean", "const": true}, stepRef("observation")},
		"description": "Read the last window after the batch. true or an empty object observes the inherited window; defaults are since=latest, no screenshot and at most 250 elements. Use since=null for a full read.",
	}
	for _, field := range []string{"app", "window"} {
		props[field] = SchemaFields{"type": "string", "pattern": `\S`, "description": "Default " + field + " selector for steps that name no window."}
	}
	props["window_id"] = unsigned

	common := SchemaFields{
		"wait_for": stepRef("waitFor"), "expect": stepRef("expectCondition"), "timeout_ms": nullableStepField(timeout),
	}
	waitOnly := stepObject(common)
	waitOnly["anyOf"] = []SchemaFields{stepPresent("wait_for"), stepPresent("expect")}
	alternatives := []SchemaFields{waitOnly}
	publicAlternatives := []SchemaFields{waitOnly}
	for _, action := range desktop.RunStepActions() {
		args, err := runStepActionSchema(action, driver[action], selector, element)
		if err != nil {
			return err
		}
		def[action] = args
		tool := SchemaFields{"const": action}

		wrapped := maps.Clone(common)
		wrapped["tool"], wrapped["args"] = tool, stepRef(action)
		shorthand := maps.Clone(common)
		shorthand[action] = stepRef(action)
		flat := maps.Clone(common)
		argProps, ok := args["properties"].(SchemaFields)
		if !ok {
			return fmt.Errorf("run_steps action %s missing properties", action)
		}
		maps.Copy(flat, argProps)
		flat["tool"], flat["args"] = tool, SchemaFields{"type": "null"}
		flatStep := stepObject(flat, append([]string{"tool"}, stepRequired(args)...)...)
		flatStep["allOf"] = args["allOf"]
		if flatStep["allOf"] == nil {
			delete(flatStep, "allOf")
		}
		wrappedObj, shorthandObj := stepObject(wrapped, "tool", "args"), stepObject(shorthand, action)
		alternatives = append(alternatives, wrappedObj, shorthandObj, flatStep)
		publicAlternatives = append(publicAlternatives, wrappedObj, shorthandObj)
	}
	validatorDefs := maps.Clone(def)
	validatorDefs["step"] = SchemaFields{"anyOf": alternatives}
	validatorRoot := maps.Clone(root)
	validatorRoot["$defs"] = validatorDefs
	def["step"] = SchemaFields{"anyOf": publicAlternatives}
	steps, ok := props["steps"].(SchemaFields)
	if !ok {
		return fmt.Errorf("run_steps schema missing steps property")
	}
	steps["items"] = stepRef("step")
	steps["description"] = "Ordered actions and conditions. Each step may use {tool, args}, {tool, ...arguments}, or {action_name: arguments}, with optional wait_for, expect and timeout_ms. A step can also contain only conditions."
	op.Description = "Run up to 64 desktop steps in order, stopping at the first failure. Steps can inherit the window, session and delivery mode. Use wait_for before an action and expect afterward. Set observe to read the final window."
	op.RunStepsSchema = validatorRoot
	return nil
}

func runStepActionSchema(action string, driver, selector, element SchemaFields) (SchemaFields, error) {
	rawProps, ok := driver["properties"].(SchemaFields)
	if !ok {
		return nil, fmt.Errorf("run_steps action %s missing driver properties", action)
	}
	properties := maps.Clone(rawProps)
	maps.Copy(properties, selector)
	properties["window_id"] = SchemaFields{"type": "integer", "minimum": 0}
	var guards []SchemaFields
	if action != "drag" {
		maps.Copy(properties, element)
		guards = append(guards,
			stepForbidTogether(stepPresent("name"), stepPresent("label")),
			stepForbidTogether(stepPresentAny("role", "name", "label"), stepPresentAny("element_token", "x", "y")))
	}
	if action == "double_click" || action == "right_click" {
		cf, ok := properties["coordinate_frame"].(SchemaFields)
		if !ok {
			return nil, fmt.Errorf("run_steps action %s missing coordinate_frame", action)
		}
		cf["description"] = "Window-local screenshot coordinates by default. Use desktop for absolute desktop coordinates within the selected window."
	}
	if properties["target"] != nil || action == "double_click" || action == "right_click" {
		// The driver normalizes these two tagged targets before dispatch, with
		// a uint32 PID and only the primary display in the pinned release.
		window := stepObject(SchemaFields{
			"kind": SchemaFields{"const": "window"}, "pid": SchemaFields{"type": "integer", "minimum": 1, "maximum": math.MaxUint32},
			"window_id": SchemaFields{"type": "integer", "minimum": 1},
		}, "kind", "pid", "window_id")
		display := stepObject(SchemaFields{"kind": SchemaFields{"const": "desktop"}, "display_id": SchemaFields{"const": "primary"}}, "kind", "display_id")
		properties["target"] = SchemaFields{"anyOf": []SchemaFields{window, display}}
		if action == "double_click" || action == "right_click" {
			properties["target"] = window
		}
		guards = append(guards, stepForbidTogether(stepPresent("target"), stepPresentAny("pid", "window_id", "scope", "app", "window", "name", "label", "role")))
	}
	required := stepRequired(driver)
	switch action {
	case "hotkey":
		rawKeys, ok := properties["keys"].(SchemaFields)
		if !ok {
			return nil, fmt.Errorf("run_steps hotkey missing keys schema")
		}
		keys := maps.Clone(rawKeys)
		keys["minItems"] = 1
		properties["keys"] = SchemaFields{"anyOf": []SchemaFields{keys, {"type": "string", "pattern": `[^+\s]`}}}
	case "set_value":
		valSchema, ok := properties["value"].(SchemaFields)
		if !ok {
			return nil, fmt.Errorf("run_steps set_value missing value schema")
		}
		properties["value"] = SchemaFields{"anyOf": []SchemaFields{valSchema, {"type": "number"}}}
	case "scroll":
		delta := SchemaFields{"type": "number"}
		properties["dx"], properties["dy"] = delta, delta
		nonzero := func(field string) SchemaFields {
			return SchemaFields{"required": []string{field}, "properties": SchemaFields{field: SchemaFields{"not": SchemaFields{"const": 0}}}}
		}
		x, y := nonzero("dx"), nonzero("dy")
		guards = append(guards, SchemaFields{"anyOf": []SchemaFields{stepPresent("direction"), {
			"anyOf": []SchemaFields{x, y}, "not": SchemaFields{"allOf": []SchemaFields{x, y}},
		}}})
		required = nil
	}
	args := stepObject(properties, required...)
	if len(guards) > 0 {
		args["allOf"] = guards
	}
	return args, nil
}

func stepObject(properties SchemaFields, required ...string) SchemaFields {
	object := SchemaFields{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) != 0 {
		object["required"] = required
	}
	return object
}

func stepRequired(schema SchemaFields) []string {
	if keys, ok := schema["required"].([]string); ok {
		return keys
	}
	keys, _ := schema["required"].([]any)
	var names []string
	for _, key := range keys {
		if s, ok := key.(string); ok {
			names = append(names, s)
		}
	}
	return names
}

func stepRef(name string) SchemaFields { return SchemaFields{"$ref": "#/$defs/" + name} }

func nullableStepField(field SchemaFields) SchemaFields {
	return SchemaFields{"anyOf": []SchemaFields{field, {"type": "null"}}}
}

func stepPresent(name string) SchemaFields {
	return SchemaFields{"required": []string{name}, "properties": SchemaFields{name: SchemaFields{"not": SchemaFields{"type": "null"}}}}
}

func stepPresentAny(names ...string) SchemaFields {
	branches := make([]SchemaFields, 0, len(names))
	for _, name := range names {
		branches = append(branches, stepPresent(name))
	}
	return SchemaFields{"anyOf": branches}
}

func stepForbidTogether(a, b SchemaFields) SchemaFields {
	return SchemaFields{"not": SchemaFields{"allOf": []SchemaFields{a, b}}}
}

// CheckRunSteps validates cua_run_steps arguments against the compiled JSON Schema 2020-12 envelope.
func CheckRunSteps(root SchemaFields, args map[string]any) error {
	defs, ok := root["$defs"].(SchemaFields)
	if !ok {
		return fmt.Errorf("run_steps schema missing $defs")
	}
	return checkStepSchema(defs, root, "run_steps", args)
}

func checkStepSchema(defs, schema SchemaFields, path string, value any) error {
	if ref, ok := schema["$ref"].(string); ok {
		target, exists := defs[strings.TrimPrefix(ref, "#/$defs/")].(SchemaFields)
		if !exists {
			return fmt.Errorf("%s references unknown definition %s", path, ref)
		}
		return checkStepSchema(defs, target, path, value)
	}
	if kind, ok := schema["type"].(string); ok {
		if kind == "null" {
			if value != nil {
				return fmt.Errorf("%s must be null", path)
			}
		} else if _, valid := CheckedArgument(kind, value); !valid {
			return fmt.Errorf("%s must be %s", path, kind)
		}
	}
	if want, present := schema["const"]; present {
		if _, null := schema["type"]; null && value == nil {
			return nil
		}
		if !stepEqual(value, want) {
			return fmt.Errorf("%s must be %v", path, want)
		}
	}
	if choices, ok := schema["enum"].([]any); ok && !slices.ContainsFunc(choices, func(want any) bool { return stepEqual(value, want) }) {
		return fmt.Errorf("%s must be one of %v", path, choices)
	}
	switch value := value.(type) {
	case map[string]any:
		for _, name := range stepRequired(schema) {
			if _, present := value[name]; !present {
				return fmt.Errorf("%s.%s is required", path, name)
			}
		}
		props, _ := schema["properties"].(SchemaFields)
		for name, field := range value {
			if child, ok := props[name].(SchemaFields); ok {
				if err := checkStepSchema(defs, child, path+"."+name, field); err != nil {
					return err
				}
			} else if schema["additionalProperties"] == false {
				return fmt.Errorf("unknown field %s.%s", path, name)
			}
		}
	case []any:
		if err := checkStepBounds(schema, path, float64(len(value)), "minItems", "maxItems"); err != nil {
			return err
		}
		if child, ok := schema["items"].(SchemaFields); ok {
			for i, item := range value {
				if err := checkStepSchema(defs, child, fmt.Sprintf("%s[%d]", path, i), item); err != nil {
					return err
				}
			}
		}
	case string:
		if pattern, ok := schema["pattern"].(string); ok {
			matches, err := regexp.MatchString(pattern, value)
			if err != nil || !matches {
				return fmt.Errorf("%s must match %s", path, pattern)
			}
		}
	default:
		if number, ok := stepNumber(value); ok {
			if err := checkStepBounds(schema, path, number, "minimum", "maximum"); err != nil {
				return err
			}
		}
	}
	if guards, ok := schema["allOf"].([]SchemaFields); ok {
		for _, guard := range guards {
			if err := checkStepSchema(defs, guard, path, value); err != nil {
				return err
			}
		}
	}
	if forbidden, ok := schema["not"].(SchemaFields); ok && checkStepSchema(defs, forbidden, path, value) == nil {
		return fmt.Errorf("%s contains an invalid field combination", path)
	}
	if choices, ok := schema["anyOf"].([]SchemaFields); ok {
		for _, branch := range choices {
			if checkStepSchema(defs, branch, path, value) == nil {
				return nil
			}
		}
		return fmt.Errorf("%s does not match any supported form", path)
	}
	return nil
}

func checkStepBounds(schema SchemaFields, path string, actual float64, minKey, maxKey string) error {
	if lower, ok := stepNumber(schema[minKey]); ok && actual < lower {
		return fmt.Errorf("%s must satisfy %s %g", path, minKey, lower)
	}
	if upper, ok := stepNumber(schema[maxKey]); ok && actual > upper {
		return fmt.Errorf("%s must satisfy %s %g", path, maxKey, upper)
	}
	return nil
}

func stepNumber(value any) (float64, bool) {
	number, ok := CheckedArgument("number", value)
	if !ok {
		return 0, false
	}
	f, ok := number.(float64)
	return f, ok
}

func stepEqual(value, want any) bool {
	switch want := want.(type) {
	case bool:
		return value == want
	case string:
		return value == want
	case int, json.Number:
		x, xOK := stepNumber(value)
		y, yOK := stepNumber(want)
		return xOK && yOK && x == y
	default:
		return value == nil && want == nil
	}
}
