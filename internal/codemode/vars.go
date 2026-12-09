package codemode

import (
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"
)

var (
	exactVarPattern    = regexp.MustCompile(`^\$(?:([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*)|\{([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*)\})$`)
	embeddedVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*)\}|\$([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*)`)
)

// VarStore is a concurrency-safe intermediate variable store for a single Codemode run.
type VarStore struct {
	mu   sync.RWMutex
	data map[string]any
}

// NewVarStore creates a VarStore seeded with an optional initial variable map.
func NewVarStore(initial map[string]any) *VarStore {
	data := make(map[string]any, len(initial))
	for k, v := range initial {
		trimmed := strings.TrimSpace(k)
		if trimmed != "" {
			data[trimmed] = v
		}
	}
	return &VarStore{data: data}
}

// Set binds name to value.
func (s *VarStore) Set(name string, value any) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("variable name is required")
	}
	s.mu.Lock()
	s.data[trimmed] = value
	s.mu.Unlock()
	return nil
}

// Get retrieves a top-level variable by name.
func (s *VarStore) Get(name string) (any, bool) {
	s.mu.RLock()
	val, ok := s.data[strings.TrimSpace(name)]
	s.mu.RUnlock()
	return val, ok
}

// Snapshot returns a shallow copy of all bound variables.
func (s *VarStore) Snapshot() map[string]any {
	s.mu.RLock()
	out := maps.Clone(s.data)
	s.mu.RUnlock()
	if out == nil {
		return map[string]any{}
	}
	return out
}

// LookupPath resolves a dot-separated variable path such as "resp.user.name".
func (s *VarStore) LookupPath(path string) (any, bool) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, false
	}
	parts := strings.Split(trimmed, ".")
	s.mu.RLock()
	cur, ok := s.data[parts[0]]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	for _, seg := range parts[1:] {
		m, isMap := cur.(map[string]any)
		if !isMap {
			return nil, false
		}
		cur, ok = m[seg]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// Interpolate resolves $var and ${var.path} references recursively across strings, slices, and maps.
func (s *VarStore) Interpolate(value any) any {
	switch typed := value.(type) {
	case string:
		return s.interpolateString(typed)
	case map[string]any:
		return s.InterpolateMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = s.Interpolate(item)
		}
		return out
	case []string:
		out := make([]string, len(typed))
		for i, item := range typed {
			resolved := s.interpolateString(item)
			if str, ok := resolved.(string); ok {
				out[i] = str
			} else {
				out[i] = fmt.Sprint(resolved)
			}
		}
		return out
	default:
		return value
	}
}

// InterpolateMap resolves variable references in all values of m, returning a new map.
func (s *VarStore) InterpolateMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = s.Interpolate(v)
	}
	return out
}

func (s *VarStore) interpolateString(raw string) any {
	if !strings.Contains(raw, "$") {
		return raw
	}
	if match := exactVarPattern.FindStringSubmatch(raw); match != nil {
		ref := match[1]
		if ref == "" {
			ref = match[2]
		}
		if val, ok := s.LookupPath(ref); ok {
			return val
		}
		return raw
	}
	return embeddedVarPattern.ReplaceAllStringFunc(raw, func(token string) string {
		sub := embeddedVarPattern.FindStringSubmatch(token)
		if sub == nil {
			return token
		}
		ref := sub[1]
		if ref == "" {
			ref = sub[2]
		}
		val, ok := s.LookupPath(ref)
		if !ok {
			return token
		}
		return fmt.Sprint(val)
	})
}
