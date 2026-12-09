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
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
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
		rel         string
		abs         string
		content     []byte
		mode        os.FileMode
		origContent []byte
		origMode    os.FileMode
		origExisted bool
		tmpPath     string
		deleted     bool
		created     bool
		hunks       int
	}
	pending := make([]pendingWrite, 0, len(patches))

	for _, fp := range patches {
		target := fp.NewPath
		if target == "/dev/null" {
			target = fp.OldPath
		}
		var rel, abs, literalAbs string
		if e.isHostMode() && e.isOutsideWorkspace(target) {
			literalAbs = filepath.Clean(target)
			if strings.HasPrefix(literalAbs, "~/") {
				if home, err := os.UserHomeDir(); err == nil && home != "" {
					literalAbs = filepath.Join(home, literalAbs[2:])
				}
			}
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
			literalAbs = filepath.Join(e.cfg.Root, rel)
			if !e.isHostMode() {
				resolved, err := hostpath.Resolve(e.cfg.Root, rel, false)
				if err != nil {
					return nil, fmt.Errorf("patch path %q: %w", target, err)
				}
				abs = resolved
			} else {
				resolved, err := e.resolveHostPath(rel)
				if err != nil {
					return nil, fmt.Errorf("patch path %q: %w", target, err)
				}
				abs = resolved
			}
		}
		// Enforce protected-path rules canonically after symlink resolution.
		if !e.isHostMode() {
			canonRel, err := filepath.Rel(e.cfg.Root, abs)
			if err != nil || !filepath.IsLocal(canonRel) || protected(canonRel) {
				return nil, fmt.Errorf("patch cannot modify protected path %q", target)
			}
		} else {
			for _, part := range strings.Split(filepath.Clean(abs), string(filepath.Separator)) {
				if part == ".harness" || part == ".git" {
					return nil, fmt.Errorf("patch cannot modify protected path %q", target)
				}
			}
		}
		// Reject symlink targets even when the link points inside the workspace.
		if literalAbs != "" {
			if linfo, lerr := os.Lstat(literalAbs); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("patch target %q cannot be a symlink", target)
			}
		}
		if _, err := inspectPatchTarget(abs, true); err != nil {
			return nil, fmt.Errorf("patch target %q: %w", target, err)
		}

		if fp.NewPath == "/dev/null" {
			pw := pendingWrite{rel: rel, abs: abs, deleted: true, hunks: len(fp.Hunks)}
			if info, err := inspectPatchTarget(abs, true); err != nil {
				return nil, fmt.Errorf("delete %s: %w", rel, err)
			} else if info != nil {
				data, err := readPatchFile(abs)
				if err != nil {
					return nil, fmt.Errorf("read %s: %w", rel, err)
				}
				pw.origExisted = true
				pw.origContent = data
				pw.origMode = info.Mode().Perm()
			}
			pending = append(pending, pw)
			continue
		}
		var orig string
		mode := os.FileMode(0o644)
		var origContent []byte
		var origMode os.FileMode
		origExisted := false
		created := fp.OldPath == "/dev/null"
		if !created {
			info, err := inspectPatchTarget(abs, false)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", rel, err)
			}
			mode = info.Mode().Perm()
			data, err := readPatchFile(abs)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", rel, err)
			}
			orig = string(data)
			origContent = data
			origMode = mode
			origExisted = true
		} else if info, err := inspectPatchTarget(abs, true); err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		} else if info != nil {
			data, err := readPatchFile(abs)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", rel, err)
			}
			origContent = data
			origMode = info.Mode().Perm()
			origExisted = true
		}
		updated, err := applyHunks(orig, fp.Hunks)
		if err != nil {
			return nil, fmt.Errorf("patch %s: %w", rel, err)
		}
		if len(updated) > maxFileSize {
			return nil, fmt.Errorf("patch %s: resulting file exceeds %d bytes", rel, maxFileSize)
		}
		pending = append(pending, pendingWrite{
			rel:         rel,
			abs:         abs,
			content:     []byte(updated),
			mode:        mode,
			origContent: origContent,
			origMode:    origMode,
			origExisted: origExisted,
			created:     created,
			hunks:       len(fp.Hunks),
		})
	}

	if !dryRun {
		cleanupTemps := func() {
			for i := range pending {
				if pending[i].tmpPath != "" {
					_ = os.Remove(pending[i].tmpPath)
					pending[i].tmpPath = ""
				}
			}
		}
		// Stage all writes into temp files in each target's parent directory first.
		for i := range pending {
			if pending[i].deleted {
				continue
			}
			parentDir := filepath.Dir(pending[i].abs)
			if err := os.MkdirAll(parentDir, 0o755); err != nil {
				cleanupTemps()
				return nil, err
			}
			tmp, err := os.CreateTemp(parentDir, ".gemini-harness-patch-*")
			if err != nil {
				cleanupTemps()
				return nil, err
			}
			tmpName := tmp.Name()
			if _, err := tmp.Write(pending[i].content); err != nil {
				tmp.Close()
				_ = os.Remove(tmpName)
				cleanupTemps()
				return nil, err
			}
			if err := tmp.Chmod(pending[i].mode); err != nil {
				tmp.Close()
				_ = os.Remove(tmpName)
				cleanupTemps()
				return nil, err
			}
			if err := tmp.Close(); err != nil {
				_ = os.Remove(tmpName)
				cleanupTemps()
				return nil, err
			}
			pending[i].tmpPath = tmpName
		}

		rollback := func(committed []pendingWrite) {
			for i := len(committed) - 1; i >= 0; i-- {
				pw := committed[i]
				if pw.origExisted {
					parentDir := filepath.Dir(pw.abs)
					if tmp, err := os.CreateTemp(parentDir, ".gemini-harness-rollback-*"); err == nil {
						tmpName := tmp.Name()
						_, wErr := tmp.Write(pw.origContent)
						chErr := tmp.Chmod(pw.origMode)
						cErr := tmp.Close()
						if wErr == nil && chErr == nil && cErr == nil && os.Rename(tmpName, pw.abs) == nil {
							continue
						}
						_ = os.Remove(tmpName)
					}
					_ = os.WriteFile(pw.abs, pw.origContent, pw.origMode)
				} else {
					_ = os.Remove(pw.abs)
				}
			}
		}

		committed := make([]pendingWrite, 0, len(pending))
		for i := range pending {
			pw := &pending[i]
			if _, err := inspectPatchTarget(pw.abs, true); err != nil {
				cleanupTemps()
				rollback(committed)
				return nil, fmt.Errorf("commit %s: %w", pw.rel, err)
			}
			if pw.deleted {
				if err := os.Remove(pw.abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					cleanupTemps()
					rollback(committed)
					return nil, err
				}
			} else {
				if err := os.Rename(pw.tmpPath, pw.abs); err != nil {
					cleanupTemps()
					rollback(committed)
					return nil, err
				}
				pw.tmpPath = ""
			}
			committed = append(committed, *pw)
		}
	}

	results := make([]map[string]any, 0, len(pending))
	for _, pw := range pending {
		results = append(results, map[string]any{
			"path":    pw.rel,
			"hunks":   pw.hunks,
			"created": pw.created,
			"deleted": pw.deleted,
		})
	}
	return map[string]any{"ok": true, "dry_run": dryRun, "files": results, "count": len(results)}, nil
}

