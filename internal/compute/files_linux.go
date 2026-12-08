package compute

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	maxListEntries = 10000
	maxWalkEntries = 100000
	maxSearchBytes = 64 << 20
	maxFileOutput  = 1 << 20
)

func (e *Engine) fileCall(ctx context.Context, name string, a *arguments) (any, error) {
	path := a.str("path", ".")
	if name != "file_search" && name != "file_tree" {
		path = a.required("path")
	}
	if a.err != nil {
		return nil, a.err
	}
	if e.isHostMode() && e.isOutsideWorkspace(path) {
		abs, err := e.resolveHostPath(path)
		if err != nil {
			return nil, err
		}
		switch name {
		case "file_read":
			start, limit, err := fileReadRange(a)
			if err != nil {
				return nil, err
			}
			return e.hostFileRead(abs, start, limit)
		case "file_tree":
			depth := a.integer("max_depth", 3, 0, 64)
			limit := a.integer("max_entries", 200, 1, maxListEntries)
			if a.err != nil {
				return nil, a.err
			}
			return e.hostFileTree(ctx, abs, depth, limit)
		case "file_search":
			return e.hostFileSearch(ctx, abs, a)
		default:
			return e.hostFileChange(ctx, name, abs, a)
		}
	}
	rel, err := e.relative(path)
	if err != nil {
		return nil, err
	}
	switch name {
	case "file_read":
		start, limit, err := fileReadRange(a)
		if err != nil {
			return nil, err
		}
		return e.fileRead(rel, start, limit)
	case "file_tree":
		depth := a.integer("max_depth", 3, 0, 64)
		limit := a.integer("max_entries", 200, 1, maxListEntries)
		if a.err != nil {
			return nil, a.err
		}
		return e.fileTree(ctx, rel, depth, limit)
	case "file_search":
		return e.fileSearch(ctx, rel, a)
	default:
		return e.fileChange(ctx, name, rel, a)
	}
}

func fileReadRange(a *arguments) (int, int, error) {
	start := a.integer("start_line", 1, 1, 1<<30)
	limit := a.integer("max_lines", 200, 1, maxListEntries)
	hasMaxLines := a.values["max_lines"] != nil
	hasEndLine := a.values["end_line"] != nil
	var endLine int
	if hasEndLine {
		endLine = a.integer("end_line", start, 1, 1<<30)
	}
	if a.err != nil {
		return 0, 0, a.err
	}
	if hasEndLine {
		if endLine < start {
			return 0, 0, errors.New("end_line must be >= start_line")
		}
		endLimit := min(endLine-start+1, maxListEntries)
		if hasMaxLines {
			limit = min(limit, endLimit)
		} else {
			limit = endLimit
		}
	}
	return start, limit, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func binary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 || !utf8.Valid(data)
}

// Preserve the line breaks used by Python splitlines, including CRLF.
func takeLine(text string) (line, ending, rest string) {
	idx := strings.IndexAny(text, "\n\r\v\f\x1c\x1d\x1e\u0085\u2028\u2029")
	if idx < 0 {
		return text, "", ""
	}
	_, size := utf8.DecodeRuneInString(text[idx:])
	end := idx + size
	if text[idx] == '\r' && end < len(text) && text[end] == '\n' {
		end++
	}
	return text[:idx], text[idx:end], text[end:]
}

