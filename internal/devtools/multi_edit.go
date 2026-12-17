package devtools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// EditSpec describes one exact-text replacement inside a workspace file.
type EditSpec struct {
	Path           string `json:"path"`
	OldText        string `json:"old_text"`
	NewText        string `json:"new_text"`
	ReplaceAll     bool   `json:"replace_all"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

// MultiEditFileResult reports the outcome for one modified file.
type MultiEditFileResult struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
	SHA256       string `json:"sha256"`
	Diff         string `json:"diff,omitempty"`
}

// MultiEditResult reports the outcome of an atomic multi-file edit.
type MultiEditResult struct {
	OK     bool                  `json:"ok"`
	DryRun bool                  `json:"dry_run"`
	Count  int                   `json:"count"`
	Files  []MultiEditFileResult `json:"files"`
}

type editFilePlan struct {
	rel          string
	abs          string
	mode         os.FileMode
	original     string
	updated      string
	replacements int
}

const (
	maxMultiEditDiffBytes = 1 << 20
	maxMultiEditFileSize  = 8 << 20
)

func isBinaryContent(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 || !utf8.Valid(data)
}

// ApplyMultiEdit validates all edits in memory and applies them with unpredictable temp files and best-effort rollback reporting.
func ApplyMultiEdit(workspaceRoot string, edits []EditSpec, dryRun, hostMode bool) (MultiEditResult, error) {
	if len(edits) == 0 {
		return MultiEditResult{}, errors.New("multi_edit: edits array must be non-empty")
	}
	if len(edits) > 64 {
		return MultiEditResult{}, errors.New("multi_edit: at most 64 edits per call")
	}

	order := make([]string, 0, len(edits))
	plans := make(map[string]*editFilePlan, len(edits))

	for i, ed := range edits {
		if strings.TrimSpace(ed.Path) == "" {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d missing path", i+1)
		}
		if ed.OldText == "" {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s) old_text must be non-empty", i+1, ed.Path)
		}
		if len(ed.OldText) > maxMultiEditFileSize || len(ed.NewText) > maxMultiEditFileSize || !utf8.ValidString(ed.NewText) {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): file content must be bounded UTF-8 text", i+1, ed.Path)
		}
		abs, err := hostpath.Resolve(workspaceRoot, ed.Path, hostMode)
		if err != nil {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): %w", i+1, ed.Path, err)
		}
		plan, exists := plans[abs]
		if !exists {
			info, err := os.Stat(abs)
			if err != nil {
				return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): %w", i+1, ed.Path, err)
			}
			if info.Size() > maxMultiEditFileSize {
				return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): file exceeds %d bytes", i+1, ed.Path, maxMultiEditFileSize)
			}
			raw, err := safefs.ReadFileNoFollow(abs, maxMultiEditFileSize)
			if err != nil {
				return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): %w", i+1, ed.Path, err)
			}
			if isBinaryContent(raw) {
				return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): cannot edit a binary file", i+1, ed.Path)
			}
			if exp := strings.TrimSpace(ed.ExpectedSHA256); exp != "" {
				sum := sha256.Sum256(raw)
				actual := hex.EncodeToString(sum[:])
				if !strings.EqualFold(actual, exp) {
					return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): optimistic lock failed: file SHA-256 changed", i+1, ed.Path)
				}
			}
			orig := string(raw)
			plan = &editFilePlan{rel: ed.Path, abs: abs, mode: info.Mode().Perm(), original: orig, updated: orig}
			plans[abs] = plan
			order = append(order, abs)
		}
		oldText, newText := ed.OldText, ed.NewText
		matches := strings.Count(plan.updated, oldText)
		if matches == 0 && strings.Contains(plan.updated, "\r\n") && strings.Contains(oldText, "\n") && !strings.Contains(oldText, "\r\n") {
			crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
			if crlfMatches := strings.Count(plan.updated, crlfOld); crlfMatches > 0 {
				oldText = crlfOld
				if !strings.Contains(newText, "\r\n") {
					newText = strings.ReplaceAll(newText, "\n", "\r\n")
				}
				matches = crlfMatches
			}
		}
		if matches == 0 {
			msg := formatEditNotFound(plan.updated, oldText)
			if strings.Contains(plan.updated, "\r\n") && strings.Contains(oldText, "\n") && !strings.Contains(oldText, "\r\n") {
				msg += "\n(hint: target file uses CRLF line endings)"
			}
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): %s", i+1, ed.Path, msg)
		}
		if !ed.ReplaceAll && matches > 1 {
			lines := editMatchLineNumbers(plan.updated, oldText, 10)
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): old_text matched %d times (lines %s) (set replace_all=true or provide more context)", i+1, ed.Path, matches, formatEditLineList(lines, matches))
		}
		applyCount := 1
		if ed.ReplaceAll {
			applyCount = matches
		}
		if int64(len(plan.updated))+int64(applyCount)*int64(len(newText)-len(oldText)) > maxMultiEditFileSize {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): edited file exceeds %d bytes", i+1, ed.Path, maxMultiEditFileSize)
		}
		if ed.ReplaceAll {
			plan.updated = strings.ReplaceAll(plan.updated, oldText, newText)
			plan.replacements += matches
		} else {
			plan.updated = strings.Replace(plan.updated, oldText, newText, 1)
			plan.replacements++
		}
	}

	out := MultiEditResult{
		OK:     true,
		DryRun: dryRun,
		Count:  len(order),
		Files:  make([]MultiEditFileResult, 0, len(order)),
	}
	backups := safefs.NewBackupSet()
	for _, abs := range order {
		plan := plans[abs]
		sum := sha256.Sum256([]byte(plan.updated))
		if !dryRun {
			if err := backups.WriteAtomic(plan.abs, []byte(plan.updated), plan.mode); err != nil {
				if rbErr := backups.Restore(); rbErr != nil {
					return MultiEditResult{}, fmt.Errorf("multi_edit: write %s: %w (rollback failed: %w)", plan.rel, err, rbErr)
				}
				return MultiEditResult{}, fmt.Errorf("multi_edit: write %s: %w", plan.rel, err)
			}
		}
		out.Files = append(out.Files, MultiEditFileResult{
			Path:         plan.rel,
			Replacements: plan.replacements,
			SHA256:       hex.EncodeToString(sum[:]),
			Diff:         multiEditUnifiedDiff(plan.rel, plan.original, plan.updated),
		})
	}
	return out, nil
}

func editMatchLineNumbers(text, needle string, maxMatches int) []int {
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

func formatEditLineList(lines []int, total int) string {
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

func formatEditNotFound(original, oldText string) string {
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
		fmt.Fprintf(&b, "\n%d: %s", i+1, clipUTF8(fileLines[i], 200))
	}
	return b.String()
}

func clipUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

func splitDiffLines(text string) []string {
	var lines []string
	for text != "" {
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			lines = append(lines, text)
			break
		}
		lines = append(lines, text[:idx+1])
		text = text[idx+1:]
	}
	return lines
}

func multiEditUnifiedDiff(path, original, updated string) string {
	if original == updated {
		return ""
	}
	oldLines, newLines := splitDiffLines(original), splitDiffLines(updated)
	prefix, suffix := 0, 0
	for prefix < min(len(oldLines), len(newLines)) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	for suffix < min(len(oldLines), len(newLines))-prefix && oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}
	start := max(0, prefix-2)
	oldEnd, newEnd := len(oldLines)-suffix, len(newLines)-suffix
	contextEnd := min(2, suffix)
	oldCount, newCount := oldEnd-start+contextEnd, newEnd-start+contextEnd
	diffStart := func(index, count int) int {
		if count == 0 {
			return index
		}
		return index + 1
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s\n%s\n@@ -%d,%d +%d,%d @@\n",
		hostpath.FormatDiffHeader("--- ", path, false, ""),
		hostpath.FormatDiffHeader("+++ ", path, false, ""),
		diffStart(start, oldCount), oldCount, diffStart(start, newCount), newCount)
	write := func(marker byte, lines []string) {
		for _, line := range lines {
			if out.Len() > maxMultiEditDiffBytes {
				return
			}
			out.WriteByte(marker)
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	write(' ', oldLines[start:prefix])
	write('-', oldLines[prefix:oldEnd])
	write('+', newLines[prefix:newEnd])
	write(' ', oldLines[oldEnd:oldEnd+contextEnd])
	return clipUTF8(out.String(), maxMultiEditDiffBytes)
}