// inspectPatchTarget verifies via Lstat that an existing patch target is a
// singly-linked regular file within maxFileSize (never a symlink, hardlink,
// directory, FIFO, or oversized file).
func inspectPatchTarget(abs string, allowNotExist bool) (os.FileInfo, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		if allowNotExist && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("target cannot be a symlink")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("target must be a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return nil, errors.New("target cannot be a hardlinked file")
	}
	if info.Size() > maxFileSize {
		return nil, fmt.Errorf("file exceeds %d bytes", maxFileSize)
	}
	return info, nil
}

func readPatchFile(abs string) ([]byte, error) {
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("target must be a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return nil, errors.New("target cannot be a hardlinked file")
	}
	return readBounded(f, maxFileSize)
}

func parseUnifiedDiff(raw string) ([]filePatch, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var patches []filePatch
	var cur *filePatch
	var curHunk *patchHunk

	cleanHeader := func(s, prefix string) string {
		s = strings.TrimSpace(s)
		if tab := strings.IndexByte(s, '\t'); tab >= 0 {
			s = s[:tab]
		}
		s = strings.TrimPrefix(s, prefix)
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
			cur = &filePatch{OldPath: cleanHeader(line[4:], "a/")}
		case strings.HasPrefix(line, "+++ ") && cur != nil:
			cur.NewPath = cleanHeader(line[4:], "b/")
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
		pos, matchErr := findHunkPosition(lines, expected, targetIdx)
		if matchErr != nil {
			if errors.Is(matchErr, errAmbiguousHunk) {
				return "", fmt.Errorf("hunk %d context is ambiguous near line %d", hi+1, h.OldStart)
			}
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

const maxHunkFuzz = 50

var (
	errAmbiguousHunk = errors.New("ambiguous hunk context")
	errHunkNotFound  = errors.New("hunk context not found")
)

func findHunkPosition(lines, expected []string, hint int) (int, error) {
	if len(expected) == 0 {
		if hint > len(lines) {
			return len(lines), nil
		}
		if hint < 0 {
			return 0, nil
		}
		return hint, nil
	}

	// Prefer an exact match at the hinted line. The line number disambiguates
	// repeated context that legitimately appears elsewhere in the file.
	if hunkMatchesAt(lines, expected, hint, false) {
		return hint, nil
	}
	if matches := collectHunkMatches(lines, expected, hint, false); len(matches) == 1 {
		return matches[0], nil
	} else if len(matches) > 1 {
		return -1, errAmbiguousHunk
	}

	// Retry with whitespace-normalized lines for patches produced against a
	// differently formatted checkout. Keep the same bounded offset window.
	if hunkMatchesAt(lines, expected, hint, true) {
		return hint, nil
	}
	if matches := collectHunkMatches(lines, expected, hint, true); len(matches) == 1 {
		return matches[0], nil
	} else if len(matches) > 1 {
		return -1, errAmbiguousHunk
	}
	return -1, errHunkNotFound
}

func collectHunkMatches(lines, expected []string, hint int, normalized bool) []int {
	if len(expected) == 0 || len(expected) > len(lines) {
		return nil
	}
	low := max(0, hint-maxHunkFuzz)
	high := min(len(lines)-len(expected), hint+maxHunkFuzz)
	if high < low {
		return nil
	}
	matches := make([]int, 0, 2)
	for idx := low; idx <= high; idx++ {
		if hunkMatchesAt(lines, expected, idx, normalized) {
			matches = append(matches, idx)
		}
	}
	return matches
}

func hunkMatchesAt(lines, expected []string, idx int, normalized bool) bool {
	if idx < 0 || idx+len(expected) > len(lines) {
		return false
	}
	for i := range expected {
		actual, want := lines[idx+i], expected[i]
		if normalized {
			actual, want = normalizeHunkLine(actual), normalizeHunkLine(want)
		}
		if actual != want {
			return false
		}
	}
	return true
}

func normalizeHunkLine(line string) string {
	return strings.Join(strings.Fields(line), " ")
}
