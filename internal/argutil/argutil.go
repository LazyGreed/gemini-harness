package argutil

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Str extracts a string argument with a default fallback.
func Str(args map[string]any, key, def string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return def
}

// ParseStr extracts an optional string argument, returning an error if present with a non-string type.
func ParseStr(args map[string]any, key, def string) (string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def, nil
	}
	v, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return v, nil
}

// Bool extracts a boolean argument with a default fallback.
func Bool(args map[string]any, key string, def bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return def
}

// ParseBool extracts an optional boolean argument, returning an error if present with a non-bool type.
func ParseBool(args map[string]any, key string, def bool) (bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def, nil
	}
	v, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return v, nil
}

// Int extracts a clamped integer argument with a default fallback.
// Supports int, int64, float64, float32, and json.Number.
func Int(args map[string]any, key string, def, lo, hi int) int {
	return int(Int64(args, key, int64(def), int64(lo), int64(hi)))
}

// OptionalInt extracts a clamped integer argument if present and numeric, returning (0, false) otherwise.
// Supports int, int64, int32, float64, float32, and json.Number.
func OptionalInt(args map[string]any, key string, lo, hi int) (int, bool) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false
	}
	n, ok := decodeInt64Lenient(raw, int64(lo), int64(hi))
	if !ok {
		return 0, false
	}
	return int(clampInt64(n, int64(lo), int64(hi))), true
}

// Int64 extracts a clamped int64 argument with a default fallback.
// Supports int, int64, float64, float32, and json.Number.
func Int64(args map[string]any, key string, def, lo, hi int64) int64 {
	v := def
	if n, ok := decodeInt64Lenient(args[key], lo, hi); ok {
		v = n
	}
	return clampInt64(v, lo, hi)
}

// ParseInt extracts a bounded integer argument, rejecting non-integral or out-of-range values.
func ParseInt(args map[string]any, key string, def, lo, hi int) (int, error) {
	n, err := ParseInt64(args, key, int64(def), int64(lo), int64(hi))
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// ParseInt64 extracts a bounded int64 argument, rejecting non-integral or out-of-range values.
func ParseInt64(args map[string]any, key string, def, lo, hi int64) (int64, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		if def < lo || def > hi {
			return 0, fmt.Errorf("%s must be between %d and %d", key, lo, hi)
		}
		return def, nil
	}
	n, err := decodeInt64Strict(raw, key)
	if err != nil {
		return 0, err
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("%s must be between %d and %d", key, lo, hi)
	}
	return n, nil
}

// Float64 extracts a finite float64 argument with a default fallback.
func Float64(args map[string]any, key string, def float64) float64 {
	if f, ok := decodeFloat64(args[key]); ok {
		return f
	}
	return def
}

// Float64Range extracts a clamped finite float64 argument with a default fallback.
func Float64Range(args map[string]any, key string, def, lo, hi float64) float64 {
	v := Float64(args, key, def)
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ParseFloat64 extracts an optional finite float64 argument, returning an error on invalid type or NaN/Inf.
func ParseFloat64(args map[string]any, key string, def float64) (float64, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def, nil
	}
	f, valid := decodeFloat64(raw)
	if !valid {
		return 0, fmt.Errorf("%s must be a finite number", key)
	}
	return f, nil
}

// StrSlice extracts a []string from either []string or []any (ignoring non-string items).
func StrSlice(args map[string]any, key string) []string {
	switch values := args[key].(type) {
	case []string:
		return slices.Clone(values)
	case []any:
		out := make([]string, 0, len(values))
		for _, item := range values {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// ParseStrSlice extracts a []string from []string or []any, rejecting non-array values or non-string items.
func ParseStrSlice(args map[string]any, key string) ([]string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	switch values := raw.(type) {
	case []string:
		return slices.Clone(values), nil
	case []any:
		out := make([]string, 0, len(values))
		for _, item := range values {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s must contain only strings", key)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func decodeInt64Lenient(raw any, lo, hi int64) (int64, bool) {
	switch n := raw.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case float64:
		return floatToClampedInt64(n, lo, hi)
	case float32:
		return floatToClampedInt64(float64(n), lo, hi)
	case json.Number:
		s := strings.TrimSpace(string(n))
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			return v, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return floatToClampedInt64(f, lo, hi)
		}
		return 0, false
	default:
		return 0, false
	}
}

func floatToClampedInt64(f float64, lo, hi int64) (int64, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f <= float64(lo) {
		return lo, true
	}
	if f >= float64(hi) {
		return hi, true
	}
	// Guard against int64(math.MaxInt64) rounding up in float64.
	if f >= math.Exp2(63) {
		return hi, true
	}
	if f < -math.Exp2(63) {
		return lo, true
	}
	return int64(f), true
}

func decodeInt64Strict(raw any, key string) (int64, error) {
	switch n := raw.(type) {
	case int:
		return int64(n), nil
	case int64:
		return n, nil
	case int32:
		return int64(n), nil
	case float64:
		return floatToExactInt64(n, key)
	case float32:
		return floatToExactInt64(float64(n), key)
	case json.Number:
		s := strings.TrimSpace(string(n))
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			return v, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		return floatToExactInt64(f, key)
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}
}

func floatToExactInt64(f float64, key string) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if f >= math.Exp2(63) || f < -math.Exp2(63) {
		return 0, fmt.Errorf("%s is out of int64 range", key)
	}
	v := int64(f)
	if float64(v) != f {
		return 0, fmt.Errorf("%s must be an exact integer", key)
	}
	return v, nil
}

func decodeFloat64(raw any) (float64, bool) {
	var f float64
	switch n := raw.(type) {
	case float64:
		f = n
	case float32:
		f = float64(n)
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case int32:
		f = float64(n)
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return 0, false
		}
		f = parsed
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}