func (e *Engine) fileRead(rel string, start, limit int) (any, error) {
	file, info, err := e.openPath(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info.IsDir() {
		children, truncated, err := directoryEntries(file, rel, false)
		if err != nil {
			return nil, err
		}
		entries := make([]map[string]any, 0, len(children))
		for _, child := range children {
			entries = append(entries, entry(rel, child))
		}
		return map[string]any{"path": rel, "type": "directory", "entries": entries, "total_entries": len(entries), "truncated": truncated}, nil
	}
	data, err := readBounded(file, maxFileSize)
	if err != nil {
		return nil, err
	}
	sum := digest(data)
	if binary(data) {
		return map[string]any{"path": rel, "type": "binary", "is_binary": true, "size_bytes": len(data), "sha256": sum,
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
	return map[string]any{"path": rel, "type": "file", "is_binary": false, "sha256": sum, "size_bytes": len(data),
		"start_line": start, "end_line": end, "total_lines": total, "next_start_line": next,
		"content": strings.Join(lines, "\n"), "truncated": truncated}, nil
}

func directoryEntries(dir *os.File, rel string, tree bool) ([]os.DirEntry, bool, error) {
	all, err := dir.ReadDir(maxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	truncated := len(all) > maxListEntries
	entries := all[:0]
	for _, child := range all[:min(len(all), maxListEntries)] {
		name := child.Name()
		if protected(filepath.Join(rel, name)) || tree && (name == ".git" || name == ".venv" || name == "__pycache__") {
			continue
		}
		entries = append(entries, child)
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.IsDir() != b.IsDir() {
			return a.IsDir()
		}
		if lowerA, lowerB := strings.ToLower(a.Name()), strings.ToLower(b.Name()); lowerA != lowerB {
			return lowerA < lowerB
		}
		return a.Name() < b.Name()
	})
	return entries, truncated, nil
}

func entry(rel string, child os.DirEntry) map[string]any {
	kind := "file"
	if child.IsDir() {
		kind = "dir"
	} else if child.Type()&os.ModeSymlink != 0 {
		kind = "symlink"
	}
	return map[string]any{"path": filepath.Join(rel, child.Name()), "name": child.Name(), "type": kind}
}

func (e *Engine) fileTree(ctx context.Context, rel string, maxDepth, limit int) (any, error) {
	root, err := e.openDir(rel, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries := make([]map[string]any, 0)
	lines := []string{rel + "/"}
	truncated := false
	var walk func(*os.File, string, int, string) error
	walk = func(dir *os.File, path string, depth int, prefix string) error {
		if err := ctx.Err(); err != nil || depth > maxDepth {
			return err
		}
		children, omitted, err := directoryEntries(dir, path, true)
		if err != nil {
			return err
		}
		for i, child := range children {
			if len(entries) >= limit {
				truncated = true
				return nil
			}
			item := entry(path, child)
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
			if !child.IsDir() || depth == maxDepth {
				continue
			}
			next, err := e.openDir(item["path"].(string), false)
			if err != nil {
				continue
			}
			err = walk(next, item["path"].(string), depth+1, prefix+indent)
			next.Close()
			if err != nil || truncated {
				return err
			}
		}
		truncated = omitted
		return nil
	}
	if err := walk(root, rel, 1, ""); err != nil {
		return nil, err
	}
	if truncated {
		lines = append(lines, "... [truncated]")
	}
	return map[string]any{"root": rel, "max_depth": maxDepth, "count": len(entries), "truncated": truncated,
		"entries": entries, "tree": strings.Join(lines, "\n")}, nil
}

func (e *Engine) fileSearch(ctx context.Context, rel string, a *arguments) (any, error) {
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
	if len(glob) > 4096 {
		return nil, errors.New("glob exceeds 4096 bytes")
	}
	if _, err := filepath.Match(glob, ""); err != nil {
		return nil, fmt.Errorf("invalid glob: %w", err)
	}
	expression := pattern
	if !regex {
		expression = regexp.QuoteMeta(pattern)
	}
	compiled, err := regexp.Compile(expression)
	if err != nil {
		return nil, err
	}
	root, rootInfo, err := e.openPath(rel)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	matches := make([]map[string]any, 0)
	visited, remaining := 0, maxSearchBytes
	truncated := false
	var walk func(*os.File, os.FileInfo, string, int) error
	walk = func(file *os.File, info os.FileInfo, path string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if visited >= maxWalkEntries || depth > 64 {
			truncated = true
			return nil
		}
		visited++
		if info.IsDir() {
			children, omitted, err := directoryEntries(file, path, true)
			if err != nil {
				return err
			}
			for _, child := range children {
				if len(matches) >= limit || remaining <= 0 || visited >= maxWalkEntries {
					truncated = true
					break
				}
				next, nextInfo, err := e.openNode(file, child.Name())
				if err != nil {
					continue
				}
				err = walk(next, nextInfo, filepath.Join(path, child.Name()), depth+1)
				next.Close()
				if err != nil {
					return err
				}
			}
			truncated = truncated || omitted
			return nil
		}
		if glob != "" && !matchGlob(glob, path) {
			return nil
		}
		if info.Size() > int64(min(remaining, maxFileSize)) {
			truncated = true
			return nil
		}
		data, err := readBounded(file, min(remaining, maxFileSize))
		if err != nil {
			truncated = true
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
				matches = append(matches, map[string]any{"path": path, "line": lineNo, "column": found[0] + 1, "text": clip(line, 4096)})
				if len(matches) == limit {
					truncated = true
					break
				}
			}
		}
		return nil
	}
	if err := walk(root, rootInfo, rel, 0); err != nil {
		return nil, err
	}
	var globResult any
	if a.values["glob"] != nil {
		globResult = glob
	}
	res := map[string]any{"root": rel, "pattern": pattern, "regex": regex, "glob": globResult,
		"count": len(matches), "truncated": truncated, "matches": matches}
	if !regex && len(matches) == 0 && looksLikeRegex(pattern) {
		res["hint"] = "0 literal matches; pattern contains regex metacharacters — retry with regex: true"
	}
	return res, nil
}

// looksLikeRegex returns true when a literal search pattern contains common
// regular expression syntax that users often pass expecting ripgrep-style matching.
func looksLikeRegex(pattern string) bool {
	if strings.ContainsAny(pattern, "|") {
		return true
	}
	for _, token := range []string{".*", ".+", ".?", `\d`, `\w`, `\s`, `\b`, `\D`, `\W`, `\S`, "(?:", "(?=", "(?!"} {
		if strings.Contains(pattern, token) {
			return true
		}
	}
	if len(pattern) > 1 && (pattern[0] == '^' || pattern[len(pattern)-1] == '$') {
		return true
	}
	if open := strings.IndexByte(pattern, '['); open >= 0 {
		if close := strings.IndexByte(pattern[open+1:], ']'); close > 0 {
			return true
		}
	}
	return false
}

func matchGlob(glob, path string) bool {
	if !strings.ContainsRune(glob, '/') {
		matched, _ := filepath.Match(glob, filepath.Base(path))
		return matched
	}
	parts := strings.Split(path, "/")
	positions := make([]bool, len(parts)+1)
	positions[0] = true
	for pattern := range strings.SplitSeq(glob, "/") {
		if pattern == "**" {
			for i := 1; i < len(positions); i++ {
				positions[i] = positions[i] || positions[i-1]
			}
			continue
		}
		for i := len(parts); i > 0; i-- {
			matched, _ := filepath.Match(pattern, parts[i-1])
			positions[i] = positions[i-1] && matched
		}
		positions[0] = false
	}
	return positions[len(parts)]
}

func (e *Engine) fileChange(ctx context.Context, name, rel string, a *arguments) (any, error) {
	if rel == "." {
		return nil, errors.New("a file path is required")
	}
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
	parentPath := filepath.Dir(rel)
	parent, err := e.openDir(parentPath, create && a.values["expected_sha256"] == nil)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	base := filepath.Base(rel)
	current, info, err := e.openNode(parent, base)
	created := errors.Is(err, os.ErrNotExist)
	if err != nil && (!created || editing) {
		return nil, err
	}
	mode := os.FileMode(0644)
	var original string
	if !created {
		defer current.Close()
		if !info.Mode().IsRegular() {
			return nil, errors.New("target path is a directory")
		}
		mode = info.Mode().Perm()
	}
	if editing || a.values["expected_sha256"] != nil {
		if created {
			return nil, errors.New("optimistic lock failed: file does not exist")
		}
		data, err := readBounded(current, maxFileSize)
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
		if int64(len(original))+int64(count)*int64(len(text)-len(oldText)) > maxFileSize {
			return nil, errors.New("edited file exceeds the size limit")
		}
		text = strings.ReplaceAll(original, oldText, text)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.atomicWrite(parent, parentPath, base, text, mode, info); err != nil {
		return nil, err
	}
	result := map[string]any{"path": rel, "sha256": digest([]byte(text)), "bytes": len(text)}
	if editing {
		diff := unifiedDiff(rel, original, text)
		result["replacements"] = count
		result["diff"] = clip(diff, maxFileOutput)
		result["diff_truncated"] = len(diff) > maxFileOutput
	} else {
		result["created"] = created
	}
	return result, nil
}

func (e *Engine) atomicWrite(parent *os.File, parentPath, base, text string, mode os.FileMode, original os.FileInfo) error {
	// Staging in the masked control-plane directory keeps the temporary name
	// inaccessible to concurrent sandbox processes until the atomic rename.
	staging, err := e.openDir(".harness", false)
	if err != nil {
		return err
	}
	defer staging.Close()
	name := ".compute-write-" + rand.Text()
	file, err := openAt(staging, name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer syscall.Unlinkat(int(staging.Fd()), name)
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := checkLocation(parent, filepath.Join(e.cfg.Root, parentPath)); err != nil {
		return err
	}
	if original == nil {
		// Link installs a complete file only if the destination is absent.
		return os.Link(filepath.Join(fmt.Sprintf("/proc/self/fd/%d", staging.Fd()), name),
			filepath.Join(fmt.Sprintf("/proc/self/fd/%d", parent.Fd()), base))
	}
	ref, err := openAt(parent, base, oPath, 0)
	if err != nil {
		return err
	}
	defer ref.Close()
	current, err := ref.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) || original.Size() != current.Size() ||
		original.ModTime() != current.ModTime() || current.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("destination changed before replacement")
	}
	return syscall.Renameat(int(staging.Fd()), name, int(parent.Fd()), base)
}

func diffLines(text string) []string {
	var lines []string
	for text != "" {
		line, ending, rest := takeLine(text)
		lines = append(lines, line+ending)
		text = rest
	}
	return lines
}

func unifiedDiff(path, original, updated string) string {
	if original == updated {
		return ""
	}
	old, current := diffLines(original), diffLines(updated)
	prefix, suffix := 0, 0
	for prefix < min(len(old), len(current)) && old[prefix] == current[prefix] {
		prefix++
	}
	for suffix < min(len(old), len(current))-prefix && old[len(old)-1-suffix] == current[len(current)-1-suffix] {
		suffix++
	}
	start := max(0, prefix-2)
	oldEnd, newEnd := len(old)-suffix, len(current)-suffix
	contextEnd := min(2, suffix)
	oldCount, newCount := oldEnd-start+contextEnd, newEnd-start+contextEnd
	var out strings.Builder
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n", path, path,
		diffStart(start, oldCount), oldCount, diffStart(start, newCount), newCount)
	write := func(marker byte, lines []string) {
		for _, line := range lines {
			if out.Len() > maxFileOutput {
				return
			}
			out.WriteByte(marker)
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	write(' ', old[start:prefix])
	write('-', old[prefix:oldEnd])
	write('+', current[prefix:newEnd])
	write(' ', old[oldEnd:oldEnd+contextEnd])
	return out.String()
}

func diffStart(index, count int) int {
	if count == 0 {
		return index
	}
	return index + 1
}
