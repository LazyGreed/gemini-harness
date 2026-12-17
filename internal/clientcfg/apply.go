package clientcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// Apply atomically merges the rendered client configuration into the target's
// JSON or TOML configuration file using internal/safefs. When DryRun is true,
// no directories or files are created or modified.
func Apply(opts ApplyOptions) (ApplyResult, error) {
	r, err := resolveOptions(opts.RenderOptions)
	if err != nil {
		return ApplyResult{}, err
	}
	if !r.info.SupportsApply || r.info.Format == FormatConnector {
		return ApplyResult{}, fmt.Errorf("%w: %s", ErrApplyUnsupported, r.info.Target)
	}

	configPath := resolveConfigPath(r)
	if configPath == "" {
		return ApplyResult{}, fmt.Errorf("%w: no local config path for %s", ErrApplyUnsupported, r.info.Target)
	}

	existing, created, mode, err := readExistingConfig(configPath, r.scope)
	if err != nil {
		return ApplyResult{}, err
	}

	var merged []byte
	switch r.info.Format {
	case FormatJSON:
		merged, err = mergeJSONConfig(existing, r)
	case FormatTOML:
		merged, err = mergeTOMLConfig(existing, r)
	default:
		return ApplyResult{}, fmt.Errorf("unsupported apply format %q", r.info.Format)
	}
	if err != nil {
		return ApplyResult{}, err
	}

	changed := created || !bytes.Equal(existing, merged)
	res := ApplyResult{
		Target:     r.info.Target,
		Transport:  r.transport,
		Scope:      r.scope,
		ConfigPath: configPath,
		DryRun:     opts.DryRun,
		Changed:    changed,
		Created:    created,
		Content:    string(merged),
		Notes:      buildNotes(r),
	}

	if opts.DryRun || !changed {
		return res, nil
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return ApplyResult{}, fmt.Errorf("create config directory %s: %w", filepath.Dir(configPath), err)
	}
	if err := safefs.WriteFileAtomic(configPath, merged, mode); err != nil {
		return ApplyResult{}, fmt.Errorf("write %s atomically: %w", configPath, err)
	}
	return res, nil
}

func readExistingConfig(path string, scope Scope) ([]byte, bool, os.FileMode, error) {
	defaultMode := os.FileMode(0o600)
	if scope == ScopeProject {
		defaultMode = 0o644
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, defaultMode, nil
		}
		return nil, false, defaultMode, fmt.Errorf("stat existing config %s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, defaultMode, fmt.Errorf("read existing config %s: %w", path, err)
	}
	return data, false, info.Mode().Perm(), nil
}

func mergeJSONConfig(existing []byte, r resolvedOptions) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("parse existing JSON config for %s: %w", r.info.Target, err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}

	rootKey := jsonRootKey(r.info.Target, r.scope)
	var servers map[string]any
	if raw, ok := doc[rootKey]; ok && raw != nil {
		cast, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("existing JSON key %q is not an object", rootKey)
		}
		servers = cast
	} else {
		servers = map[string]any{}
	}

	servers[r.serverName] = buildServerEntry(r)
	doc[rootKey] = servers

	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal merged JSON config for %s: %w", r.info.Target, err)
	}
	return append(encoded, '\n'), nil
}

func mergeTOMLConfig(existing []byte, r resolvedOptions) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if _, err := toml.Decode(string(existing), &doc); err != nil {
			return nil, fmt.Errorf("parse existing TOML config for %s: %w", r.info.Target, err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
		if raw, ok := doc["mcp_servers"]; ok && raw != nil {
			if _, ok := raw.(map[string]any); !ok {
				return nil, fmt.Errorf("existing TOML table %q is not a table", "mcp_servers")
			}
		}
	}

	sectionLines, err := renderTOMLServerSection(r.serverName, buildServerEntry(r))
	if err != nil {
		return nil, fmt.Errorf("encode TOML section for %s: %w", r.info.Target, err)
	}

	if len(bytes.TrimSpace(existing)) == 0 {
		return []byte(strings.Join(sectionLines, "\n") + "\n"), nil
	}

	merged := editTOMLServerSection(string(existing), r.serverName, sectionLines)
	var verify map[string]any
	if _, err := toml.Decode(merged, &verify); err != nil {
		// Fall back to full decode/re-encode only for degenerate inputs such as
		// inline tables (`mcp_servers = { ... }`) or dotted keys that conflict
		// with a standard `[mcp_servers.<name>]` table header.
		return mergeTOMLConfigFull(doc, r)
	}
	return []byte(merged), nil
}

