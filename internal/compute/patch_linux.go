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
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type filePatch struct {
	OldPath string
	NewPath string
	Hunks   []patchHunk
}

type patchHunk struct {
	OldStart     int
	Lines        []string
	OldNoNewline bool
	NewNoNewline bool
}

type pendingPatchWrite struct {
	rel     string
	abs     string
	content []byte
	mode    os.FileMode
	deleted bool
	created bool
	hunks   int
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

	pending := make([]pendingPatchWrite, 0, len(patches))
	for _, fp := range patches {
		pw, err := e.planFilePatch(fp)
		if err != nil {
			return nil, err
		}
		pending = append(pending, pw)
	}

	if !dryRun {
		if err := commitPatches(pending); err != nil {
			return nil, err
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

func (e *Engine) resolvePatchTarget(target string) (rel, abs string, err error) {
	var literalAbs string
	hostMode := e.isHostMode()
	outside := hostMode && e.isOutsideWorkspace(target)
	if outside {
		literalAbs = filepath.Clean(target)
		if strings.HasPrefix(literalAbs, "~/") {
			if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
				literalAbs = filepath.Join(home, literalAbs[2:])
			}
		} else if !filepath.IsAbs(literalAbs) {
			literalAbs = filepath.Join(e.cfg.Root, literalAbs)
		}
		resolved, rErr := e.resolveHostPath(target)
		if rErr != nil {
			return "", "", fmt.Errorf("patch path %q: %w", target, rErr)
		}
		rel, abs = resolved, resolved
	} else {
		rel, err = e.relative(target)
		if err != nil {
			return "", "", fmt.Errorf("patch path %q: %w", target, err)
		}
		literalAbs = filepath.Join(e.cfg.Root, rel)
		resolved, rErr := hostpath.Resolve(e.cfg.Root, rel, hostMode)
		if rErr != nil {
			return "", "", fmt.Errorf("patch path %q: %w", target, rErr)
		}
		abs = resolved
	}
	// Enforce protected-path rules canonically after symlink resolution.
	if canonRel, inside := e.workspaceRel(abs); !outside || inside {
		if !inside || !filepath.IsLocal(canonRel) || protected(canonRel) {
			return "", "", fmt.Errorf("patch cannot modify protected path %q", target)
		}
		if outside {
			rel = canonRel
		}
	} else {
		for _, part := range strings.Split(filepath.Clean(abs), string(filepath.Separator)) {
			if part == ".harness" || part == ".git" {
				return "", "", fmt.Errorf("patch cannot modify protected path %q", target)
			}
		}
	}
	// Reject symlink targets even when the link points inside the workspace.
	if literalAbs != "" {
		if linfo, lerr := os.Lstat(literalAbs); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("patch target %q cannot be a symlink", target)
		}
	}
	if _, err := inspectPatchTarget(abs, true); err != nil {
		return "", "", fmt.Errorf("patch target %q: %w", target, err)
	}
	return rel, abs, nil
}

func (e *Engine) planFilePatch(fp filePatch) (pendingPatchWrite, error) {
	target := fp.NewPath
	if target == "/dev/null" {
		target = fp.OldPath
	}
	rel, abs, err := e.resolvePatchTarget(target)
	if err != nil {
		return pendingPatchWrite{}, err
	}
	if fp.NewPath == "/dev/null" {
		if _, err := inspectPatchTarget(abs, true); err != nil {
			return pendingPatchWrite{}, fmt.Errorf("delete %s: %w", rel, err)
		}
		return pendingPatchWrite{rel: rel, abs: abs, deleted: true, hunks: len(fp.Hunks)}, nil
	}

	var orig string
	mode := os.FileMode(0o644)
	created := fp.OldPath == "/dev/null"
	if !created {
		info, err := inspectPatchTarget(abs, false)
		if err != nil {
			return pendingPatchWrite{}, fmt.Errorf("read %s: %w", rel, err)
		}
		mode = info.Mode().Perm()
		data, err := readPatchFile(abs)
		if err != nil {
			return pendingPatchWrite{}, fmt.Errorf("read %s: %w", rel, err)
		}
		orig = string(data)
	} else if _, err := inspectPatchTarget(abs, true); err != nil {
		return pendingPatchWrite{}, fmt.Errorf("read %s: %w", rel, err)
	}

	updated, err := applyHunks(orig, fp.Hunks)
	if err != nil {
		return pendingPatchWrite{}, fmt.Errorf("patch %s: %w", rel, err)
	}
	if len(updated) > maxFileSize {
		return pendingPatchWrite{}, fmt.Errorf("patch %s: resulting file exceeds %d bytes", rel, maxFileSize)
	}
	return pendingPatchWrite{
		rel:     rel,
		abs:     abs,
		content: []byte(updated),
		mode:    mode,
		created: created,
		hunks:   len(fp.Hunks),
	}, nil
}

func commitPatches(pending []pendingPatchWrite) error {
	backups := safefs.NewBackupSet()
	for _, pw := range pending {
		if err := backups.Snapshot(pw.abs); err != nil {
			return fmt.Errorf("snapshot %s: %w", pw.rel, err)
		}
	}
	for _, pw := range pending {
		if _, err := inspectPatchTarget(pw.abs, true); err != nil {
			_ = backups.Restore()
			return fmt.Errorf("commit %s: %w", pw.rel, err)
		}
		if pw.deleted {
			if err := os.Remove(pw.abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				_ = backups.Restore()
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(pw.abs), 0o755); err != nil {
			_ = backups.Restore()
			return err
		}
		if err := safefs.WriteFileAtomic(pw.abs, pw.content, pw.mode); err != nil {
			_ = backups.Restore()
			return err
		}
	}
	return nil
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

	var lastLineKind byte
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "--- "):
			flushFile()
			lastLineKind = 0
			cur = &filePatch{OldPath: cleanHeader(line[4:], "a/")}
		case strings.HasPrefix(line, "+++ ") && cur != nil:
			cur.NewPath = cleanHeader(line[4:], "b/")
		case strings.HasPrefix(line, "@@ ") && cur != nil:
			flushHunk()
			lastLineKind = 0
			m := hunkHeaderRe.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("invalid hunk header %q", line)
			}
			oldStart, _ := strconv.Atoi(m[1])
			curHunk = &patchHunk{OldStart: oldStart}
		case curHunk != nil:
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
				curHunk.Lines = append(curHunk.Lines, line)
				lastLineKind = line[0]
			} else if strings.HasPrefix(line, `\ No newline`) {
				switch lastLineKind {
				case '-':
					curHunk.OldNoNewline = true
				case '+':
					curHunk.NewNoNewline = true
				case ' ':
					curHunk.OldNoNewline = true
					curHunk.NewNoNewline = true
				}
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

func detectDominantEOL(s string) string {
	crlf := strings.Count(s, "\r\n")
	lf := strings.Count(s, "\n") - crlf
	if crlf > 0 && crlf >= lf {
		return "\r\n"
	}
	return "\n"
}

func applyHunks(orig string, hunks []patchHunk) (string, error) {
	eol := detectDominantEOL(orig)
	normOrig := strings.ReplaceAll(orig, "\r\n", "\n")
	trailingNL := strings.HasSuffix(normOrig, "\n")
	if orig == "" {
		trailingNL = true
	}
	var lines []string
	if normOrig != "" {
		trimmed := strings.TrimSuffix(normOrig, "\n")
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
			snippet := formatPatchContextLines(lines, targetIdx, 3, 5)
			if errors.Is(matchErr, errAmbiguousHunk) {
				return "", fmt.Errorf("hunk %d context is ambiguous near line %d:\n%s", hi+1, h.OldStart, snippet)
			}
			return "", fmt.Errorf("hunk %d failed to match context near line %d:\n%s", hi+1, h.OldStart, snippet)
		}
		touchesEOF := pos+len(expected) == len(lines)
		next := make([]string, 0, len(lines)-len(expected)+len(replacement))
		next = append(next, lines[:pos]...)
		next = append(next, replacement...)
		next = append(next, lines[pos+len(expected):]...)
		lines = next
		offset += len(replacement) - len(expected)
		if touchesEOF {
			if h.NewNoNewline {
				trailingNL = false
			} else if h.OldNoNewline {
				trailingNL = true
			}
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	out := strings.Join(lines, eol)
	if trailingNL {
		out += eol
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

func formatPatchContextLines(lines []string, center, before, after int) string {
	if len(lines) == 0 {
		return "(file is empty)"
	}
	if center < 0 {
		center = 0
	}
	if center >= len(lines) {
		center = len(lines) - 1
	}
	start := max(0, center-before)
	end := min(len(lines), center+after+1)
	var b strings.Builder
	for i := start; i < end; i++ {
		if i > start {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d: %s", i+1, clip(lines[i], 200))
	}
	return b.String()
}
