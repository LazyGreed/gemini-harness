package semantic_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestMultiRepoPerModuleGoModResolution(t *testing.T) {
	root := t.TempDir()

	// No go.mod at workspace root; two independent Go modules in subdirectories.
	writeRepoFile(t, root, "repoA/go.mod", "module example.com/repoa\n\ngo 1.25.0\n")
	writeRepoFile(t, root, "repoA/internal/core/core.go", `package core

func BuildCore() string { return "ok" }
`)
	writeRepoFile(t, root, "repoA/cmd/app/main.go", `package main

import "example.com/repoa/internal/core"

func main() {
	_ = core.BuildCore()
}
`)

	writeRepoFile(t, root, "repoB/go.mod", "module example.com/repob\n\ngo 1.25.0\n")
	writeRepoFile(t, root, "repoB/pkg/lib/lib.go", `package lib

func Helper() int { return 7 }
`)
	writeRepoFile(t, root, "repoB/pkg/api/api.go", `package api

import "example.com/repob/pkg/lib"

func Serve() int { return lib.Helper() }
`)

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// repoA/cmd/app should resolve example.com/repoa/internal/core -> repoA/internal/core.
	appImports, _ := idx.Dependencies("repoA/cmd/app")
	if !slices.Contains(appImports, "repoA/internal/core") {
		t.Fatalf("expected repoA/cmd/app to import repoA/internal/core, got %v", appImports)
	}
	// Full import path query should also resolve to repoA/internal/core.
	_, coreDeps := idx.Dependencies("example.com/repoa/internal/core")
	if !slices.Equal(coreDeps, []string{"repoA/cmd/app"}) {
		t.Fatalf("expected repoA/cmd/app dependent of example.com/repoa/internal/core, got %v", coreDeps)
	}

	// AffectedFiles on repoA/internal/core/core.go should find repoA/cmd/app/main.go.
	affected := idx.AffectedFiles([]string{"repoA/internal/core/core.go"})
	if !slices.Equal(affected.DirectDependents, []string{"repoA/cmd/app/main.go"}) {
		t.Fatalf("unexpected repoA direct dependents: %+v", affected)
	}

	// repoB should resolve independently.
	affectedB := idx.AffectedFiles([]string{"repoB/pkg/lib/lib.go"})
	if !slices.Equal(affectedB.DirectDependents, []string{"repoB/pkg/api/api.go"}) {
		t.Fatalf("unexpected repoB direct dependents: %+v", affectedB)
	}
}

func TestReferencesInPathAndVenvPrefixExclusion(t *testing.T) {
	root := t.TempDir()

	writeRepoFile(t, root, "pkgA/a.go", "package pkga\nfunc SharedCall() {}\nfunc UseA() { SharedCall() }\n")
	writeRepoFile(t, root, "pkgB/b.go", "package pkgb\nfunc UseB() { SharedCall() }\n")
	writeRepoFile(t, root, ".venv-lamq/lib/ignored.py", "def VenvHidden():\n    SharedCall()\n")

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	if syms := idx.Symbols("VenvHidden", "", 10); len(syms) != 0 {
		t.Fatalf("expected .venv-lamq to be excluded, got %+v", syms)
	}

	allRefs := idx.References("SharedCall", 10)
	if len(allRefs) != 2 {
		t.Fatalf("expected 2 total references, got %+v", allRefs)
	}
	scopedA := idx.ReferencesInPath("SharedCall", "pkgA", 10)
	if len(scopedA) != 1 || scopedA[0].File != "pkgA/a.go" {
		t.Fatalf("expected 1 reference in pkgA, got %+v", scopedA)
	}
	scopedFile := idx.ReferencesInPath("SharedCall", "pkgB/b.go", 10)
	if len(scopedFile) != 1 || scopedFile[0].File != "pkgB/b.go" {
		t.Fatalf("expected 1 reference in pkgB/b.go, got %+v", scopedFile)
	}
}

