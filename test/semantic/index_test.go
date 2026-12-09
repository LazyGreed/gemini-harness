package semantic_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
)

func writeRepoFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
	return full
}

func TestGoSymbolsReferencesAndTransitiveAffected(t *testing.T) {
	root := t.TempDir()

	writeRepoFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.25.0\n")
	writeRepoFile(t, root, "internal/core/model.go", `package core

const DefaultTimeout = 30

var GlobalFlag = true

type ID string

type Runner interface {
	Run(id ID) error
}

type Engine struct {
	Name string
}

func NewEngine(name string) *Engine {
	return &Engine{Name: name}
}

func (e *Engine) Start(id ID) error {
	return nil
}
`)
	writeRepoFile(t, root, "internal/service/service.go", `package service

import (
	"fmt"
	"example.com/demo/internal/core"
)

func Boot() error {
	eng := core.NewEngine("primary")
	fmt.Println(eng.Name, core.DefaultTimeout)
	return eng.Start(core.ID("a"))
}
`)
	writeRepoFile(t, root, "cmd/app/main.go", `package main

import "example.com/demo/internal/service"

func main() {
	_ = service.Boot()
}
`)
	// Protected and excluded directories must be ignored.
	writeRepoFile(t, root, ".git/ignored.go", "package ignored\nfunc HiddenGit() {}\n")
	writeRepoFile(t, root, "node_modules/pkg/ignored.ts", "export function hiddenNode() {}\n")

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	stats, err := idx.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if stats.TotalFiles != 3 || stats.IndexedFiles != 3 || stats.SkippedFiles != 0 {
		t.Fatalf("unexpected initial stats: %+v", stats)
	}

	// Verify symbol kinds extracted from Go AST.
	wantKinds := map[string]semantic.SymbolKind{
		"DefaultTimeout": semantic.KindConst,
		"GlobalFlag":     semantic.KindVar,
		"ID":             semantic.KindType,
		"Runner":         semantic.KindInterface,
		"Engine":         semantic.KindStruct,
		"NewEngine":      semantic.KindFunc,
		"Start":          semantic.KindMethod,
	}
	for name, kind := range wantKinds {
		syms := idx.Symbols(name, kind, 10)
		if len(syms) == 0 || syms[0].Name != name || syms[0].Kind != kind {
			t.Fatalf("Symbols(%q, %q) = %+v, want match", name, kind, syms)
		}
	}
	if syms := idx.Symbols("HiddenGit", "", 10); len(syms) != 0 {
		t.Fatalf("expected .git files to be ignored, got %+v", syms)
	}

	// Verify method receiver and qualified query.
	startSyms := idx.Symbols("Engine.Start", semantic.KindMethod, 5)
	if len(startSyms) != 1 || startSyms[0].Receiver != "*Engine" {
		t.Fatalf("expected Engine.Start method with receiver *Engine, got %+v", startSyms)
	}

	// Verify References finds cross-file usage of NewEngine and excludes its declaration.
	refs := idx.References("NewEngine", 10)
	if len(refs) != 1 || refs[0].File != "internal/service/service.go" {
		t.Fatalf("unexpected references for NewEngine: %+v", refs)
	}

	// Verify Dependencies for Go package and file.
	svcImports, svcDeps := idx.Dependencies("internal/service")
	if !slices.Contains(svcImports, "internal/core") || !slices.Contains(svcImports, "fmt") {
		t.Fatalf("unexpected service imports: %v", svcImports)
	}
	if !slices.Equal(svcDeps, []string{"cmd/app"}) {
		t.Fatalf("unexpected service dependents: %v", svcDeps)
	}
	// Full module import path should also resolve.
	coreImports, coreDeps := idx.Dependencies("example.com/demo/internal/core")
	if len(coreImports) != 0 || !slices.Equal(coreDeps, []string{"internal/service"}) {
		t.Fatalf("unexpected core deps: imports=%v dependents=%v", coreImports, coreDeps)
	}

	// Verify transitive AffectedFiles from core -> service -> cmd/app.
	affected := idx.AffectedFiles([]string{"internal/core/model.go"})
	if !slices.Equal(affected.DirectDependents, []string{"internal/service/service.go"}) {
		t.Fatalf("unexpected direct dependents: %+v", affected.DirectDependents)
	}
	if !slices.Equal(affected.TransitiveDependents, []string{"cmd/app/main.go", "internal/service/service.go"}) {
		t.Fatalf("unexpected transitive dependents: %+v", affected.TransitiveDependents)
	}
	if !slices.Equal(affected.AffectedFiles, []string{"cmd/app/main.go", "internal/core/model.go", "internal/service/service.go"}) {
		t.Fatalf("unexpected affected files: %+v", affected.AffectedFiles)
	}
	if !slices.Equal(affected.AffectedPackages, []string{"cmd/app", "internal/core", "internal/service"}) {
		t.Fatalf("unexpected affected packages: %+v", affected.AffectedPackages)
	}
}

