package compute

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxListEntries   = 10000
	maxWalkEntries   = 100000
	maxSearchBytes   = 64 << 20
	maxFileOutput    = 1 << 20
	maxImageFileSize = 5 << 20
)

// ImageFileResult carries a read image file and exposes MCP content blocks
// via MCPToolResponseParts so MCP clients receive both JSON metadata and a
// native MCP image content block, while direct JSON serialization omits base64 data.
type ImageFileResult struct {
	Path      string `json:"path"`
	Type      string `json:"type"`
	IsBinary  bool   `json:"is_binary"`
	MIMEType  string `json:"mime_type"`
	SizeBytes int    `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Data      string `json:"-"`
}

// MCPToolResponseParts converts ImageFileResult into MCP content blocks and
// structured metadata without coupling compute to the gateway ACL.
func (r ImageFileResult) MCPToolResponseParts() (content any, structured any, isError bool) {
	meta := map[string]any{
		"path":       r.Path,
		"type":       r.Type,
		"is_binary":  r.IsBinary,
		"mime_type":  r.MIMEType,
		"size_bytes": r.SizeBytes,
		"sha256":     r.SHA256,
	}
	encoded, _ := json.Marshal(meta)
	blocks := []map[string]any{
		{"type": "text", "text": string(encoded)},
	}
	if r.Data != "" {
		blocks = append(blocks, map[string]any{
			"type":     "image",
			"data":     r.Data,
			"mimeType": r.MIMEType,
		})
	}
	return blocks, meta, false
}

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
		if rel, inside := e.workspaceRel(abs); inside {
			path = rel
		} else {
			switch name {
			case "file_read":
				start, limit, maxEntries, err := fileReadRange(a)
				if err != nil {
					return nil, err
				}
				return e.externalFileRead(abs, start, limit, maxEntries)
			case "file_tree":
				depth, limit, includeIgnored, format, err := fileTreeArgs(a)
				if err != nil {
					return nil, err
				}
				return e.externalFileTree(ctx, abs, depth, limit, includeIgnored, format)
			case "file_search":
				return e.externalFileSearch(ctx, abs, a)
			default:
				return e.externalFileChange(ctx, name, abs, a)
			}
		}
	}
	rel, err := e.relative(path)
	if err != nil {
		return nil, err
	}
	switch name {
	case "file_read":
		start, limit, maxEntries, err := fileReadRange(a)
		if err != nil {
			return nil, err
		}
		return e.fileRead(rel, start, limit, maxEntries)
	case "file_tree":
		depth, limit, includeIgnored, format, err := fileTreeArgs(a)
		if err != nil {
			return nil, err
		}
		return e.fileTree(ctx, rel, depth, limit, includeIgnored, format)
	case "file_search":
		return e.fileSearch(ctx, rel, a)
	default:
		return e.fileChange(ctx, name, rel, a)
	}
}

func fileTreeArgs(a *arguments) (depth, limit int, includeIgnored bool, format string, err error) {
	depth = a.integer("max_depth", 3, 0, 64)
	limit = a.integer("max_entries", 200, 1, maxListEntries)
	includeIgnored = a.boolean("include_ignored", false)
	format = strings.ToLower(strings.TrimSpace(a.str("format", "tree")))
	if a.err != nil {
		return 0, 0, false, "", a.err
	}
	switch format {
	case "", "tree":
		format = "tree"
	case "both", "json":
	default:
		return 0, 0, false, "", errors.New("format must be one of both, tree, json")
	}
	return depth, limit, includeIgnored, format, nil
}

func fileReadRange(a *arguments) (int, int, int, error) {
	start := a.integer("start_line", 1, 1, 1<<30)
	limit := a.integer("max_lines", 400, 1, maxListEntries)
	maxEntries := a.integer("max_entries", maxListEntries, 1, maxListEntries)
	hasMaxLines := a.values["max_lines"] != nil
	hasEndLine := a.values["end_line"] != nil
	var endLine int
	if hasEndLine {
		endLine = a.integer("end_line", start, 1, 1<<30)
	}
	if a.err != nil {
		return 0, 0, 0, a.err
	}
	if hasEndLine {
		if endLine < start {
			return 0, 0, 0, errors.New("end_line must be >= start_line")
		}
		endLimit := min(endLine-start+1, maxListEntries)
		if hasMaxLines {
			limit = min(limit, endLimit)
		} else {
			limit = endLimit
		}
	}
	return start, limit, maxEntries, nil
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

func detectImageMIME(displayPath string, data []byte) string {
	if len(data) == 0 {
		return ""
	}
	switch http.DetectContentType(data) {
	case "image/png":
		return "image/png"
	case "image/jpeg":
		return "image/jpeg"
	case "image/webp":
		return "image/webp"
	case "image/gif":
		return "image/gif"
	}
	if !binary(data) {
		return ""
	}
	switch strings.ToLower(filepath.Ext(displayPath)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return ""
	}
}

func (e *Engine) fileRead(rel string, start, limit, maxEntries int) (any, error) {
	file, info, err := e.openPath(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info.IsDir() {
		skipIgnored := !pathHasIgnoredDir(rel)
		children, truncated, err := directoryEntries(file, rel, skipIgnored)
		if err != nil {
			return nil, err
		}
		if len(children) > maxEntries {
			children = children[:maxEntries]
			truncated = true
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
	return formatTextFileRead(rel, data, start, limit), nil
}

func formatTextFileRead(displayPath string, data []byte, start, limit int) any {
	sum := digest(data)
	if mimeType := detectImageMIME(displayPath, data); mimeType != "" {
		if len(data) <= maxImageFileSize {
			return ImageFileResult{
				Path:      displayPath,
				Type:      "image",
				IsBinary:  true,
				MIMEType:  mimeType,
				SizeBytes: len(data),
				SHA256:    sum,
				Data:      base64.StdEncoding.EncodeToString(data),
			}
		}
		return map[string]any{"ok": false, "path": displayPath, "type": "binary", "is_binary": true, "mime_type": mimeType, "size_bytes": len(data), "sha256": sum,
			"error": fmt.Sprintf("Image file exceeds %d byte inline limit", maxImageFileSize)}
	}
	if binary(data) {
		return map[string]any{"ok": false, "path": displayPath, "type": "binary", "is_binary": true, "size_bytes": len(data), "sha256": sum,
			"error": "Binary file cannot be read as UTF-8 text"}
	}
	text := string(data)
	lines := make([]string, 0)
	total, outputSize := 0, 0
	truncated := false
	for rest := text; rest != ""; {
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
	if len(lines) == 0 {
		end = 0
	}
	var next any
	if len(lines) > 0 && end < total {
		next = end + 1
	}
	res := map[string]any{"path": displayPath, "type": "file", "is_binary": false, "sha256": sum, "size_bytes": len(data),
		"start_line": start, "end_line": end, "total_lines": total, "next_start_line": next,
		"content": strings.Join(lines, "\n"), "truncated": truncated}
	if crlf := strings.Count(text, "\r\n"); crlf > 0 && crlf >= strings.Count(text, "\n")-crlf {
		res["eol"] = "crlf"
	}
	return res
}

func isDefaultIgnoredDir(name string) bool {
	if strings.HasPrefix(name, ".venv") {
		return true
	}
	switch name {
	case "node_modules", ".git", "dist", "target", "__pycache__":
		return true
	default:
		return false
	}
}

func pathHasIgnoredDir(p string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(filepath.Clean(p)), "/") {
		if isDefaultIgnoredDir(part) {
			return true
		}
	}
	return false
}

func directoryEntries(dir *os.File, rel string, skipIgnored bool) ([]os.DirEntry, bool, error) {
	all, err := dir.ReadDir(maxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	truncated := len(all) > maxListEntries
	entries := all[:0]
	for _, child := range all[:min(len(all), maxListEntries)] {
		name := child.Name()
		if protected(filepath.Join(rel, name)) {
			continue
		}
		if skipIgnored && (child.IsDir() || name == ".git") && isDefaultIgnoredDir(name) {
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

func (e *Engine) fileTree(ctx context.Context, rel string, maxDepth, limit int, includeIgnored bool, format string) (any, error) {
	root, err := e.openDir(rel, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	skipIgnored := !includeIgnored && !pathHasIgnoredDir(rel)
	entries := make([]map[string]any, 0)
	lines := []string{rel + "/"}
	truncated := false
	var walk func(*os.File, string, int, string) error
	walk = func(dir *os.File, path string, depth int, prefix string) error {
		if err := ctx.Err(); err != nil || depth > maxDepth {
			return err
		}
		children, omitted, err := directoryEntries(dir, path, skipIgnored)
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
		truncated = truncated || omitted
		return nil
	}
	if err := walk(root, rel, 1, ""); err != nil {
		return nil, err
	}
	if truncated {
		lines = append(lines, "... [truncated]")
	}
	res := map[string]any{"root": rel, "max_depth": maxDepth, "count": len(entries), "truncated": truncated}
	if format == "both" || format == "json" {
		res["entries"] = entries
	}
	if format == "both" || format == "tree" {
		res["tree"] = strings.Join(lines, "\n")
	}
	return res, nil
}

type fileSearchArgs struct {
	pattern    string
	regex      bool
	glob       string
	hasGlob    bool
	limit      int
	compiled   *regexp.Regexp
}

func parseFileSearchArgs(a *arguments) (fileSearchArgs, error) {
	pattern := a.required("pattern")
	regex := a.boolean("regex", false)
	glob := a.str("glob", "")
	limit := a.integer("max_results", 50, 1, maxListEntries)
	if a.err != nil {
		return fileSearchArgs{}, a.err
	}
	if pattern == "" || len(pattern) > 4096 {
		return fileSearchArgs{}, errors.New("pattern must contain 1 to 4096 bytes")
	}
	if len(glob) > 4096 {
		return fileSearchArgs{}, errors.New("glob exceeds 4096 bytes")
	}
	if _, err := filepath.Match(glob, ""); err != nil {
		return fileSearchArgs{}, fmt.Errorf("invalid glob: %w", err)
	}
	expression := pattern
	if !regex {
		expression = regexp.QuoteMeta(pattern)
	}
	compiled, err := regexp.Compile(expression)
	if err != nil {
		return fileSearchArgs{}, err
	}
	return fileSearchArgs{
		pattern:  pattern,
		regex:    regex,
		glob:     glob,
		hasGlob:  a.values["glob"] != nil,
		limit:    limit,
		compiled: compiled,
	}, nil
}

func searchFileLines(displayPath string, data []byte, compiled *regexp.Regexp, limit int, matches *[]map[string]any) bool {
	for lineNo, rest := 1, string(data); rest != ""; lineNo++ {
		line, _, more := takeLine(rest)
		rest = more
		if found := compiled.FindStringIndex(line); found != nil {
			*matches = append(*matches, map[string]any{"path": displayPath, "line": lineNo, "column": found[0] + 1, "text": clip(line, 4096)})
			if len(*matches) == limit {
				return true
			}
		}
	}
	return false
}

func buildFileSearchResult(root string, q fileSearchArgs, matches []map[string]any, truncated bool) map[string]any {
	var globResult any
	if q.hasGlob {
		globResult = q.glob
	}
	res := map[string]any{"root": root, "pattern": q.pattern, "regex": q.regex, "glob": globResult,
		"count": len(matches), "truncated": truncated, "matches": matches}
	if !q.regex && len(matches) == 0 && looksLikeRegex(q.pattern) {
		res["hint"] = "0 literal matches; pattern contains regex metacharacters — retry with regex: true"
	}
	return res
}

func (e *Engine) fileSearch(ctx context.Context, rel string, a *arguments) (any, error) {
	q, err := parseFileSearchArgs(a)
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
				if len(matches) >= q.limit || remaining <= 0 || visited >= maxWalkEntries {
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
		if q.glob != "" && !matchGlob(q.glob, path) {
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
		if searchFileLines(path, data, q.compiled, q.limit, &matches) {
			truncated = true
		}
		return nil
	}
	if err := walk(root, rootInfo, rel, 0); err != nil {
		return nil, err
	}
	return buildFileSearchResult(rel, q, matches, truncated), nil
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

type fileChangeArgs struct {
	editing     bool
	text        string
	oldText     string
	create      bool
	replaceAll  bool
	expected    string
	hasExpected bool
}

func parseFileChangeArgs(name string, a *arguments) (fileChangeArgs, error) {
	cfg := fileChangeArgs{
		editing:     name == "file_edit",
		expected:    a.str("expected_sha256", ""),
		hasExpected: a.values["expected_sha256"] != nil,
	}
	if cfg.editing {
		cfg.oldText, cfg.text = a.required("old_text"), a.required("new_text")
		cfg.replaceAll = a.boolean("replace_all", false)
	} else {
		cfg.text = a.required("content")
		cfg.create = a.boolean("create_parents", true)
	}
	if a.err != nil {
		return fileChangeArgs{}, a.err
	}
	if len(cfg.text) > maxFileSize || len(cfg.oldText) > maxFileSize || !utf8.ValidString(cfg.text) {
		return fileChangeArgs{}, errors.New("file content must be bounded UTF-8 text")
	}
	if cfg.editing && cfg.oldText == "" {
		return fileChangeArgs{}, errors.New("old_text must not be empty")
	}
	return cfg, nil
}

func applyFileEdit(original, oldText, newText string, replaceAll bool) (string, int, error) {
	count := strings.Count(original, oldText)
	if count == 0 && strings.Contains(original, "\r\n") && strings.Contains(oldText, "\n") && !strings.Contains(oldText, "\r\n") {
		crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
		if crlfCount := strings.Count(original, crlfOld); crlfCount > 0 {
			oldText = crlfOld
			if !strings.Contains(newText, "\r\n") {
				newText = strings.ReplaceAll(newText, "\n", "\r\n")
			}
			count = crlfCount
		}
	}
	if count == 0 {
		msg := formatOldTextNotFound(original, oldText)
		if strings.Contains(original, "\r\n") && strings.Contains(oldText, "\n") && !strings.Contains(oldText, "\r\n") {
			msg += "\n(hint: target file uses CRLF line endings)"
		}
		return "", 0, errors.New(msg)
	}
	if count > 1 && !replaceAll {
		lines := matchLineNumbers(original, oldText, 10)
		return "", 0, fmt.Errorf("old_text matched %d occurrences (lines %s); set replace_all or provide more context", count, formatLineList(lines, count))
	}
	if int64(len(original))+int64(count)*int64(len(newText)-len(oldText)) > maxFileSize {
		return "", 0, errors.New("edited file exceeds the size limit")
	}
	return strings.ReplaceAll(original, oldText, newText), count, nil
}

func matchLineNumbers(text, needle string, maxMatches int) []int {
	if needle == "" || maxMatches <= 0 {
		return nil
	}
	lines := make([]int, 0, min(maxMatches, 10))
	offset := 0
	lineNo := 1
	for len(lines) < maxMatches {
		idx := strings.Index(text[offset:], needle)
		if idx < 0 {
			break
		}
		lineNo += strings.Count(text[offset:offset+idx], "\n")
		lines = append(lines, lineNo)
		lineNo += strings.Count(needle, "\n")
		offset += idx + len(needle)
	}
	return lines
}

func formatLineList(lines []int, total int) string {
	parts := make([]string, len(lines))
	for i, n := range lines {
		parts[i] = strconv.Itoa(n)
	}
	out := strings.Join(parts, ", ")
	if total > len(lines) {
		out += fmt.Sprintf(" (showing first %d of %d)", len(lines), total)
	}
	return out
}

func formatOldTextNotFound(original, oldText string) string {
	if original == "" {
		return "old_text not found (file is empty)"
	}
	fileLines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(original, "\r\n", "\n"), "\n"), "\n")
	wantLines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n"), "\n")
	if len(fileLines) == 0 || len(wantLines) == 0 {
		return "old_text not found"
	}
	winSize := min(len(fileLines), max(1, len(wantLines)))
	wantTrim := make([]string, len(wantLines))
	wantTokens := make(map[string]struct{})
	for i, l := range wantLines {
		t := strings.TrimSpace(l)
		wantTrim[i] = t
		for _, tok := range strings.Fields(t) {
			wantTokens[tok] = struct{}{}
		}
	}
	bestStart := -1
	bestScore := 0.0
	for start := 0; start+winSize <= len(fileLines); start++ {
		lineScore := 0.0
		winTokens := make(map[string]struct{})
		for j := 0; j < winSize; j++ {
			ft := strings.TrimSpace(fileLines[start+j])
			for _, tok := range strings.Fields(ft) {
				winTokens[tok] = struct{}{}
			}
			if j < len(wantTrim) {
				wt := wantTrim[j]
				if ft == wt && wt != "" {
					lineScore += 1.0
				} else if wt != "" && ft != "" && (strings.Contains(ft, wt) || strings.Contains(wt, ft)) {
					lineScore += 0.6
				}
			}
		}
		lineScore /= float64(max(1, len(wantTrim)))
		tokenScore := 0.0
		if len(wantTokens) > 0 && len(winTokens) > 0 {
			shared := 0
			for tok := range wantTokens {
				if _, ok := winTokens[tok]; ok {
					shared++
				}
			}
			union := len(wantTokens) + len(winTokens) - shared
			if union > 0 {
				tokenScore = float64(shared) / float64(union)
			}
		}
		score := 0.5*lineScore + 0.5*tokenScore
		if score > bestScore {
			bestScore = score
			bestStart = start
		}
	}
	if bestStart < 0 || bestScore <= 0 {
		return "old_text not found"
	}
	const maxSnippetLines = 12
	end := min(len(fileLines), bestStart+min(winSize, maxSnippetLines))
	var b strings.Builder
	if end-bestStart == 1 {
		fmt.Fprintf(&b, "old_text not found; nearest match near line %d:", bestStart+1)
	} else {
		fmt.Fprintf(&b, "old_text not found; nearest match near lines %d-%d:", bestStart+1, end)
	}
	for i := bestStart; i < end; i++ {
		fmt.Fprintf(&b, "\n%d: %s", i+1, clip(fileLines[i], 200))
	}
	return b.String()
}

func buildFileChangeResult(displayPath, original, updated string, editing, created bool, count int) map[string]any {
	result := map[string]any{"path": displayPath, "sha256": digest([]byte(updated)), "bytes": len(updated)}
	if editing {
		diff := unifiedDiff(displayPath, original, updated)
		result["replacements"] = count
		result["diff"] = clip(diff, maxFileOutput)
		result["diff_truncated"] = len(diff) > maxFileOutput
	} else {
		result["created"] = created
	}
	return result
}

func (e *Engine) fileChange(ctx context.Context, name, rel string, a *arguments) (any, error) {
	if rel == "." {
		return nil, errors.New("a file path is required")
	}
	cfg, err := parseFileChangeArgs(name, a)
	if err != nil {
		return nil, err
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parentPath := filepath.Dir(rel)
	parent, err := e.openDir(parentPath, cfg.create && !cfg.hasExpected)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	base := filepath.Base(rel)
	current, info, err := e.openNode(parent, base)
	created := errors.Is(err, os.ErrNotExist)
	if err != nil && (!created || cfg.editing) {
		return nil, err
	}
	mode := os.FileMode(0644)
	var original string
	var origDigest string
	if !created {
		defer current.Close()
		if !info.Mode().IsRegular() {
			return nil, errors.New("target path is a directory")
		}
		mode = info.Mode().Perm()
	}
	if cfg.editing || cfg.hasExpected {
		if created {
			return nil, errors.New("optimistic lock failed: file does not exist")
		}
		data, err := readBounded(current, maxFileSize)
		if err != nil {
			return nil, err
		}
		origDigest = digest(data)
		if cfg.hasExpected && cfg.expected != origDigest {
			return nil, errors.New("optimistic lock failed: file SHA-256 changed")
		}
		if cfg.editing && binary(data) {
			return nil, errors.New("cannot edit a binary file")
		}
		original = string(data)
	} else if !created && info.Size() <= maxFileSize {
		data, err := readBounded(current, maxFileSize)
		if err != nil {
			return nil, err
		}
		origDigest = digest(data)
	}
	text := cfg.text
	var count int
	if cfg.editing {
		text, count, err = applyFileEdit(original, cfg.oldText, cfg.text, cfg.replaceAll)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.atomicWrite(parent, parentPath, base, text, mode, info, origDigest); err != nil {
		return nil, err
	}
	return buildFileChangeResult(rel, original, text, cfg.editing, created, count), nil
}

func (e *Engine) atomicWrite(parent *os.File, parentPath, base, text string, mode os.FileMode, original os.FileInfo, expectedSHA256 string) error {
	targetPath := filepath.Join(e.cfg.Root, parentPath, base)
	unlock := safefs.LockPath(targetPath)
	defer unlock()

	if err := checkLocation(parent, filepath.Join(e.cfg.Root, parentPath)); err != nil {
		return err
	}
	// Stage inside the pinned parent directory so Linkat/Renameat stay on the
	// same filesystem (avoiding EXDEV) while openAt enforces O_CREAT|O_EXCL|O_NOFOLLOW|O_CLOEXEC.
	name := ".compute-write-" + rand.Text()
	file, err := openAt(parent, name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = syscall.Unlinkat(int(parent.Fd()), name)
		}
	}()
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	if _, err := file.WriteString(text); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	closed = true
	if err := file.Close(); err != nil {
		return err
	}
	if err := checkLocation(parent, filepath.Join(e.cfg.Root, parentPath)); err != nil {
		return err
	}
	if original == nil {
		// Link installs a complete file only if the destination is absent.
		parentFDDir := fmt.Sprintf("/proc/self/fd/%d", parent.Fd())
		if err := os.Link(filepath.Join(parentFDDir, name), filepath.Join(parentFDDir, base)); err != nil {
			return err
		}
		return parent.Sync()
	}
	ref, err := openAt(parent, base, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer ref.Close()
	current, err := ref.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) || original.Size() != current.Size() ||
		!current.Mode().IsRegular() || current.Sys().(*syscall.Stat_t).Nlink != 1 {
		return safefs.ErrConcurrentModification
	}
	if expectedSHA256 != "" {
		curData, err := readBounded(ref, maxFileSize)
		if err != nil || digest(curData) != expectedSHA256 {
			return safefs.ErrConcurrentModification
		}
	} else if !original.ModTime().Equal(current.ModTime()) {
		return safefs.ErrConcurrentModification
	}
	if err := syscall.Renameat(int(parent.Fd()), name, int(parent.Fd()), base); err != nil {
		return err
	}
	cleanup = false
	return parent.Sync()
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
	fmt.Fprintf(&out, "%s\n%s\n@@ -%d,%d +%d,%d @@\n",
		hostpath.FormatDiffHeader("--- ", path, false, ""),
		hostpath.FormatDiffHeader("+++ ", path, false, ""),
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

func (e *Engine) workspaceRel(abs string) (string, bool) {
	rel, err := filepath.Rel(e.cfg.Root, filepath.Clean(abs))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (e *Engine) isProtectedWorkspacePath(abs string) bool {
	rel, ok := e.workspaceRel(abs)
	return ok && protected(rel)
}

func (e *Engine) resolveHostPath(raw string) (string, error) {
	return hostpath.Resolve(e.cfg.Root, raw, true)
}

func (e *Engine) externalFileRead(abs string, start, limit, maxEntries int) (any, error) {
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		all, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		skipIgnored := !pathHasIgnoredDir(abs)
		filtered := all[:0]
		for _, child := range all {
			name := child.Name()
			if e.isProtectedWorkspacePath(filepath.Join(abs, name)) {
				continue
			}
			if skipIgnored && (child.IsDir() || name == ".git") && isDefaultIgnoredDir(name) {
				continue
			}
			filtered = append(filtered, child)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].IsDir() != filtered[j].IsDir() {
				return filtered[i].IsDir()
			}
			return strings.ToLower(filtered[i].Name()) < strings.ToLower(filtered[j].Name())
		})
		capLimit := min(maxEntries, maxListEntries)
		truncated := len(filtered) > capLimit
		if truncated {
			filtered = filtered[:capLimit]
		}
		entries := make([]map[string]any, 0, len(filtered))
		for _, child := range filtered {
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

func (e *Engine) externalFileTree(ctx context.Context, abs string, maxDepth, limit int, includeIgnored bool, format string) (any, error) {
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return nil, errors.New("path must be an existing directory")
	}
	skipIgnored := !includeIgnored && !pathHasIgnoredDir(abs)
	entries := make([]map[string]any, 0)
	lines := []string{abs + "/"}
	truncated := false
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
			if e.isProtectedWorkspacePath(full) {
				continue
			}
			if skipIgnored && (ch.IsDir() || name == ".git") && isDefaultIgnoredDir(name) {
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
	res := map[string]any{"root": abs, "max_depth": maxDepth, "count": len(entries), "truncated": truncated}
	if format == "both" || format == "json" {
		res["entries"] = entries
	}
	if format == "both" || format == "tree" {
		res["tree"] = strings.Join(lines, "\n")
	}
	return res, nil
}

func (e *Engine) externalFileSearch(ctx context.Context, abs string, a *arguments) (any, error) {
	q, err := parseFileSearchArgs(a)
	if err != nil {
		return nil, err
	}
	matches := make([]map[string]any, 0)
	visited, remaining := 0, maxSearchBytes
	truncated := false

	var walk func(string, int) error
	walk = func(p string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if visited >= maxWalkEntries || depth > 64 || len(matches) >= q.limit || remaining <= 0 {
			truncated = true
			return nil
		}
		if e.isProtectedWorkspacePath(p) {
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
				if isDefaultIgnoredDir(name) {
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

func (e *Engine) externalFileChange(ctx context.Context, name, abs string, a *arguments) (any, error) {
	cfg, err := parseFileChangeArgs(name, a)
	if err != nil {
		return nil, err
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, statErr := os.Lstat(abs)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && (!created || cfg.editing) {
		return nil, statErr
	}
	mode := os.FileMode(0644)
	var original string
	var stamp *safefs.FileStamp
	if !created {
		if info.IsDir() {
			return nil, errors.New("target path is a directory")
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, errors.New("target path must be a regular file")
		}
		mode = info.Mode().Perm()
	} else {
		s := safefs.FileStamp{Existed: false}
		stamp = &s
	}
	if cfg.editing || cfg.hasExpected {
		if created {
			return nil, errors.New("optimistic lock failed: file does not exist")
		}
		data, err := safefs.ReadFileNoFollow(abs, maxFileSize)
		if err != nil {
			return nil, err
		}
		if cfg.hasExpected && cfg.expected != digest(data) {
			return nil, errors.New("optimistic lock failed: file SHA-256 changed")
		}
		if cfg.editing && binary(data) {
			return nil, errors.New("cannot edit a binary file")
		}
		s := safefs.StampFromData(info, data)
		stamp = &s
		original = string(data)
	} else if !created && info.Size() <= maxFileSize {
		s, sErr := safefs.StampFile(abs, maxFileSize)
		if sErr != nil {
			return nil, sErr
		}
		stamp = &s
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
	if err := safefs.WriteFileAtomicCAS(abs, []byte(text), mode, stamp); err != nil {
		return nil, err
	}
	return buildFileChangeResult(abs, original, text, cfg.editing, created, count), nil
}
