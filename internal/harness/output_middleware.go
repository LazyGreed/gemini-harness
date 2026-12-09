package harness

import (
	"context"
	"log"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

const (
	defaultOutputIndexThreshold = 4096
	defaultOutputExcerptBytes   = 2048
)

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
	if skipPostProcessOps[opName] {
		return res
	}
	m, ok := res.(map[string]any)
	if !ok || len(m) == 0 {
		return res
	}
	threshold := app.outputIndexThreshold()
	excerptLimit := min(defaultOutputExcerptBytes, threshold)

	var out map[string]any
	ensureCopy := func() map[string]any {
		if out == nil {
			out = make(map[string]any, len(m)+4)
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}

	for field, rawVal := range m {
		text, isStr := rawVal.(string)
		if !isStr || text == "" {
			continue
		}
		if maskableFields[field] && app.masking != nil {
			masked := app.masking.Mask(text)
			if masked.Masked != text {
				dst := ensureCopy()
				dst[field] = masked.Masked
				text = masked.Masked
			}
		}
		if !indexableFields[field] || app.contextmode == nil || len(text) <= threshold {
			continue
		}
		entry, err := app.contextmode.Index(ctx, opName+":"+field, text, map[string]string{
			"tool":  opName,
			"field": field,
		})
		if err != nil {
			log.Printf("contextmode auto-index failed for %s.%s: %v", opName, field, err)
			continue
		}
		excerpt := text
		if app.masking != nil {
			excerpt = app.masking.MaskWithOptions(text, masking.MaskOptions{MaxBytes: excerptLimit}).Masked
		} else if len(excerpt) > excerptLimit {
			excerpt = excerpt[:excerptLimit]
		}
		dst := ensureCopy()
		dst[field] = excerpt
		if _, alreadySet := dst["context_id"]; !alreadySet {
			dst["context_id"] = entry.ID.String()
			dst["context_indexed"] = true
			dst["context_bytes"] = entry.ContentBytes
			dst["context_lines"] = entry.LineCount
			dst["context_hint"] = "Full output indexed locally; use context_mode(action=query|read_range, entry_id=...) to inspect."
		}
	}
	if out != nil {
		return out
	}
	return res
}

func (app *Application) outputIndexThreshold() int {
	cfg := app.Config()
	if cfg.MaxOutputChars > 0 && cfg.MaxOutputChars/2 < defaultOutputIndexThreshold {
		return max(512, cfg.MaxOutputChars/2)
	}
	return defaultOutputIndexThreshold
}
