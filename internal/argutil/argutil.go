package argutil

// Str extracts a string argument with a default fallback.
func Str(args map[string]any, key, def string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return def
}

// Bool extracts a boolean argument with a default fallback.
func Bool(args map[string]any, key string, def bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return def
}

// Int extracts a clamped integer argument with a default fallback.
func Int(args map[string]any, key string, def, lo, hi int) int {
	v := def
	switch n := args[key].(type) {
	case int:
		v = n
	case int64:
		v = int(n)
	case float64:
		v = int(n)
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
