package search_test

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/search"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestSearchContextLinesNativeRipgrepAndGoAST(t *testing.T) {
	root := t.TempDir()
	testutil.WriteFile(t, filepath.Join(root, "sample.txt"), "line1\nline2\nMATCH_TARGET here\nline4\nline5\n")
	testutil.WriteFile(t, filepath.Join(root, "pkg", "code.go"), "package pkg\n\n// doc line\nfunc TargetFunc() {\n\t_ = 1\n}\n")

	ctx := context.Background()

	// Native engine with context_lines=2.
	nativeSearcher, err := search.NewWithOptions(root, search.Options{DisableRipgrep: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text:         "MATCH_TARGET",
		Mode:         search.ModeText,
		ContextLines: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "native" || len(res.Matches) != 1 {
		t.Fatalf("unexpected native result: %+v", res)
	}
	if !slices.Equal(res.Matches[0].ContextBefore, []string{"line1", "line2"}) {
		t.Fatalf("unexpected native ContextBefore: %#v", res.Matches[0].ContextBefore)
	}
	if !slices.Equal(res.Matches[0].ContextAfter, []string{"line4", "line5"}) {
		t.Fatalf("unexpected native ContextAfter: %#v", res.Matches[0].ContextAfter)
	}

	// Go AST with context_lines=1.
	goRes, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text:         "TargetFunc",
		Mode:         search.ModeGo,
		ContextLines: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(goRes.Matches) != 1 || !slices.Equal(goRes.Matches[0].ContextBefore, []string{"// doc line"}) || !slices.Equal(goRes.Matches[0].ContextAfter, []string{"\t_ = 1"}) {
		t.Fatalf("unexpected go-ast context: %+v", goRes.Matches)
	}

	// Ripgrep engine with context_lines=2 (and clamping >10).
	if _, err := exec.LookPath("rg"); err == nil {
		rgSearcher, err := search.New(root)
		if err != nil {
			t.Fatal(err)
		}
		rgRes, err := rgSearcher.SymbolSearch(ctx, search.Query{
			Text:         "MATCH_TARGET",
			Mode:         search.ModeText,
			ContextLines: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rgRes.Engine != "ripgrep" || len(rgRes.Matches) != 1 {
			t.Fatalf("unexpected ripgrep result: %+v", rgRes)
		}
		if !slices.Equal(rgRes.Matches[0].ContextBefore, []string{"line1", "line2"}) {
			t.Fatalf("unexpected ripgrep ContextBefore: %#v", rgRes.Matches[0].ContextBefore)
		}
		if !slices.Equal(rgRes.Matches[0].ContextAfter, []string{"line4", "line5"}) {
			t.Fatalf("unexpected ripgrep ContextAfter: %#v", rgRes.Matches[0].ContextAfter)
		}
	}
}

func TestSearchOutputModesAndCallCompatibility(t *testing.T) {
	root := t.TempDir()
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "needle one\nneedle two\n")
	testutil.WriteFile(t, filepath.Join(root, "b.txt"), "needle three\n")
	testutil.WriteFile(t, filepath.Join(root, "c.txt"), "nothing here\n")

	ctx := context.Background()
	engines := []struct {
		name string
		opts search.Options
	}{
		{name: "native", opts: search.Options{DisableRipgrep: true}},
	}
	if _, err := exec.LookPath("rg"); err == nil {
		engines = append(engines, struct {
			name string
			opts search.Options
		}{name: "ripgrep", opts: search.Options{}})
	}

	for _, tc := range engines {
		t.Run(tc.name, func(t *testing.T) {
			s, err := search.NewWithOptions(root, tc.opts)
			if err != nil {
				t.Fatal(err)
			}

			// output_mode=files
			filesRes, err := s.SymbolSearch(ctx, search.Query{
				Text:       "needle",
				Mode:       search.ModeText,
				OutputMode: search.OutputModeFiles,
			})
			if err != nil {
				t.Fatal(err)
			}
			if filesRes.OutputMode != search.OutputModeFiles || filesRes.Count != 2 || !slices.Equal(filesRes.Files, []string{"a.txt", "b.txt"}) {
				t.Fatalf("%s files mode mismatch: %+v", tc.name, filesRes)
			}
			if len(filesRes.Matches) != 0 {
				t.Fatalf("%s files mode should not populate Matches: %+v", tc.name, filesRes.Matches)
			}

			// output_mode=count
			countRes, err := s.SymbolSearch(ctx, search.Query{
				Text:       "needle",
				Mode:       search.ModeText,
				OutputMode: search.OutputModeCount,
			})
			if err != nil {
				t.Fatal(err)
			}
			wantCounts := []search.FileCount{
				{Path: "a.txt", Count: 2},
				{Path: "b.txt", Count: 1},
			}
			if countRes.OutputMode != search.OutputModeCount || countRes.Count != 3 || !slices.Equal(countRes.FileCounts, wantCounts) {
				t.Fatalf("%s count mode mismatch: %+v", tc.name, countRes)
			}

			// Invalid output_mode rejected.
			if _, err := s.SymbolSearch(ctx, search.Query{Text: "needle", OutputMode: "bogus"}); err == nil {
				t.Fatalf("%s expected error for invalid output_mode", tc.name)
			}

			// Call with pattern vs query on file_search.
			outPattern, err := s.Call(ctx, "file_search", map[string]any{
				"pattern":     "needle",
				"output_mode": "files",
			})
			if err != nil {
				t.Fatal(err)
			}
			pm := outPattern.(map[string]any)
			if pm["output_mode"] != "files" || pm["count"] != 2 {
				t.Fatalf("%s unexpected file_search(pattern) result: %+v", tc.name, pm)
			}

			outQuery, err := s.Call(ctx, "file_search", map[string]any{
				"query":         "needle",
				"output_mode":   "matches",
				"context_lines": 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			qm := outQuery.(map[string]any)
			if qm["output_mode"] != "matches" || qm["count"] != 3 {
				t.Fatalf("%s unexpected file_search(query) result: %+v", tc.name, qm)
			}
		})
	}
}

func TestSearchUnifiedIgnoredDirsAndEarlyStop(t *testing.T) {
	root := t.TempDir()
	testutil.WriteFile(t, filepath.Join(root, "src", "keep.txt"), "SECRET_NEEDLE\n")
	for _, ignored := range []string{
		".git", ".harness", ".wt", "node_modules", "dist", "target",
		"vendor", "build", "__pycache__", ".venv", ".venv-lamq",
	} {
		testutil.WriteFile(t, filepath.Join(root, ignored, "skip.txt"), "SECRET_NEEDLE\n")
	}

	ctx := context.Background()
	for _, disableRG := range []bool{true, false} {
		if !disableRG {
			if _, err := exec.LookPath("rg"); err != nil {
				continue
			}
		}
		s, err := search.NewWithOptions(root, search.Options{DisableRipgrep: disableRG})
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.SymbolSearch(ctx, search.Query{
			Text: "SECRET_NEEDLE",
			Mode: search.ModeText,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Count != 1 || len(res.Matches) != 1 || res.Matches[0].Path != "src/keep.txt" {
			t.Fatalf("disableRG=%v leaked ignored dirs: %+v", disableRG, res)
		}
	}

	// Verify streaming early-stop truncation with ripgrep when many matches exist.
	if _, err := exec.LookPath("rg"); err == nil {
		manyRoot := t.TempDir()
		var buf string
		for i := 0; i < 200; i++ {
			buf += fmt.Sprintf("match_token_%03d\n", i)
		}
		testutil.WriteFile(t, filepath.Join(manyRoot, "big.txt"), buf)
		s, err := search.New(manyRoot)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.SymbolSearch(ctx, search.Query{
			Text:       "match_token_",
			Mode:       search.ModeText,
			MaxResults: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Engine != "ripgrep" || res.Count != 5 || !res.Truncated {
			t.Fatalf("expected truncated streaming ripgrep result (5), got %+v", res)
		}
	}
}