func mergeTOMLConfigFull(doc map[string]any, r resolvedOptions) ([]byte, error) {
	var servers map[string]any
	if raw, ok := doc["mcp_servers"]; ok && raw != nil {
		cast, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("existing TOML table %q is not a table", "mcp_servers")
		}
		servers = cast
	} else {
		servers = map[string]any{}
	}

	servers[r.serverName] = buildServerEntry(r)
	doc["mcp_servers"] = servers

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, fmt.Errorf("encode merged TOML config for %s: %w", r.info.Target, err)
	}
	return buf.Bytes(), nil
}

func renderTOMLServerSection(serverName string, entry map[string]any) ([]string, error) {
	return renderTOMLTable([]string{"mcp_servers", serverName}, entry)
}

func renderTOMLTable(path []string, table map[string]any) ([]string, error) {
	scalars := make(map[string]any, len(table))
	subKeys := make([]string, 0)
	for k, v := range table {
		if _, isSub := v.(map[string]any); isSub {
			subKeys = append(subKeys, k)
		} else {
			scalars[k] = v
		}
	}
	sort.Strings(subKeys)

	lines := []string{"[" + formatTOMLPath(path) + "]"}
	if len(scalars) > 0 {
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(scalars); err != nil {
			return nil, err
		}
		body := strings.TrimRight(buf.String(), "\n")
		if body != "" {
			lines = append(lines, strings.Split(body, "\n")...)
		}
	}

	for _, k := range subKeys {
		subMap := table[k].(map[string]any)
		subPath := append(append([]string(nil), path...), k)
		subLines, err := renderTOMLTable(subPath, subMap)
		if err != nil {
			return nil, err
		}
		lines = append(lines, "")
		lines = append(lines, subLines...)
	}
	return lines, nil
}

func formatTOMLPath(path []string) string {
	parts := make([]string, len(path))
	for i, key := range path {
		parts[i] = formatTOMLKey(key)
	}
	return strings.Join(parts, ".")
}

func formatTOMLKey(key string) string {
	if isTOMLBareKey(key) {
		return key
	}
	return strconv.Quote(key)
}

func isTOMLBareKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

type tomlStringState uint8

const (
	tomlStrNone tomlStringState = iota
	tomlStrBasicMulti
	tomlStrLiteralMulti
)

type tomlSection struct {
	start   int
	end     int
	bodyEnd int
	matches bool
}

func editTOMLServerSection(content, serverName string, replacementLines []string) string {
	eol := "\n"
	if strings.Contains(content, "\r\n") {
		eol = "\r\n"
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	lines := strings.Split(norm, "\n")

	var sections []tomlSection
	state := tomlStrNone
	for i, line := range lines {
		if state == tomlStrNone {
			if path, ok := parseTOMLTableHeader(line); ok {
				if len(sections) > 0 {
					sections[len(sections)-1].end = i
				}
				matches := len(path) >= 2 && path[0] == "mcp_servers" && path[1] == serverName
				sections = append(sections, tomlSection{
					start:   i,
					matches: matches,
				})
			}
		}
		state = updateTOMLMultilineState(line, state)
	}
	if len(sections) > 0 {
		sections[len(sections)-1].end = len(lines)
	}

	var matched []tomlSection
	for _, sec := range sections {
		if !sec.matches {
			continue
		}
		bodyEnd := sec.end
		for bodyEnd > sec.start+1 {
			prev := strings.TrimSpace(lines[bodyEnd-1])
			if prev == "" || strings.HasPrefix(prev, "#") {
				bodyEnd--
				continue
			}
			break
		}
		sec.bodyEnd = bodyEnd
		matched = append(matched, sec)
	}

	var out []string
	if len(matched) == 0 {
		out = append(out, lines...)
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, replacementLines...)
	} else {
		out = make([]string, 0, len(lines)+len(replacementLines))
		pos := 0
		for idx, sec := range matched {
			out = append(out, lines[pos:sec.start]...)
			if idx == 0 {
				out = append(out, replacementLines...)
			} else {
				// Collapse redundant blank line left behind when removing a stale sub-table.
				if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" &&
					(sec.bodyEnd >= len(lines) || strings.TrimSpace(lines[sec.bodyEnd]) == "") {
					out = out[:len(out)-1]
				}
			}
			pos = sec.bodyEnd
		}
		out = append(out, lines[pos:]...)
	}

	return strings.Join(out, eol) + eol
}