func TestPythonDocstringSkippingAndScriptTopLevelScope(t *testing.T) {
	root := t.TempDir()

	writeRepoFile(t, root, "app.py", `"""Module docstring mentioning FakeDocSymbol and def phantom_fn(): pass"""

class Processor:
    """
    Multi-line docstring mentioning DocstringWord
    def fake_inside_docstring():
        pass
    """
    def run(self, x):
        '''Single-line triple single-quote DocSingleQuote'''
        return real_helper(x)
`)

	writeRepoFile(t, root, "app.ts", `export const TOP_EXPORTED = 1;
const TOP_LOCAL = 2;
let topVar = 3;

export function compute(x: number): number {
  const localConst = x + TOP_LOCAL;
  let localLet = localConst + 1;
  var localVar = localLet + 1;
  return localVar;
}
`)

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Python docstring words must not appear as references or symbols.
	for _, bogus := range []string{"FakeDocSymbol", "DocstringWord", "DocSingleQuote"} {
		if refs := idx.References(bogus, 10); len(refs) != 0 {
			t.Fatalf("docstring word %q leaked into references: %+v", bogus, refs)
		}
	}
	if syms := idx.Symbols("fake_inside_docstring", "", 10); len(syms) != 0 {
		t.Fatalf("fake def inside docstring leaked into symbols: %+v", syms)
	}
	// Real method inside class after docstring must still be recognized as method of Processor.
	runSyms := idx.Symbols("Processor.run", semantic.KindMethod, 5)
	if len(runSyms) != 1 || runSyms[0].Receiver != "Processor" {
		t.Fatalf("expected Processor.run method, got %+v", runSyms)
	}
	if refs := idx.References("real_helper", 5); len(refs) != 1 {
		t.Fatalf("expected real_helper reference, got %+v", refs)
	}

	// JS/TS top-level const/let indexed, function-local const/let/var NOT indexed.
	for _, want := range []string{"TOP_EXPORTED", "TOP_LOCAL", "topVar"} {
		if syms := idx.Symbols(want, "", 5); len(syms) != 1 {
			t.Fatalf("expected top-level script symbol %q, got %+v", want, syms)
		}
	}
	for _, local := range []string{"localConst", "localLet", "localVar"} {
		if syms := idx.Symbols(local, "", 5); len(syms) != 0 {
			t.Fatalf("function-local variable %q should not be indexed as symbol: %+v", local, syms)
		}
	}
}

func TestRustExtractionAndGraph(t *testing.T) {
	root := t.TempDir()

	writeRepoFile(t, root, "src/model.rs", `pub const MAX_RETRIES: usize = 3;

pub type ItemId = u64;

pub enum Status {
    Ready,
    Done,
}

pub trait Runner {
    fn execute(&self) -> Status;
}

pub struct Worker {
    pub id: ItemId,
}

impl Runner for Worker {
    fn execute(&self) -> Status {
        Status::Ready
    }
}
`)

	writeRepoFile(t, root, "src/lib.rs", `pub mod model;
use crate::model::{Worker, Runner, MAX_RETRIES};

pub fn run_worker(w: &Worker) -> usize {
    let _ = w.execute();
    MAX_RETRIES
}
`)

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	wantSymbols := map[string]semantic.SymbolKind{
		"MAX_RETRIES": semantic.KindConst,
		"ItemId":      semantic.KindType,
		"Status":      semantic.KindEnum,
		"Runner":      semantic.KindTrait,
		"Worker":      semantic.KindStruct,
		"model":       semantic.KindModule,
		"run_worker":  semantic.KindFunc,
	}
	for name, kind := range wantSymbols {
		syms := idx.Symbols(name, kind, 10)
		if len(syms) == 0 || syms[0].Name != name || syms[0].Kind != kind {
			t.Fatalf("Rust symbol %q (%s) missing, got %+v", name, kind, syms)
		}
	}
	if implSyms := idx.Symbols("Worker", semantic.KindImpl, 5); len(implSyms) != 1 || implSyms[0].Receiver != "Runner" {
		t.Fatalf("expected impl Runner for Worker, got %+v", implSyms)
	}
	if methSyms := idx.Symbols("Worker.execute", semantic.KindMethod, 5); len(methSyms) != 1 {
		t.Fatalf("expected Worker.execute method, got %+v", methSyms)
	}
	if refs := idx.References("MAX_RETRIES", 10); len(refs) != 1 || refs[0].File != "src/lib.rs" {
		t.Fatalf("expected MAX_RETRIES ref in src/lib.rs, got %+v", refs)
	}

	affected := idx.AffectedFiles([]string{"src/model.rs"})
	if !slices.Equal(affected.DirectDependents, []string{"src/lib.rs"}) {
		t.Fatalf("expected src/lib.rs to depend on src/model.rs, got %+v", affected)
	}
}

func TestRefreshPathsIncrementalUpdate(t *testing.T) {
	root := t.TempDir()
	writeRepoFile(t, root, "a.go", "package demo\nfunc OrigFunc() {}\n")
	bPath := writeRepoFile(t, root, "b.go", "package demo\nfunc TempFunc() {}\n")

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Modify a.go, add c.go, delete b.go, then call RefreshPaths only for those paths.
	writeRepoFile(t, root, "a.go", "package demo\nfunc RenamedFunc() {}\n")
	cPath := writeRepoFile(t, root, "c.go", "package demo\nfunc AddedFunc() { RenamedFunc() }\n")
	if err := os.Remove(bPath); err != nil {
		t.Fatal(err)
	}

	if err := idx.RefreshPaths(context.Background(), []string{"a.go", bPath, cPath}); err != nil {
		t.Fatalf("RefreshPaths: %v", err)
	}

	if syms := idx.Symbols("OrigFunc", "", 5); len(syms) != 0 {
		t.Fatalf("expected OrigFunc removed, got %+v", syms)
	}
	if syms := idx.Symbols("RenamedFunc", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected RenamedFunc present, got %+v", syms)
	}
	if syms := idx.Symbols("AddedFunc", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected AddedFunc present, got %+v", syms)
	}
	if syms := idx.Symbols("TempFunc", "", 5); len(syms) != 0 {
		t.Fatalf("expected deleted TempFunc removed, got %+v", syms)
	}
	if refs := idx.References("RenamedFunc", 5); len(refs) != 1 || refs[0].File != "c.go" {
		t.Fatalf("expected reference to RenamedFunc in c.go, got %+v", refs)
	}
}

