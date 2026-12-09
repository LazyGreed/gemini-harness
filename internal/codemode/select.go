package codemode

import (
	"slices"
	"strings"
)

// SelectFields deterministically projects value so only the requested fields are returned.
// Field paths support dot-notation (for example, "meta.status"). If fields is empty, value is returned unchanged.
func SelectFields(value any, fields []string) any {
	cleaned := normalizeFieldPaths(fields)
	if len(cleaned) == 0 {
		return value
	}
	switch typed := value.(type) {
	case map[string]any:
		return projectMap(typed, cleaned)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = SelectFields(item, cleaned)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(typed))
		for i, item := range typed {
			out[i] = projectMap(item, cleaned)
		}
		return out
	default:
		return value
	}
}

func projectMap(src map[string]any, fields []string) map[string]any {
	out := make(map[string]any)
	for _, field := range fields {
		parts := strings.Split(field, ".")
		val, ok := lookupNested(src, parts)
		if !ok {
			continue
		}
		assignNested(out, parts, val)
	}
	return out
}

func lookupNested(src map[string]any, parts []string) (any, bool) {
	var cur any = src
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func assignNested(dst map[string]any, parts []string, val any) {
	cur := dst
	for i := 0; i < len(parts)-1; i++ {
		key := parts[i]
		next, ok := cur[key].(map[string]any)
		if !ok {
			next = make(map[string]any)
			cur[key] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = val
}

func normalizeFieldPaths(fields []string) []string {
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		trimmed := strings.TrimSpace(f)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	slices.Sort(out)
	return out
}
