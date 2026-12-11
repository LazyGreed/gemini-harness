package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func toJSONMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFileSearchUnifiedContextAndOutputMode(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	ws := app.Config().WorkspaceRoot
	if err := os.WriteFile(filepath.Join(ws, "one.txt"), []byte("before\nneedle_here\nafter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "two.txt"), []byte("needle_here\nneedle_here\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Files output_mode routed via search.Searcher.
	res, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{"pattern": "needle_here", "output_mode": "files"},
	})
	if err != nil {
		t.Fatalf("file_search files mode: %v", err)
	}
	m := toJSONMap(t, res)
	if m["output_mode"] != "files" {
		t.Fatalf("expected output_mode=files, got %+v", m)
	}
	if _, hasEngine := m["engine"]; !hasEngine {
		t.Fatalf("expected search.Searcher engine field, got %+v", m)
	}

	// Count output_mode.
	res, err = app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{"pattern": "needle_here", "output_mode": "count"},
	})
	if err != nil {
		t.Fatalf("file_search count mode: %v", err)
	}
	m = toJSONMap(t, res)
	if m["output_mode"] != "count" {
		t.Fatalf("expected output_mode=count, got %+v", m)
	}

	// Context lines.
	res, err = app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "file_search",
		"args": map[string]any{"pattern": "needle_here", "path": "one.txt", "context_lines": 1},
	})
	if err != nil {
		t.Fatalf("file_search context_lines: %v", err)
	}
	m = toJSONMap(t, res)
	raw, _ := json.Marshal(m)
	if !strings.Contains(string(raw), "before") || !strings.Contains(string(raw), "after") {
		t.Fatalf("expected context lines before/after in result, got %s", raw)
	}
}

func TestSemanticNavReferencesPathScopedAndEditAutoRefresh(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	ws := app.Config().WorkspaceRoot
	if err := os.MkdirAll(filepath.Join(ws, "pkga"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "pkgb"), 0o755); err != nil {
		t.Fatal(err)
	}
	aSrc := "package pkga\n\nfunc TargetHelper() int { return 1 }\nfunc CallA() int { return TargetHelper() }\n"
	bSrc := "package pkgb\n\nfunc CallB() int { return TargetHelper() }\n"
	if err := os.WriteFile(filepath.Join(ws, "pkga", "a.go"), []byte(aSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkgb", "b.go"), []byte(bSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "refresh"},
	}); err != nil {
		t.Fatalf("semantic_nav refresh: %v", err)
	}

	// Path-scoped references should only include pkga.
	refRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "references", "symbol": "TargetHelper", "path": "pkga"},
	})
	if err != nil {
		t.Fatalf("semantic_nav references: %v", err)
	}
	refRaw, _ := json.Marshal(refRes)
	if !strings.Contains(string(refRaw), "pkga/a.go") || strings.Contains(string(refRaw), "pkgb/b.go") {
		t.Fatalf("expected references scoped to pkga only, got %s", refRaw)
	}

	// Edit pkga/a.go via file_edit and confirm semantic index auto-refreshes without re-indexing.
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"path":     "pkga/a.go",
			"old_text": "func CallA() int { return TargetHelper() }",
			"new_text": "func CallA() int { return TargetHelper() }\nfunc AutoRefreshedSymbol() int { return 2 }",
		},
	}); err != nil {
		t.Fatalf("file_edit: %v", err)
	}

	symRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "symbols", "query": "AutoRefreshedSymbol"},
	})
	if err != nil {
		t.Fatalf("semantic_nav symbols after edit: %v", err)
	}
	symRaw, _ := json.Marshal(symRes)
	if !strings.Contains(string(symRaw), "AutoRefreshedSymbol") {
		t.Fatalf("expected AutoRefreshedSymbol after file_edit auto-refresh, got %s", symRaw)
	}
}