func TestSymbolsInPathFiltersBeforeTruncation(t *testing.T) {
	root := t.TempDir()

	writeRepoFile(t, root, "aaa/many.go", `package aaa
func AlphaOne() {}
func AlphaTwo() {}
func AlphaThree() {}
func AlphaFour() {}
func AlphaFive() {}
func AlphaSix() {}
`)
	writeRepoFile(t, root, "hezou/service.go", `package hezou
type HezouEngine struct{}
func RunHezou() {}
`)

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Unscoped Symbols with limit 3 truncates before reaching hezou/.
	unscoped := idx.Symbols("", "", 3)
	if len(unscoped) != 3 {
		t.Fatalf("expected 3 unscoped symbols, got %d", len(unscoped))
	}
	for _, s := range unscoped {
		if s.File != "aaa/many.go" {
			t.Fatalf("expected unscoped top-3 to be in aaa/many.go, got %+v", s)
		}
	}

	// SymbolsInPath filters node.Path before scoring/truncating so hezou/ is never dropped.
	scoped := idx.SymbolsInPath("", "hezou", "", 3)
	if len(scoped) != 2 {
		t.Fatalf("expected 2 symbols in hezou, got %+v", scoped)
	}
	scopedFunc := idx.SymbolsInPath("Run", "hezou/service.go", semantic.KindFunc, 3)
	if len(scopedFunc) != 1 || scopedFunc[0].Name != "RunHezou" {
		t.Fatalf("expected RunHezou in hezou/service.go, got %+v", scopedFunc)
	}
	allDot := idx.SymbolsInPath("HezouEngine", ".", semantic.KindStruct, 3)
	if len(allDot) != 1 || allDot[0].Name != "HezouEngine" {
		t.Fatalf("expected dot prefix to match all files, got %+v", allDot)
	}
}

func TestRefreshPathsDebouncedAsyncPersistenceFlushAndClose(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state", "semantic-index.json")

	writeRepoFile(t, root, "a.go", "package demo\nfunc InitialFunc() {}\n")

	// 1. Long debounce: RefreshPaths does not block or synchronously rewrite statePath; Flush persists it.
	idx, err := semantic.NewIndex(semantic.IndexOptions{
		Root:         root,
		StatePath:    statePath,
		SaveDebounce: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("expected statePath written by Refresh: %v", err)
	}

	writeRepoFile(t, root, "a.go", "package demo\nfunc FlushedFunc() {}\n")
	if err := idx.RefreshPaths(context.Background(), []string{"a.go"}); err != nil {
		t.Fatalf("RefreshPaths: %v", err)
	}
	if syms := idx.Symbols("FlushedFunc", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected in-memory index updated immediately, got %+v", syms)
	}
	// Disk state should not have been rewritten synchronously while debounce is 10s.
	if infoAfter, err := os.Stat(statePath); err != nil || !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("expected RefreshPaths to defer disk write, before=%v after=%v err=%v", infoBefore.ModTime(), infoAfter.ModTime(), err)
	}
	if err := idx.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reloaded, err := semantic.NewIndex(semantic.IndexOptions{Root: root, StatePath: statePath})
	if err != nil {
		t.Fatal(err)
	}
	if syms := reloaded.Symbols("FlushedFunc", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected FlushedFunc persisted on disk after Flush, got %+v", syms)
	}
	_ = reloaded.Close()

	// 2. Short debounce: RefreshPaths persists asynchronously after debounce window, and Close flushes final edit.
	idxShort, err := semantic.NewIndex(semantic.IndexOptions{
		Root:         root,
		StatePath:    statePath,
		SaveDebounce: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, root, "a.go", "package demo\nfunc DebouncedFunc() {}\n")
	if err := idxShort.RefreshPaths(context.Background(), []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	testutil.WaitUntil(t, 2*time.Second, "debounced async semantic-index persistence", func() bool {
		probe, err := semantic.NewIndex(semantic.IndexOptions{Root: root, StatePath: statePath})
		if err != nil {
			return false
		}
		defer probe.Close()
		return len(probe.Symbols("DebouncedFunc", semantic.KindFunc, 5)) == 1
	})

	writeRepoFile(t, root, "a.go", "package demo\nfunc ClosedFunc() {}\n")
	if err := idxShort.RefreshPaths(context.Background(), []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	if err := idxShort.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	finalReload, err := semantic.NewIndex(semantic.IndexOptions{Root: root, StatePath: statePath})
	if err != nil {
		t.Fatal(err)
	}
	defer finalReload.Close()
	if syms := finalReload.Symbols("ClosedFunc", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected ClosedFunc persisted by Close, got %+v", syms)
	}
}
