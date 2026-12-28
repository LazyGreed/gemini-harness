package semantic_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
)

func TestSemanticSaveStateRoundTripAndPerms(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "cache", "semantic-index.json")

	writeRepoFile(t, root, "go.mod", "module example.com/roundtrip\n\ngo 1.26.0\n")
	writeRepoFile(t, root, "internal/a/a.go", "package a\nfunc Alpha() int { return 1 }\n")
	writeRepoFile(t, root, "internal/b/b.go", "package b\nimport \"example.com/roundtrip/internal/a\"\nfunc Beta() int { return a.Alpha() }\n")

	idx, err := semantic.NewIndex(semantic.IndexOptions{
		Root:      root,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	stats, err := idx.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if stats.IndexedFiles != 2 {
		t.Fatalf("IndexedFiles = %d, want 2", stats.IndexedFiles)
	}

	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat statePath: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("statePath perm = %04o, want 0600", info.Mode().Perm())
	}

	reloaded, err := semantic.NewIndex(semantic.IndexOptions{
		Root:      root,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatalf("reload NewIndex: %v", err)
	}
	if syms := reloaded.Symbols("Alpha", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected Alpha after reload, got %+v", syms)
	}
	imports, deps := reloaded.Dependencies("internal/a")
	if len(imports) != 0 || !slices.Equal(deps, []string{"internal/b"}) {
		t.Fatalf("unexpected internal/a deps after reload: imports=%v deps=%v", imports, deps)
	}
	st2, err := reloaded.Refresh(context.Background())
	if err != nil {
		t.Fatalf("reloaded Refresh: %v", err)
	}
	if st2.IndexedFiles != 0 || st2.SkippedFiles != 2 {
		t.Fatalf("expected unchanged files skipped after reload, got %+v", st2)
	}
}

func TestSemanticLoadStateDiscardsEmptyAndTruncatedCache(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{name: "empty file", payload: ""},
		{name: "truncated json", payload: `{"version":1,"files":{"a.go":`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeRepoFile(t, root, "go.mod", "module example.com/rebuild\n\ngo 1.26.0\n")
			writeRepoFile(t, root, "main.go", "package main\nfunc RebuildMe() {}\n")

			statePath := filepath.Join(t.TempDir(), "semantic-index.json")
			if err := os.WriteFile(statePath, []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}

			var logs []string
			idx, err := semantic.NewIndex(semantic.IndexOptions{
				Root:      root,
				StatePath: statePath,
				Logf: func(format string, args ...any) {
					logs = append(logs, fmt.Sprintf(format, args...))
				},
			})
			if err != nil {
				t.Fatalf("NewIndex failed on %s: %v", tc.name, err)
			}
			if len(logs) == 0 || !strings.Contains(logs[0], "discarded for rebuild") {
				t.Fatalf("expected discard warning log for %s, got %v", tc.name, logs)
			}
			if _, err := idx.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh after discard failed: %v", err)
			}
			if syms := idx.Symbols("RebuildMe", semantic.KindFunc, 5); len(syms) != 1 {
				t.Fatalf("expected RebuildMe after rebuild, got %+v", syms)
			}
		})
	}

	t.Run("unsupported schema version still errors", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(t.TempDir(), "semantic-index.json")
		if err := os.WriteFile(statePath, []byte(`{"version":999,"files":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := semantic.NewIndex(semantic.IndexOptions{
			Root:      root,
			StatePath: statePath,
		}); err == nil || !strings.Contains(err.Error(), "unsupported semantic index state version") {
			t.Fatalf("expected unsupported version error, got %v", err)
		}
	})
}
