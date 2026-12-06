//go:build linux

package compute

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (e *Engine) isHostMode() bool {
	if e.scoped {
		return false
	}
	mode, _, _, _ := e.Policy()
	return mode == "host"
}

func (e *Engine) isOutsideWorkspace(raw string) bool {
	if strings.HasPrefix(raw, "/") || raw == "~" || strings.HasPrefix(raw, "~/") {
		return true
	}
	cleaned := filepath.Clean(raw)
	return cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator))
}

func (e *Engine) resolveHostPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return e.cfg.Root, nil
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	p := raw
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("cannot resolve home directory")
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.cfg.Root, p)
	}
	p = filepath.Clean(p)
	harnessDir := filepath.Join(e.cfg.Root, ".harness")
	if p == harnessDir || strings.HasPrefix(p, harnessDir+string(filepath.Separator)) {
		return "", errors.New("path cannot access protected .harness directory")
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		if resolved == harnessDir || strings.HasPrefix(resolved, harnessDir+string(filepath.Separator)) {
			return "", errors.New("path symlink targets protected .harness directory")
		}
	}
	return p, nil
}

func (e *Engine) hostFileRead(abs string, start, limit int) (any, error) {
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		all, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		truncated := len(all) > maxListEntries
		if truncated {
			all = all[:maxListEntries]
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].IsDir() != all[j].IsDir() {
				return all[i].IsDir()
			}
			return strings.ToLower(all[i].Name()) < strings.ToLower(all[j].Name())
		})
		entries := make([]map[string]any, 0, len(all))
		for _, child := range all {
			entries = append(entries, entry(abs, child))
		}
		return map[string]any{"path": abs, "type": "directory", "entries": entries, "total_entries": len(entries), "truncated": truncated}, nil
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := readBounded(f, maxFileSize)
	if err != nil {
		return nil, err
	}
	sum := digest(data)
	if binary(data) {
		return map[string]any{"path": abs, "type": "binary", "is_binary": true, "size_bytes": len(data), "sha256": sum,
			"error": "Binary file cannot be read as UTF-8 text"}, nil
	}
	lines := make([]string, 0)
	total, outputSize := 0, 0
	truncated := false
	for rest := string(data); rest != ""; {
		line, _, more := takeLine(rest)
		rest = more
		total++
		if total < start || len(lines) == limit || truncated {
			continue
		}
		prefix := strconv.Itoa(total) + ": "
		allowed := maxFileOutput - outputSize - len(prefix) - 1
		if allowed < 0 || (len(lines) > 0 && len(line) > allowed) {
			truncated = true
			continue
		}
		clipped := clip(line, allowed)
		lines = append(lines, prefix+clipped)
		outputSize += len(prefix) + len(clipped) + 1
		truncated = len(clipped) < len(line)
	}
	end := start + len(lines) - 1
	var next any
	if end < total {
		next = end + 1
	}
	return map[string]any{"path": abs, "type": "file", "is_binary": false, "sha256": sum, "size_bytes": len(data),
		"start_line": start, "end_line": end, "total_lines": total, "next_start_line": next,
		"content": strings.Join(lines, "\n"), "truncated": truncated}, nil
}