func parseTOMLTableHeader(line string) ([]string, bool) {
	s := strings.TrimSpace(line)
	if !strings.HasPrefix(s, "[") {
		return nil, false
	}
	isArray := strings.HasPrefix(s, "[[")
	if isArray {
		s = s[2:]
	} else {
		s = s[1:]
	}

	var path []string
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return nil, false
		}
		var key string
		var rest string
		var ok bool
		switch s[0] {
		case '"':
			key, rest, ok = parseTOMLBasicString(s)
		case '\'':
			key, rest, ok = parseTOMLLiteralString(s)
		default:
			key, rest, ok = parseTOMLBareKey(s)
		}
		if !ok {
			return nil, false
		}
		path = append(path, key)
		s = strings.TrimLeft(rest, " \t")
		if strings.HasPrefix(s, ".") {
			s = s[1:]
			continue
		}
		if isArray {
			if !strings.HasPrefix(s, "]]") {
				return nil, false
			}
			s = s[2:]
		} else {
			if !strings.HasPrefix(s, "]") {
				return nil, false
			}
			s = s[1:]
		}
		break
	}
	s = strings.TrimLeft(s, " \t")
	if s != "" && !strings.HasPrefix(s, "#") {
		return nil, false
	}
	return path, len(path) > 0
}

func parseTOMLBasicString(s string) (string, string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", "", false
	}
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			unquoted, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return "", "", false
			}
			return unquoted, s[i+1:], true
		}
	}
	return "", "", false
}

func parseTOMLLiteralString(s string) (string, string, bool) {
	if len(s) < 2 || s[0] != '\'' {
		return "", "", false
	}
	idx := strings.IndexByte(s[1:], '\'')
	if idx < 0 {
		return "", "", false
	}
	return s[1 : 1+idx], s[2+idx:], true
}

func parseTOMLBareKey(s string) (string, string, bool) {
	i := 0
	for i < len(s) {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			break
		}
		i++
	}
	if i == 0 {
		return "", "", false
	}
	return s[:i], s[i:], true
}

func updateTOMLMultilineState(line string, state tomlStringState) tomlStringState {
	for i := 0; i < len(line); {
		switch state {
		case tomlStrBasicMulti:
			if line[i] == '\\' {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], `"""`) {
				state = tomlStrNone
				i += 3
				continue
			}
			i++
		case tomlStrLiteralMulti:
			if strings.HasPrefix(line[i:], `'''`) {
				state = tomlStrNone
				i += 3
				continue
			}
			i++
		default:
			if line[i] == '#' {
				return tomlStrNone
			}
			if strings.HasPrefix(line[i:], `"""`) {
				state = tomlStrBasicMulti
				i += 3
				continue
			}
			if strings.HasPrefix(line[i:], `'''`) {
				state = tomlStrLiteralMulti
				i += 3
				continue
			}
			if line[i] == '"' {
				i++
				for i < len(line) {
					if line[i] == '\\' {
						i += 2
						continue
					}
					if line[i] == '"' {
						i++
						break
					}
					i++
				}
				continue
			}
			if line[i] == '\'' {
				i++
				for i < len(line) && line[i] != '\'' {
					i++
				}
				if i < len(line) {
					i++
				}
				continue
			}
			i++
		}
	}
	return state
}
