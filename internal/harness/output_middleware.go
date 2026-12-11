package harness

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/contextmode"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultOutputIndexThreshold = 12288
	defaultOutputExcerptBytes   = 4096
	execSpillFilePrefix         = "gemini-harness-spill-"
)

type execSpillPayload struct {
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
}

var (
	// maskableFields are command/log output fields normalized by deterministic masking rules.
	maskableFields = map[string]bool{
		"stdout":          true,
		"stderr":          true,
		"output":          true,
		"log_tail":        true,
		"combined_output": true,
		"failure_tail":    true,
	}

	// indexableFields are string output fields eligible for deterministic context-mode indexing
	// when they exceed the configured byte threshold.
	indexableFields = map[string]bool{
		"stdout":          true,
		"stderr":          true,
		"output":          true,
		"log_tail":        true,
		"combined_output": true,
		"failure_tail":    true,
		"diff":            true,
		"body":            true,
		"text":            true,
	}

	// skipPostProcessOps are retrieval or metadata operations that must return raw content
	// without re-indexing themselves.
	skipPostProcessOps = map[string]bool{
		"context_mode":        true,
		"artifact_manage":     true,
		"describe":            true,
		"session_handoff":     true,
		"workspace_bootstrap": true,
		"file_read":           true,
		"read_file":           true,
	}
)

// postProcessOutput enforces the deterministic actionable-output invariant:
// noisy command/log outputs are masked via masking.DefaultRuleSet and oversized outputs
// are indexed locally in contextmode.Store, returning a bounded masked excerpt and
// a context_id handle with zero LLM/model calls.
func (app *Application) postProcessOutput(ctx context.Context, opName string, _ map[string]any, res any) any {
	applySecretMask := func(v any) any {
		if opName == "describe" || app.secretVault == nil || !app.SecretMaskingEnabled() {
			return v
		}
		masked, _ := app.secretVault.MaskValue(v)
		return masked
	}
	if skipPostProcessOps[opName] {
		return applySecretMask(res)
	}
	m, ok := res.(map[string]any)
	if !ok {
		m, ok = normalizeStructToMap(res)
	}
	if !ok || len(m) == 0 {
		return applySecretMask(res)
	}
	threshold := app.outputIndexThreshold()
	excerptLimit := min(defaultOutputExcerptBytes, threshold)

	var out map[string]any
	ensureCopy := func() map[string]any {
		if out == nil {
			out = make(map[string]any, len(m)+6)
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}

	var spill *execSpillPayload
	spillPath, _ := m["spill_path"].(string)
	if spillPath != "" && isManagedSpillFile(spillPath) {
		if payload, err := readExecSpillFile(spillPath); err == nil {
			spill = payload
		}
	}

	outputTruncated, _ := m["truncated"].(bool)
	if spill != nil && (spill.StdoutTruncated || spill.StderrTruncated) {
		outputTruncated = true
	}

	var (
		firstEntry           *contextmode.Entry
		contextIDs           map[string]string
		spilledFieldsNeeded  int
		spilledFieldsIndexed int
	)

	for _, field := range orderedPostProcessFields(m) {
		rawText, isStr := m[field].(string)
		if !isStr {
			continue
		}
		text := rawText
		fromSpill := false
		if spill != nil {
			switch field {
			case "stdout":
				if len(spill.Stdout) > len(text) {
					text = spill.Stdout
					fromSpill = true
				}
			case "stderr":
				if len(spill.Stderr) > len(text) {
					text = spill.Stderr
					fromSpill = true
				}
			}
		}
		if text == "" {
			continue
		}
		if fromSpill {
			spilledFieldsNeeded++
		}
		if maskableFields[field] && app.masking != nil {
			masked := app.masking.Mask(text)
			if masked.Masked != text {
				if !fromSpill {
					dst := ensureCopy()
					dst[field] = masked.Masked
				}
				text = masked.Masked
			}
		}
		if !indexableFields[field] || app.contextmode == nil || (len(text) <= threshold && !fromSpill) {
			continue
		}
		if maskedText, ok := applySecretMask(text).(string); ok {
			text = maskedText
		}
		entry, err := app.contextmode.Index(ctx, opName+":"+field, text, map[string]string{
			"tool":  opName,
			"field": field,
		})
		if err != nil {
			log.Printf("contextmode auto-index failed for %s.%s: %v", opName, field, err)
			continue
		}
		if fromSpill {
			spilledFieldsIndexed++
		}
		fieldExcerptLimit := excerptLimit
		if fromSpill && len(rawText) > 0 && len(rawText) < fieldExcerptLimit {
			fieldExcerptLimit = len(rawText)
		}
		excerpt := text
		if app.masking != nil && !maskableFields[field] {
			excerpt = app.masking.Mask(text).Masked
		}
		if len(excerpt) > fieldExcerptLimit {
			excerpt = headTailExcerpt(excerpt, fieldExcerptLimit)
		}
		dst := ensureCopy()
		dst[field] = excerpt
		if contextIDs == nil {
			contextIDs = make(map[string]string, 2)
		}
		contextIDs[field] = entry.ID.String()
		if firstEntry == nil {
			e := entry
			firstEntry = &e
		}
	}

	if firstEntry != nil {
		dst := ensureCopy()
		dst["context_id"] = firstEntry.ID.String()
		dst["context_ids"] = contextIDs
		dst["context_indexed"] = true
		dst["context_bytes"] = firstEntry.ContentBytes
		dst["context_lines"] = firstEntry.LineCount
		dst["context_hint"] = formatContextHint(outputTruncated, len(contextIDs) > 1, app.Config().ToolMode != "legacy")
	}

	if spill != nil && spilledFieldsNeeded > 0 && spilledFieldsIndexed == spilledFieldsNeeded {
		_ = os.Remove(spillPath)
		dst := ensureCopy()
		delete(dst, "spill_path")
	}

	if out != nil {
		return applySecretMask(out)
	}
	return applySecretMask(res)
}

func orderedPostProcessFields(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		pa, pb := fieldOrderPriority(a), fieldOrderPriority(b)
		if pa != pb {
			return cmp.Compare(pa, pb)
		}
		return strings.Compare(a, b)
	})
	return keys
}