func (e *Engine) hostFileTree(ctx context.Context, abs string, maxDepth, limit int) (any, error) {
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return nil, errors.New("path must be an existing directory")
	}
	entries := make([]map[string]any, 0)
	lines := []string{abs + "/"}
	truncated := false
	harnessDir := filepath.Join(e.cfg.Root, ".harness")
	var walk func(string, int, string) error
	walk = func(dir string, depth int, prefix string) error {
		if err := ctx.Err(); err != nil || depth > maxDepth {
			return err
		}
		all, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		children := all[:0]
		for _, ch := range all {
			name := ch.Name()
			full := filepath.Join(dir, name)
			if full == harnessDir || name == ".git" || name == ".venv" || name == "__pycache__" || name == "node_modules" {
				continue
			}
			children = append(children, ch)
		}
		sort.Slice(children, func(i, j int) bool {
			if children[i].IsDir() != children[j].IsDir() {
				return children[i].IsDir()
			}
			return strings.ToLower(children[i].Name()) < strings.ToLower(children[j].Name())
		})
		for i, child := range children {
			if len(entries) >= limit {
				truncated = true
				return nil
			}
			item := entry(dir, child)
			item["depth"] = depth
			entries = append(entries, item)
			branch, indent := "├── ", "│   "
			if i == len(children)-1 {
				branch, indent = "└── ", "    "
			}
			label := child.Name()
			if child.IsDir() {
				label += "/"
			}
			lines = append(lines, prefix+branch+label)
			if child.IsDir() && depth < maxDepth {
				if err := walk(filepath.Join(dir, child.Name()), depth+1, prefix+indent); err != nil || truncated {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(abs, 1, ""); err != nil {
		return nil, err
	}
	if truncated {
		lines = append(lines, "... [truncated]")
	}
	return map[string]any{"root": abs, "max_depth": maxDepth, "count": len(entries), "truncated": truncated,
		"entries": entries, "tree": strings.Join(lines, "\n")}, nil
}

func (e *Engine) hostFileSearch(ctx context.Context, abs string, a *arguments) (any, error) {
	pattern := a.required("pattern")
	regex := a.boolean("regex", false)
	glob := a.str("glob", "")
	limit := a.integer("max_results", 50, 1, maxListEntries)
	if a.err != nil {
		return nil, a.err
	}
	if pattern == "" || len(pattern) > 4096 {
		return nil, errors.New("pattern must contain 1 to 4096 bytes")
	}
	expr := pattern
	if !regex {
		expr = regexp.QuoteMeta(pattern)
	}
	compiled, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	matches := make([]map[string]any, 0)
	visited, remaining := 0, maxSearchBytes
	truncated := false
	harnessDir := filepath.Join(e.cfg.Root, ".harness")

	var walk func(string, int) error
	walk = func(p string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if visited >= maxWalkEntries || depth > 64 || len(matches) >= limit || remaining <= 0 {
			truncated = true
			return nil
		}
		if p == harnessDir || strings.HasPrefix(p, harnessDir+string(filepath.Separator)) {
			return nil
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil
		}
		visited++
		if info.IsDir() {
			all, err := os.ReadDir(p)
			if err != nil {
				return nil
			}
			for _, ch := range all {
				name := ch.Name()
				if name == ".git" || name == ".venv" || name == "__pycache__" || name == "node_modules" {
					continue
				}
				if err := walk(filepath.Join(p, name), depth+1); err != nil {
					return err
				}
				if len(matches) >= limit || remaining <= 0 {
					truncated = true
					break
				}
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if glob != "" && !matchGlob(glob, p) {
			return nil
		}
		if info.Size() > int64(min(remaining, maxFileSize)) {
			truncated = true
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		data, err := readBounded(f, min(remaining, maxFileSize))
		f.Close()
		if err != nil {
			return nil
		}
		remaining -= len(data)
		if binary(data) {
			return nil
		}
		for lineNo, rest := 1, string(data); rest != ""; lineNo++ {
			line, _, more := takeLine(rest)
			rest = more
			if found := compiled.FindStringIndex(line); found != nil {
				matches = append(matches, map[string]any{"path": p, "line": lineNo, "column": found[0] + 1, "text": clip(line, 4096)})
				if len(matches) == limit {
					truncated = true
					break
				}
			}
		}
		return nil
	}
	if err := walk(abs, 0); err != nil {
		return nil, err
	}
	var globResult any
	if a.values["glob"] != nil {
		globResult = glob
	}
	return map[string]any{"root": abs, "pattern": pattern, "regex": regex, "glob": globResult,
		"count": len(matches), "truncated": truncated, "matches": matches}, nil
}

func (e *Engine) hostFileChange(ctx context.Context, name, abs string, a *arguments) (any, error) {
	editing := name == "file_edit"
	var text, oldText string
	var create, replaceAll bool
	if editing {
		oldText, text = a.required("old_text"), a.required("new_text")
		replaceAll = a.boolean("replace_all", false)
	} else {
		text = a.required("content")
		create = a.boolean("create_parents", true)
	}
	expected := a.str("expected_sha256", "")
	if a.err != nil {
		return nil, a.err
	}
	if len(text) > maxFileSize || len(oldText) > maxFileSize || !utf8.ValidString(text) {
		return nil, errors.New("file content must be bounded UTF-8 text")
	}
	if editing && oldText == "" {
		return nil, errors.New("old_text must not be empty")
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, statErr := os.Stat(abs)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && (!created || editing) {
		return nil, statErr
	}
	mode := os.FileMode(0644)
	var original string
	if !created {
		if info.IsDir() {
			return nil, errors.New("target path is a directory")
		}
		mode = info.Mode().Perm()
	}
	if editing || a.values["expected_sha256"] != nil {
		if created {
			return nil, errors.New("optimistic lock failed: file does not exist")
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		if a.values["expected_sha256"] != nil && expected != digest(data) {
			return nil, errors.New("optimistic lock failed: file SHA-256 changed")
		}
		if editing && binary(data) {
			return nil, errors.New("cannot edit a binary file")
		}
		original = string(data)
	}
	var count int
	if editing {
		count = strings.Count(original, oldText)
		if count == 0 {
			return nil, errors.New("old_text not found")
		}
		if count > 1 && !replaceAll {
			return nil, fmt.Errorf("old_text matched %d occurrences; set replace_all or provide more context", count)
		}
		text = strings.ReplaceAll(original, oldText, text)
	}
	parentDir := filepath.Dir(abs)
	if create {
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			return nil, err
		}
	}
	tmp, err := os.CreateTemp(parentDir, ".gemini-harness-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	result := map[string]any{"path": abs, "sha256": digest([]byte(text)), "bytes": len(text)}
	if editing {
		diff := unifiedDiff(abs, original, text)
		result["replacements"] = count
		result["diff"] = clip(diff, maxFileOutput)
		result["diff_truncated"] = len(diff) > maxFileOutput
	} else {
		result["created"] = created
	}
	return result, nil
}
