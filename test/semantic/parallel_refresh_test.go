package semantic_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
)

func TestParallelRefreshIsDeterministicAndRaceFree(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state", "semantic-index.json")

	writeRepoFile(t, root, "go.mod", "module example.com/parallel\n\ngo 1.25.0\n")
	writeRepoFile(t, root, "pkg/base/base.go", "package base\n\ntype Item struct{ ID int }\nfunc Build(id int) Item { return Item{ID: id} }\n")

	const numGo = 12
	var goPaths []string
	for i := range numGo {
		rel := fmt.Sprintf("pkg/worker%02d/worker.go", i)
		src := fmt.Sprintf(`package worker%02d

import "example.com/parallel/pkg/base"

func Run%02d(id int) base.Item {
	return base.Build(id + %d)
}
`, i, i, i)
		goPaths = append(goPaths, writeRepoFile(t, root, rel, src))
	}
	writeRepoFile(t, root, "web/util.ts", "export function formatLabel(v: string): string { return v.trim(); }\n")
	writeRepoFile(t, root, "web/view.ts", "import { formatLabel } from './util.js';\nexport class View { show(x: string) { return formatLabel(x); } }\n")
	writeRepoFile(t, root, "py/math_util.py", "def double(n):\n    return n * 2\n")
	writeRepoFile(t, root, "py/job.py", "from .math_util import double\ndef run(n):\n    return double(n)\n")
	writeRepoFile(t, root, "rs/lib.rs", "pub fn helper(v: i32) -> i32 { v + 1 }\n")

	type snapshot struct {
		Graph  semantic.DependencyGraph `json:"graph"`
		Syms   []semantic.Symbol        `json:"symbols"`
		Refs   []semantic.Reference     `json:"refs"`
		Files  map[string]int           `json:"files"`
		TotalF int                      `json:"total_files"`
	}
	capture := func(t *testing.T, idx *semantic.Index, st semantic.IndexStats) snapshot {
		t.Helper()
		syms := idx.Symbols("", "", 0)
		refs := idx.References("Build", 0)
		fileSyms := make(map[string]int, numGo+6)
		for _, sym := range syms {
			fileSyms[sym.File]++
		}
		return snapshot{
			Graph:  idx.Graph(),
			Syms:   syms,
			Refs:   refs,
			Files:  fileSyms,
			TotalF: st.TotalFiles,
		}
	}

	idx, err := semantic.NewIndex(semantic.IndexOptions{
		Root:      root,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	defer idx.Close()

	st1, err := idx.Refresh(context.Background())
	if err != nil {
		t.Fatalf("initial Refresh: %v", err)
	}
	if st1.TotalFiles != numGo+6 || st1.IndexedFiles != numGo+6 {
		t.Fatalf("unexpected initial stats: %+v", st1)
	}
	wantJSON, err := json.Marshal(capture(t, idx, st1))
	if err != nil {
		t.Fatalf("marshal baseline snapshot: %v", err)
	}

	// Repeatedly bump mtimes (forcing SHA-256 re-reads across workers) and refresh
	// from fresh indexes while concurrent readers access the live index.
	baseTime := time.Now().Add(time.Minute).Truncate(time.Second)
	for iter := range 4 {
		ts := baseTime.Add(time.Duration(iter+1) * time.Second)
		for _, p := range goPaths {
			if err := os.Chtimes(p, ts, ts); err != nil {
				t.Fatalf("chtimes %s: %v", p, err)
			}
		}

		readCtx, cancelReads := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for readCtx.Err() == nil {
				_ = idx.Graph()
				_ = idx.Symbols("Run", semantic.KindFunc, 10)
				_ = idx.References("Build", 10)
				_, _ = idx.File("pkg/base/base.go")
			}
		}()

		st, err := idx.Refresh(context.Background())
		cancelReads()
		wg.Wait()
		if err != nil {
			t.Fatalf("refresh %d: %v", iter, err)
		}
		if st.TotalFiles != numGo+6 || st.SkippedFiles != numGo+6 || st.IndexedFiles != 0 {
			t.Fatalf("refresh %d expected hash-skip stats, got %+v", iter, st)
		}

		gotJSON, err := json.Marshal(capture(t, idx, st))
		if err != nil {
			t.Fatalf("marshal snapshot %d: %v", iter, err)
		}
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("refresh %d produced non-deterministic output:\ngot:  %s\nwant: %s", iter, gotJSON, wantJSON)
		}
	}

	// Fresh index without persisted state must produce the exact same snapshot.
	fresh, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatalf("fresh NewIndex: %v", err)
	}
	stFresh, err := fresh.Refresh(context.Background())
	if err != nil {
		t.Fatalf("fresh Refresh: %v", err)
	}
	freshJSON, err := json.Marshal(capture(t, fresh, stFresh))
	if err != nil {
		t.Fatalf("marshal fresh snapshot: %v", err)
	}
	if string(freshJSON) != string(wantJSON) {
		t.Fatalf("fresh index produced non-deterministic output:\ngot:  %s\nwant: %s", freshJSON, wantJSON)
	}
}