func fieldOrderPriority(field string) int {
	switch field {
	case "stdout":
		return 0
	case "stderr":
		return 1
	default:
		return 2
	}
}

func headTailExcerpt(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes < 96 {
		return safefs.TruncateUTF8(s, maxBytes)
	}
	headBudget := maxBytes * 3 / 10
	head := safefs.TruncateUTF8(s, headBudget)
	placeholder := fmt.Sprintf("\n... [truncated %d bytes] ...\n", len(s))
	tailBudget := maxBytes - len(head) - len(placeholder)
	if tailBudget <= 0 {
		return safefs.TruncateUTF8(s, maxBytes)
	}
	tailStart := len(s) - tailBudget
	if tailStart < len(head) {
		tailStart = len(head)
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	omitted := tailStart - len(head)
	if omitted <= 0 {
		return safefs.TruncateUTF8(s, maxBytes)
	}
	marker := fmt.Sprintf("\n... [truncated %d bytes] ...\n", omitted)
	for len(head)+len(marker)+len(s[tailStart:]) > maxBytes && tailStart < len(s) {
		tailStart++
		for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
			tailStart++
		}
		marker = fmt.Sprintf("\n... [truncated %d bytes] ...\n", tailStart-len(head))
	}
	return head + marker + s[tailStart:]
}

func formatContextHint(truncated, multiField, compact bool) string {
	how := `context_mode(action=query|read_range, entry_id=...)`
	if compact {
		how = `inspect(name="context_mode", args={"action":"query"|"read_range", "entry_id":"..."})`
	}
	if truncated {
		if multiField {
			return "Output exceeded capture cap and was truncated; captured prefixes indexed locally (see context_ids). Use " + how + " to inspect."
		}
		return "Output exceeded capture cap and was truncated; captured prefix indexed locally. Use " + how + " to inspect."
	}
	if multiField {
		return "Full output indexed locally across multiple fields (see context_ids); use " + how + " to inspect."
	}
	return "Full output indexed locally; use " + how + " to inspect."
}

func isManagedSpillFile(path string) bool {
	return filepath.Clean(filepath.Dir(path)) == filepath.Clean(os.TempDir()) &&
		strings.HasPrefix(filepath.Base(path), execSpillFilePrefix)
}

func readExecSpillFile(path string) (*execSpillPayload, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var payload execSpillPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func (app *Application) outputIndexThreshold() int {
	cfg := app.Config()
	if cfg.MaxOutputChars > 0 && cfg.MaxOutputChars < defaultOutputIndexThreshold {
		return max(512, cfg.MaxOutputChars)
	}
	return defaultOutputIndexThreshold
}

func normalizeStructToMap(res any) (map[string]any, bool) {
	if res == nil {
		return nil, false
	}
	rv := reflect.ValueOf(res)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, false
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil, false
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || len(m) == 0 {
		return nil, false
	}
	return m, true
}
