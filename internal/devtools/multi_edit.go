package devtools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

// EditSpec describes one exact-text replacement inside a workspace file.
type EditSpec struct {
	Path       string `json:"path"`
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all"`
}

// MultiEditFileResult reports the outcome for one modified file.
type MultiEditFileResult struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
	SHA256       string `json:"sha256"`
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
	original     []byte
	updated      string
	replacements int
}

// ApplyMultiEdit validates all edits in memory and applies them atomically with rollback on write failure.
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
			raw, err := os.ReadFile(abs)
			if err != nil {
				return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): %w", i+1, ed.Path, err)
			}
			plan = &editFilePlan{rel: ed.Path, abs: abs, mode: info.Mode().Perm(), original: raw, updated: string(raw)}
			plans[abs] = plan
			order = append(order, abs)
		}
		matches := strings.Count(plan.updated, ed.OldText)
		if matches == 0 {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): old_text not found", i+1, ed.Path)
		}
		if !ed.ReplaceAll && matches > 1 {
			return MultiEditResult{}, fmt.Errorf("multi_edit: edit %d (%s): old_text matched %d times (set replace_all=true or provide more context)", i+1, ed.Path, matches)
		}
		if ed.ReplaceAll {
			plan.updated = strings.ReplaceAll(plan.updated, ed.OldText, ed.NewText)
			plan.replacements += matches
		} else {
			plan.updated = strings.Replace(plan.updated, ed.OldText, ed.NewText, 1)
			plan.replacements++
		}
	}

	out := MultiEditResult{
		OK:     true,
		DryRun: dryRun,
		Count:  len(order),
		Files:  make([]MultiEditFileResult, 0, len(order)),
	}
	written := make([]*editFilePlan, 0, len(order))
	for _, abs := range order {
		plan := plans[abs]
		sum := sha256.Sum256([]byte(plan.updated))
		if !dryRun {
			tmp := plan.abs + ".multiedit.tmp"
			if err := os.WriteFile(tmp, []byte(plan.updated), plan.mode); err != nil {
				rollbackPlans(written)
				return MultiEditResult{}, fmt.Errorf("multi_edit: write %s: %w", plan.rel, err)
			}
			if err := os.Rename(tmp, plan.abs); err != nil {
				_ = os.Remove(tmp)
				rollbackPlans(written)
				return MultiEditResult{}, fmt.Errorf("multi_edit: rename %s: %w", plan.rel, err)
			}
			written = append(written, plan)
		}
		out.Files = append(out.Files, MultiEditFileResult{
			Path:         plan.rel,
			Replacements: plan.replacements,
			SHA256:       hex.EncodeToString(sum[:]),
		})
	}
	return out, nil
}

func rollbackPlans(written []*editFilePlan) {
	for i := len(written) - 1; i >= 0; i-- {
		p := written[i]
		_ = os.WriteFile(p.abs, p.original, p.mode)
	}
}
