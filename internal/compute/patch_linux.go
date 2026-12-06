//go:build linux

package compute

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type filePatch struct {
	OldPath string
	NewPath string
	Hunks   []patchHunk
}

type patchHunk struct {
	OldStart int
	Lines    []string
}

func (e *Engine) applyPatch(a *arguments) (any, error) {
	raw := a.required("patch")
	dryRun := a.boolean("dry_run", false)
	if a.err != nil {
		return nil, a.err
	}
	patches, err := parseUnifiedDiff(raw)
	if err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return nil, errors.New("patch contains no file hunks")
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	type pendingWrite struct {
		rel     string
		abs     string
		content []byte
		deleted bool
		created bool
		hunks   int
	}
	pending := make([]pendingWrite, 0, len(patches))

	for _, fp := range patches {
		target := fp.NewPath
		if target == "/dev/null" {
			target = fp.OldPath
		}
		var rel, abs string
		if e.isHostMode() && e.isOutsideWorkspace(target) {
			resolved, err := e.resolveHostPath(target)
			if err != nil {
				return nil, fmt.Errorf("patch path %q: %w", target, err)
			}
			rel, abs = resolved, resolved
		} else {
			var err error
			rel, err = e.relative(target)
			if err != nil {
				return nil, fmt.Errorf("patch path %q: %w", target, err)
			}
			for _, part := range strings.Split(rel, string(filepath.Separator)) {
				if part == ".harness" || part == ".git" {
					return nil, fmt.Errorf("patch cannot modify protected path %q", rel)
				}
			}
			abs = filepath.Join(e.cfg.Root, rel)
		}
		if fp.NewPath == "/dev/null" {
			pending = append(pending, pendingWrite{rel: rel, abs: abs, deleted: true, hunks: len(fp.Hunks)})
			continue
		}
		var orig string
		created := fp.OldPath == "/dev/null"
		if !created {
			data, err := os.ReadFile(abs)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", rel, err)
			}
			orig = string(data)
		}
		updated, err := applyHunks(orig, fp.Hunks)
		if err != nil {
			return nil, fmt.Errorf("patch %s: %w", rel, err)
		}
		pending = append(pending, pendingWrite{
			rel: rel, abs: abs, content: []byte(updated), created: created, hunks: len(fp.Hunks),
		})
	}

	results := make([]map[string]any, 0, len(pending))
	for _, pw := range pending {
		if !dryRun {
			if pw.deleted {
				if err := os.Remove(pw.abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			} else {
				if err := os.MkdirAll(filepath.Dir(pw.abs), 0o755); err != nil {
					return nil, err
				}
				if err := os.WriteFile(pw.abs, pw.content, 0o644); err != nil {
					return nil, err
				}
			}
		}
		results = append(results, map[string]any{
			"path":    pw.rel,
			"hunks":   pw.hunks,
			"created": pw.created,
			"deleted": pw.deleted,
		})
	}
	return map[string]any{"ok": true, "dry_run": dryRun, "files": results, "count": len(results)}, nil
}

func parseUnifiedDiff(raw string) ([]filePatch, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var patches []filePatch
	var cur *filePatch
	var curHunk *patchHunk

	cleanHeader := func(s string) string {
		s = strings.TrimSpace(s)
		if tab := strings.IndexByte(s, '\t'); tab >= 0 {
			s = s[:tab]
		}
		s = strings.TrimPrefix(s, "a/")
		s = strings.TrimPrefix(s, "b/")
		return s
	}

	flushHunk := func() {
		if cur != nil && curHunk != nil {
			cur.Hunks = append(cur.Hunks, *curHunk)
			curHunk = nil
		}
	}
	flushFile := func() {
		flushHunk()
		if cur != nil && (cur.OldPath != "" || cur.NewPath != "") {
			patches = append(patches, *cur)
			cur = nil
		}
	}

	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "--- "):
			flushFile()
			cur = &filePatch{OldPath: cleanHeader(line[4:])}
		case strings.HasPrefix(line, "+++ ") && cur != nil:
			cur.NewPath = cleanHeader(line[4:])
		case strings.HasPrefix(line, "@@ ") && cur != nil:
			flushHunk()
			m := hunkHeaderRe.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("invalid hunk header %q", line)
			}
			oldStart, _ := strconv.Atoi(m[1])
			curHunk = &patchHunk{OldStart: oldStart}
		case curHunk != nil:
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
				curHunk.Lines = append(curHunk.Lines, line)
			} else if strings.HasPrefix(line, `\ No newline`) {
				continue
			} else if line == "" {
				// Trailing empty line at EOF of patch string.
				continue
			}
		}
	}
	flushFile()
	return patches, nil
}

func applyHunks(orig string, hunks []patchHunk) (string, error) {
	trailingNL := strings.HasSuffix(orig, "\n")
	var lines []string
	if orig != "" {
		trimmed := strings.TrimSuffix(orig, "\n")
		lines = strings.Split(trimmed, "\n")
	}
	offset := 0
	for hi, h := range hunks {
		var expected, replacement []string
		for _, hl := range h.Lines {
			switch hl[0] {
			case ' ':
				expected = append(expected, hl[1:])
				replacement = append(replacement, hl[1:])
			case '-':
				expected = append(expected, hl[1:])
			case '+':
				replacement = append(replacement, hl[1:])
			}
		}
		targetIdx := max(0, h.OldStart-1+offset)
		pos := findHunkPosition(lines, expected, targetIdx)
		if pos < 0 {
			return "", fmt.Errorf("hunk %d failed to match context near line %d", hi+1, h.OldStart)
		}
		next := make([]string, 0, len(lines)-len(expected)+len(replacement))
		next = append(next, lines[:pos]...)
		next = append(next, replacement...)
		next = append(next, lines[pos+len(expected):]...)
		lines = next
		offset += len(replacement) - len(expected)
	}
	if len(lines) == 0 {
		return "", nil
	}
	out := strings.Join(lines, "\n")
	if trailingNL || orig == "" {
		out += "\n"
	}
	return out, nil
}

func findHunkPosition(lines, expected []string, hint int) int {
	if len(expected) == 0 {
		if hint > len(lines) {
			return len(lines)
		}
		return hint
	}
	matchesAt := func(idx int) bool {
		if idx < 0 || idx+len(expected) > len(lines) {
			return false
		}
		for i := range expected {
			if lines[idx+i] != expected[i] {
				return false
			}
		}
		return true
	}
	if matchesAt(hint) {
		return hint
	}
	// Search outward within +/- 50 lines for shifted context.
	for delta := 1; delta <= 50; delta++ {
		if matchesAt(hint - delta) {
			return hint - delta
		}
		if matchesAt(hint + delta) {
			return hint + delta
		}
	}
	return -1
}