func TestTypeScriptAndPythonExtractionAndGraph(t *testing.T) {
	root := t.TempDir()

	writeRepoFile(t, root, "web/utils.ts", `export interface UserRecord {
  id: string;
}

export type Role = "admin" | "viewer";

export const DEFAULT_ROLE: Role = "viewer";

export function formatUser(u: UserRecord): string {
  return u.id;
}
`)
	writeRepoFile(t, root, "web/app.ts", `import { formatUser, UserRecord } from "./utils.js";

export class UserView {
  render(u: UserRecord): string {
    return formatUser(u);
  }
}
`)
	writeRepoFile(t, root, "py/helpers.py", `MAX_ITEMS = 100

def compute_score(x):
    return x * 2
`)
	writeRepoFile(t, root, "py/worker.py", `from .helpers import compute_score

class Worker:
    def run(self, value):
        return compute_score(value)
`)

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// TS symbols & references.
	if syms := idx.Symbols("UserView", semantic.KindClass, 5); len(syms) != 1 || syms[0].File != "web/app.ts" {
		t.Fatalf("expected TS class UserView, got %+v", syms)
	}
	if syms := idx.Symbols("render", semantic.KindMethod, 5); len(syms) != 1 || syms[0].Receiver != "UserView" {
		t.Fatalf("expected TS method render on UserView, got %+v", syms)
	}
	if refs := idx.References("formatUser", 10); len(refs) != 1 || refs[0].File != "web/app.ts" {
		t.Fatalf("expected TS reference to formatUser in web/app.ts, got %+v", refs)
	}

	// TS ESM .js -> .ts dependency edge.
	tsImports, tsDeps := idx.Dependencies("web/utils.ts")
	if len(tsImports) != 0 || !slices.Equal(tsDeps, []string{"web/app.ts"}) {
		t.Fatalf("unexpected web/utils.ts deps: imports=%v dependents=%v", tsImports, tsDeps)
	}

	// Python symbols, references & relative import graph.
	if syms := idx.Symbols("Worker", semantic.KindClass, 5); len(syms) != 1 || syms[0].File != "py/worker.py" {
		t.Fatalf("expected Python class Worker, got %+v", syms)
	}
	if syms := idx.Symbols("MAX_ITEMS", semantic.KindConst, 5); len(syms) != 1 {
		t.Fatalf("expected Python const MAX_ITEMS, got %+v", syms)
	}
	if refs := idx.References("compute_score", 10); len(refs) != 1 || refs[0].File != "py/worker.py" {
		t.Fatalf("expected Python ref to compute_score in py/worker.py, got %+v", refs)
	}
	pyAffected := idx.AffectedFiles([]string{"py/helpers.py"})
	if !slices.Equal(pyAffected.DirectDependents, []string{"py/worker.py"}) {
		t.Fatalf("expected py/worker.py affected by py/helpers.py, got %+v", pyAffected)
	}
}

func TestIncrementalRefreshAndPersistence(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state", "semantic-index.json")

	aPath := writeRepoFile(t, root, "a.go", "package main\nfunc Alpha() {}\n")
	bPath := writeRepoFile(t, root, "b.go", "package main\nfunc Beta() { Alpha() }\n")

	idx, err := semantic.NewIndex(semantic.IndexOptions{
		Root:      root,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	st1, err := idx.Refresh(context.Background())
	if err != nil {
		t.Fatalf("first Refresh: %v", err)
	}
	if st1.IndexedFiles != 2 || st1.SkippedFiles != 0 {
		t.Fatalf("unexpected first stats: %+v", st1)
	}

	// Second refresh without changes skips all files by ModTime+Size.
	st2, err := idx.Refresh(context.Background())
	if err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	if st2.IndexedFiles != 0 || st2.SkippedFiles != 2 {
		t.Fatalf("expected all files skipped on unchanged refresh: %+v", st2)
	}

	// Touch a.go with identical content -> SHA-256 matches, still skipped!
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(aPath, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	st3, err := idx.Refresh(context.Background())
	if err != nil {
		t.Fatalf("third Refresh: %v", err)
	}
	if st3.IndexedFiles != 0 || st3.SkippedFiles != 2 {
		t.Fatalf("expected SHA-256 skip on touched file: %+v", st3)
	}

	// Reload from persisted StatePath into a brand new Index instance.
	reloaded, err := semantic.NewIndex(semantic.IndexOptions{
		Root:      root,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatalf("reload NewIndex: %v", err)
	}
	if syms := reloaded.Symbols("Alpha", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected Alpha present immediately after reload, got %+v", syms)
	}
	stReload, err := reloaded.Refresh(context.Background())
	if err != nil {
		t.Fatalf("reloaded Refresh: %v", err)
	}
	if stReload.IndexedFiles != 0 || stReload.SkippedFiles != 2 {
		t.Fatalf("expected reloaded index to skip unchanged files: %+v", stReload)
	}

	// Modify a.go and delete b.go -> 1 indexed, 1 removed.
	writeRepoFile(t, root, "a.go", "package main\nfunc AlphaUpdated() {}\n")
	if err := os.Remove(bPath); err != nil {
		t.Fatalf("remove b.go: %v", err)
	}
	st4, err := reloaded.Refresh(context.Background())
	if err != nil {
		t.Fatalf("fourth Refresh: %v", err)
	}
	if st4.IndexedFiles != 1 || st4.RemovedFiles != 1 || st4.TotalFiles != 1 {
		t.Fatalf("unexpected stats after modify+delete: %+v", st4)
	}
	if syms := reloaded.Symbols("AlphaUpdated", semantic.KindFunc, 5); len(syms) != 1 {
		t.Fatalf("expected AlphaUpdated after refresh, got %+v", syms)
	}
	if syms := reloaded.Symbols("Beta", semantic.KindFunc, 5); len(syms) != 0 {
		t.Fatalf("expected deleted Beta removed, got %+v", syms)
	}
}

func TestIndexValidationAndCancellation(t *testing.T) {
	if _, err := semantic.NewIndex(semantic.IndexOptions{}); err == nil {
		t.Fatal("expected error for empty root")
	}
	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := idx.Refresh(ctx); err == nil {
		t.Fatal("expected canceled context error")
	}
}
