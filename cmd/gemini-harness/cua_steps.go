package main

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
func (op *operation) configureRunSteps(root schemaFields, driver map[string]schemaFields) {
	props := root["properties"].(schemaFields)
	def := schemaFields{}
	root["$defs"] = def
	root["$schema"] = "https://json-schema.org/draft/2020-12/schema"

	name := nullableStepField(schemaFields{"type": "string", "pattern": `\S`})
	unsigned := schemaFields{"type": "integer", "minimum": 0}
	timeout := schemaFields{"type": "integer", "minimum": 0, "maximum": 10000}
	selector := schemaFields{"app": name, "window": name}
	element := schemaFields{"role": name, "name": name, "label": name, "nth": nullableStepField(unsigned)}
	checkFields := maps.Clone(selector)
	maps.Copy(checkFields, element)
	checkFields["pid"] = nullableStepField(schemaFields{"type": "integer"})
	checkFields["window_id"] = nullableStepField(unsigned)
	checkFields["text"] = name
	checkFields["timeout_ms"] = nullableStepField(timeout)
	for _, field := range []string{"value", "value_contains"} {
		checkFields[field] = name
	}
	for _, field := range []string{"enabled", "selected", "gone"} {
		checkFields[field] = nullableStepField(schemaFields{"type": "boolean"})
	}
	stateFields := stepPresentAny("value", "value_contains", "enabled", "selected")
	identity := stepPresentAny("role", "name", "label")
	check := stepObject(checkFields)
	check["allOf"] = []schemaFields{
		stepPresentAny("role", "name", "label", "text"),
		stepForbidTogether(stepPresent("name"), stepPresent("label")),
		stepForbidTogether(stateFields, schemaFields{"required": []string{"gone"}, "properties": schemaFields{"gone": schemaFields{"const": true}}}),
		stepForbidTogether(stateFields, schemaFields{"not": identity}),
	}
	def["check"] = check
	def["expect"] = schemaFields{"anyOf": []schemaFields{stepRef("check"), {
		"type": "array", "minItems": 1, "maxItems": 4, "items": stepRef("check"),
	}}}
	def["waitFor"] = nullableStepField(stepRef("check"))
	def["expectCondition"] = nullableStepField(stepRef("expect"))

	observe := maps.Clone(driver["get_window_state"]["properties"].(schemaFields))
	delete(observe, "screenshot_out_file")
	observe["since"] = nullableStepField(observe["since"].(schemaFields))
	observe["window_id"] = unsigned
	def["observation"] = stepObject(observe)
	props["observe"] = schemaFields{
		"anyOf":       []schemaFields{{"type": "boolean", "const": true}, stepRef("observation")},
		"description": "Read the last window after the batch. true or an empty object observes the inherited window; defaults are since=latest, no screenshot and at most 250 elements. Use since=null for a full read.",
	}
	for _, field := range []string{"app", "window"} {
		props[field] = schemaFields{"type": "string", "pattern": `\S`, "description": "Default " + field + " selector for steps that name no window."}
	}
	props["window_id"] = unsigned

	common := schemaFields{
		"wait_for": stepRef("waitFor"), "expect": stepRef("expectCondition"), "timeout_ms": nullableStepField(timeout),
	}
	waitOnly := stepObject(common)
	waitOnly["anyOf"] = []schemaFields{stepPresent("wait_for"), stepPresent("expect")}
	alternatives := []schemaFields{waitOnly}
	publicAlternatives := []schemaFields{waitOnly}
	for _, action := range desktop.RunStepActions() {
		args := runStepActionSchema(action, driver[action], selector, element)
		def[action] = args
		tool := schemaFields{"const": action}

		wrapped := maps.Clone(common)
		wrapped["tool"], wrapped["args"] = tool, stepRef(action)
		shorthand := maps.Clone(common)
		shorthand[action] = stepRef(action)
		flat := maps.Clone(common)
		maps.Copy(flat, args["properties"].(schemaFields))
		flat["tool"], flat["args"] = tool, schemaFields{"type": "null"}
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
	validatorDefs["step"] = schemaFields{"anyOf": alternatives}
	validatorRoot := maps.Clone(root)
	validatorRoot["$defs"] = validatorDefs
	def["step"] = schemaFields{"anyOf": publicAlternatives}
	steps := props["steps"].(schemaFields)
	steps["items"] = stepRef("step")
	steps["description"] = "Ordered actions and conditions. Each step may use {tool, args}, {tool, ...arguments}, or {action_name: arguments}, with optional wait_for, expect and timeout_ms. A step can also contain only conditions."
	op.Description = "Run up to 64 desktop steps in order, stopping at the first failure. Steps can inherit the window, session and delivery mode. Use wait_for before an action and expect afterward. Set observe to read the final window."
	op.runStepsSchema = validatorRoot
}

func runStepActionSchema(action string, driver, selector, element schemaFields) schemaFields {
	properties := maps.Clone(driver["properties"].(schemaFields))
	maps.Copy(properties, selector)
	properties["window_id"] = schemaFields{"type": "integer", "minimum": 0}
	var guards []schemaFields
	if action != "drag" {
		maps.Copy(properties, element)
		guards = append(guards,
			stepForbidTogether(stepPresent("name"), stepPresent("label")),
			stepForbidTogether(stepPresentAny("role", "name", "label"), stepPresentAny("element_token", "x", "y")))
	}
	if action == "double_click" || action == "right_click" {
		properties["coordinate_frame"].(schemaFields)["description"] = "Window-local screenshot coordinates by default. Use desktop for absolute desktop coordinates within the selected window."
	}
	if properties["target"] != nil || action == "double_click" || action == "right_click" {
		// The driver normalizes these two tagged targets before dispatch, with
		// a uint32 PID and only the primary display in the pinned release.
		window := stepObject(schemaFields{
			"kind": schemaFields{"const": "window"}, "pid": schemaFields{"type": "integer", "minimum": 1, "maximum": math.MaxUint32},
			"window_id": schemaFields{"type": "integer", "minimum": 1},
		}, "kind", "pid", "window_id")
		display := stepObject(schemaFields{"kind": schemaFields{"const": "desktop"}, "display_id": schemaFields{"const": "primary"}}, "kind", "display_id")
		properties["target"] = schemaFields{"anyOf": []schemaFields{window, display}}
		if action == "double_click" || action == "right_click" {
			properties["target"] = window
		}
		guards = append(guards, stepForbidTogether(stepPresent("target"), stepPresentAny("pid", "window_id", "scope", "app", "window", "name", "label", "role")))
	}
	// Batch parsing rewrites a single hotkey to a key press. Linux also
	// accepts a numeric SetValue, converting it to a string before dispatch.
	required := stepRequired(driver)
	switch action {
	case "hotkey":
		keys := maps.Clone(properties["keys"].(schemaFields))
		keys["minItems"] = 1
		properties["keys"] = schemaFields{"anyOf": []schemaFields{keys, {"type": "string", "pattern": `[^+\s]`}}}
	case "set_value":
		properties["value"] = schemaFields{"anyOf": []schemaFields{properties["value"].(schemaFields), {"type": "number"}}}
	case "scroll":
		// The driver also converts a single signed wheel delta into a direction.
		delta := schemaFields{"type": "number"}
		properties["dx"], properties["dy"] = delta, delta
		nonzero := func(field string) schemaFields {
			return schemaFields{"required": []string{field}, "properties": schemaFields{field: schemaFields{"not": schemaFields{"const": 0}}}}
		}
		x, y := nonzero("dx"), nonzero("dy")
		guards = append(guards, schemaFields{"anyOf": []schemaFields{stepPresent("direction"), {
			"anyOf": []schemaFields{x, y}, "not": schemaFields{"allOf": []schemaFields{x, y}},
		}}})
		required = nil
	}
	args := stepObject(properties, required...)
	if len(guards) > 0 {
		args["allOf"] = guards
	}
	return args
}

func stepObject(properties schemaFields, required ...string) schemaFields {
	object := schemaFields{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) != 0 {
		object["required"] = required
	}
	return object
}

func stepRequired(schema schemaFields) []string {
	if keys, ok := schema["required"].([]string); ok {
		return keys
	}
	keys, _ := schema["required"].([]any) // Unmodified driver schema.
	var names []string
	for _, key := range keys {
		names = append(names, key.(string))
	}
	return names
}

func stepRef(name string) schemaFields { return schemaFields{"$ref": "#/$defs/" + name} }

func nullableStepField(field schemaFields) schemaFields {
	return schemaFields{"anyOf": []schemaFields{field, {"type": "null"}}}
}

func stepPresent(name string) schemaFields {
	return schemaFields{"required": []string{name}, "properties": schemaFields{name: schemaFields{"not": schemaFields{"type": "null"}}}}
}

func stepPresentAny(names ...string) schemaFields {
	branches := make([]schemaFields, 0, len(names))
	for _, name := range names {
		branches = append(branches, stepPresent(name))
	}
	return schemaFields{"anyOf": branches}
}

func stepForbidTogether(a, b schemaFields) schemaFields {
	return schemaFields{"not": schemaFields{"allOf": []schemaFields{a, b}}}
}

func checkRunSteps(root schemaFields, args map[string]any) error {
	return checkStepSchema(root["$defs"].(schemaFields), root, "run_steps", args)
}

// Check the schema keywords used above and in the pinned action properties.
// Validate all steps at bind time, before even the first gateway batch call.
func checkStepSchema(defs, schema schemaFields, path string, value any) error {
	if ref, ok := schema["$ref"].(string); ok {
		return checkStepSchema(defs, defs[strings.TrimPrefix(ref, "#/$defs/")].(schemaFields), path, value)
	}
	if kind, ok := schema["type"].(string); ok {
		if kind == "null" {
			if value != nil {
				return fmt.Errorf("%s must be null", path)
			}
		} else if _, valid := checkedArgument(kind, value); !valid {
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
		props, _ := schema["properties"].(schemaFields)
		for name, field := range value {
			if child, ok := props[name].(schemaFields); ok {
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
		if child, ok := schema["items"].(schemaFields); ok {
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
	if guards, ok := schema["allOf"].([]schemaFields); ok {
		for _, guard := range guards {
			if err := checkStepSchema(defs, guard, path, value); err != nil {
				return err
			}
		}
	}
	if forbidden, ok := schema["not"].(schemaFields); ok && checkStepSchema(defs, forbidden, path, value) == nil {
		return fmt.Errorf("%s contains an invalid field combination", path)
	}
	if choices, ok := schema["anyOf"].([]schemaFields); ok {
		for _, branch := range choices {
			if checkStepSchema(defs, branch, path, value) == nil {
				return nil
			}
		}
		return fmt.Errorf("%s does not match any supported form", path)
	}
	return nil
}

func checkStepBounds(schema schemaFields, path string, actual float64, minKey, maxKey string) error {
	if lower, ok := stepNumber(schema[minKey]); ok && actual < lower {
		return fmt.Errorf("%s must satisfy %s %g", path, minKey, lower)
	}
	if upper, ok := stepNumber(schema[maxKey]); ok && actual > upper {
		return fmt.Errorf("%s must satisfy %s %g", path, maxKey, upper)
	}
	return nil
}

func stepNumber(value any) (float64, bool) {
	number, ok := checkedArgument("number", value)
	if !ok {
		return 0, false
	}
	return number.(float64), true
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
