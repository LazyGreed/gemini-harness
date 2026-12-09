//go:build linux

package compute

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

func (e *Engine) isHostMode() bool {
	if e.scoped {
		return false
	}
	mode, _, _, _ := e.Policy()
	return mode == "host"
}

func (e *Engine) isOutsideWorkspace(raw string) bool {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		return true
	}
	if filepath.IsAbs(raw) {
		rel, err := filepath.Rel(e.cfg.Root, filepath.Clean(raw))
		if err != nil {
			return true
		}
		return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	cleaned := filepath.Clean(raw)
	return cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator))
}

func (e *Engine) resolveHostPath(raw string) (string, error) {
	return hostpath.Resolve(e.cfg.Root, raw, true)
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
	if !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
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
	return formatTextFileRead(abs, data, start, limit), nil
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
	q, err := parseFileSearchArgs(a)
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
		if visited >= maxWalkEntries || depth > 64 || len(matches) >= q.limit || remaining <= 0 {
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
				if len(matches) >= q.limit || remaining <= 0 {
					truncated = true
					break
				}
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if q.glob != "" && !matchGlob(q.glob, p) {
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
		if searchFileLines(p, data, q.compiled, q.limit, &matches) {
			truncated = true
		}
		return nil
	}
	if err := walk(abs, 0); err != nil {
		return nil, err
	}
	return buildFileSearchResult(abs, q, matches, truncated), nil
}

func (e *Engine) hostFileChange(ctx context.Context, name, abs string, a *arguments) (any, error) {
	cfg, err := parseFileChangeArgs(name, a)
	if err != nil {
		return nil, err
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, statErr := os.Stat(abs)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && (!created || cfg.editing) {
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
	if cfg.editing || cfg.hasExpected {
		if created {
			return nil, errors.New("optimistic lock failed: file does not exist")
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		if cfg.hasExpected && cfg.expected != digest(data) {
			return nil, errors.New("optimistic lock failed: file SHA-256 changed")
		}
		if cfg.editing && binary(data) {
			return nil, errors.New("cannot edit a binary file")
		}
		original = string(data)
	}
	text := cfg.text
	var count int
	if cfg.editing {
		text, count, err = applyFileEdit(original, cfg.oldText, cfg.text, cfg.replaceAll)
		if err != nil {
			return nil, err
		}
	}
	if cfg.create {
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, err
		}
	}
	if err := safefs.WriteFileAtomic(abs, []byte(text), mode); err != nil {
		return nil, err
	}
	return buildFileChangeResult(abs, original, text, cfg.editing, created, count), nil
}