func TestContextModeRegexAndLineNumbers(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	idxRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "context_mode",
		"args": map[string]any{
			"action":  "index",
			"source":  "sample-doc",
			"content": "line one alpha\nline two error_404\nline three omega\n",
		},
	})
	if err != nil {
		t.Fatalf("context_mode index: %v", err)
	}
	idxMap := toJSONMap(t, idxRes)
	entryMap, _ := idxMap["entry"].(map[string]any)
	entryID, _ := entryMap["id"].(string)
	if entryID == "" {
		t.Fatalf("expected entry.id, got %+v", idxMap)
	}

	// Query with regex=true and line_numbers=false.
	qRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "context_mode",
		"args": map[string]any{
			"action":       "query",
			"entry_id":     entryID,
			"query":        `error_\d+`,
			"regex":        true,
			"line_numbers": false,
		},
	})
	if err != nil {
		t.Fatalf("context_mode regex query: %v", err)
	}
	qRaw, _ := json.Marshal(qRes)
	if !strings.Contains(string(qRaw), "error_404") {
		t.Fatalf("expected regex query match for error_404, got %s", qRaw)
	}

	// read_range with line_numbers=false vs line_numbers=true.
	rrFalse, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "context_mode",
		"args": map[string]any{
			"action":       "read_range",
			"entry_id":     entryID,
			"start_line":   1,
			"end_line":     2,
			"line_numbers": false,
		},
	})
	if err != nil {
		t.Fatalf("context_mode read_range line_numbers=false: %v", err)
	}
	rrFalseMap := toJSONMap(t, rrFalse)
	if content, _ := rrFalseMap["content"].(string); strings.HasPrefix(content, "1:") {
		t.Fatalf("expected no line number prefix when line_numbers=false, got %q", content)
	}

	rrTrue, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "context_mode",
		"args": map[string]any{
			"action":       "read_range",
			"entry_id":     entryID,
			"start_line":   1,
			"end_line":     2,
			"line_numbers": true,
		},
	})
	if err != nil {
		t.Fatalf("context_mode read_range line_numbers=true: %v", err)
	}
	rrTrueMap := toJSONMap(t, rrTrue)
	if content, _ := rrTrueMap["content"].(string); !strings.Contains(content, "1:") {
		t.Fatalf("expected line number prefix when line_numbers=true, got %q", content)
	}
}

func TestSessionHandoffCompactVsFull(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	// Start a short job and wait for it to finish so we have a terminal job.
	startMap := v020Call(t, app, "act", "job_start", map[string]any{"command": "echo done"})
	jobID, _ := startMap["job_id"].(string)
	if jobID == "" {
		jobID, _ = startMap["id"].(string)
	}
	if jobID == "" {
		t.Fatalf("missing job_id in %+v", startMap)
	}
	v020Call(t, app, "inspect", "job_inspect", map[string]any{"job_id": jobID, "cursor": 0, "wait_sec": 5})

	// Default (compact, full=false): terminal job excluded, terminal_job_count >= 1, idle LSPs collapsed.
	cm := v020Call(t, app, "inspect", "session_handoff", map[string]any{})
	if jobs, _ := cm["jobs"].([]any); len(jobs) != 0 {
		t.Fatalf("expected 0 active jobs in compact session_handoff, got %+v", jobs)
	}
	if tc, _ := cm["terminal_job_count"].(float64); tc < 1 {
		t.Fatalf("expected terminal_job_count >= 1 in compact session_handoff, got %+v", cm["terminal_job_count"])
	}
	if lspMap, ok := cm["lsp"].(map[string]any); ok {
		if _, hasAvail := lspMap["available_languages"]; !hasAvail {
			t.Fatalf("expected available_languages in compact session_handoff lsp, got %+v", lspMap)
		}
	}

	// Full (full=true): terminal job included in jobs.
	fm := v020Call(t, app, "inspect", "session_handoff", map[string]any{"full": true})
	if jobs, _ := fm["jobs"].([]any); len(jobs) == 0 {
		t.Fatalf("expected terminal job included in full session_handoff, got %+v", fm)
	}
	_ = ctx
}
