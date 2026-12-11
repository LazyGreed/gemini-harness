package devtools_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestRepoMapExtractsJSXAndCJSAndSkipsAssetsLockfilesVenv(t *testing.T) {
	dir := t.TempDir()

	testutil.WriteFile(t, filepath.Join(dir, "src", "Button.jsx"), "export function PrimaryButton() { return null; }\n")
	testutil.WriteFile(t, filepath.Join(dir, "src", "config.cjs"), "function loadConfig() { return {}; }\n")

	// Assets, binaries, lockfiles, and .venv* directories must be skipped.
	for _, skip := range []string{
		"assets/logo.png", "assets/icon.svg", "assets/font.woff2", "assets/doc.pdf",
		"assets/style.css", "assets/bundle.js.map", "assets/mod.wasm",
		"package-lock.json", "Cargo.lock", "uv.lock", "go.sum",
		".venv-lamq/lib/site.py",
	} {
		testutil.WriteFile(t, filepath.Join(dir, filepath.FromSlash(skip)), "def should_not_appear():\n    pass\n")
	}

	res, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"src/Button.jsx", "export function PrimaryButton()", "src/config.cjs", "function loadConfig()"} {
		if !strings.Contains(res.Map, want) {
			t.Fatalf("repo_map missing %q:\n%s", want, res.Map)
		}
	}
	for _, unwanted := range []string{
		"logo.png", "icon.svg", "font.woff2", "doc.pdf", "style.css", "bundle.js.map", "mod.wasm",
		"package-lock.json", "Cargo.lock", "uv.lock", "go.sum", ".venv-lamq",
	} {
		if strings.Contains(res.Map, unwanted) {
			t.Fatalf("repo_map should have skipped %q:\n%s", unwanted, res.Map)
		}
	}
	if res.Files != 2 {
		t.Fatalf("expected 2 non-skipped files, got %d", res.Files)
	}
}

func TestRepoMapDeprioritizesDocsAndTestsBeforePrimarySources(t *testing.T) {
	dir := t.TempDir()

	// Create many docs/ and tests/ files alphabetically before src/ and internal/.
	for i := 0; i < 10; i++ {
		testutil.WriteFile(t, filepath.Join(dir, "docs", fmt.Sprintf("guide_%02d.md", i)), "# Doc\n")
		testutil.WriteFile(t, filepath.Join(dir, "tests", fmt.Sprintf("suite_%02d_test.go", i)), "package tests\nfunc TestCase() {}\n")
	}
	testutil.WriteFile(t, filepath.Join(dir, "internal", "engine.go"), "package internal\nfunc RunEngine() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "src", "app.ts"), "export function startApp() {}\n")

	// Tight MaxFiles=2 must include primary source files, not docs/tests.
	res, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{MaxFiles: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.Files != 2 {
		t.Fatalf("expected truncated 2-file map, got %+v", res)
	}
	if !strings.Contains(res.Map, "internal/engine.go") || !strings.Contains(res.Map, "src/app.ts") {
		t.Fatalf("expected primary sources prioritized over docs/tests:\n%s", res.Map)
	}
	if strings.Contains(res.Map, "docs/") || strings.Contains(res.Map, "tests/") {
		t.Fatalf("docs/tests should not displace primary sources:\n%s", res.Map)
	}
}

func TestRepoMapDynamicSignatureCapPreservesBreadth(t *testing.T) {
	dir := t.TempDir()

	// Create 60 Go files (triggers >50 dynamic cap of 12 sigs/file) each with 20 functions.
	var body strings.Builder
	body.WriteString("package pkg\n")
	for j := 0; j < 20; j++ {
		fmt.Fprintf(&body, "func Fn%02d() {}\n", j)
	}
	src := body.String()
	for i := 0; i < 60; i++ {
		letter := rune('a' + (i % 26))
		name := fmt.Sprintf("%c_%02d.go", letter, i)
		testutil.WriteFile(t, filepath.Join(dir, "pkg", name), src)
	}

	res, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{MaxFiles: 200, MaxChars: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 60 {
		t.Fatalf("expected 60 files, got %d", res.Files)
	}
	// Fn11 (12th function, 0-indexed) should be present, Fn12 (13th) should be capped out.
	if !strings.Contains(res.Map, "func Fn11()") {
		t.Fatalf("expected 12th signature Fn11 to be present")
	}
	if strings.Contains(res.Map, "func Fn12()") {
		t.Fatalf("expected signatures beyond dynamic cap (12) to be omitted when >50 files")
	}
}

func TestRepoMapDeprioritizesNonCodeNoiseBeforeSourceFiles(t *testing.T) {
	dir := t.TempDir()

	for _, noise := range []string{
		".gitignore", "AGENTS.md", "LICENSE", "README.md",
		"config.json", "index.html", "notes.txt", "settings.toml",
		"ci.yml", "deploy.yaml",
	} {
		testutil.WriteFile(t, filepath.Join(dir, noise), "noise content\n")
	}
	testutil.WriteFile(t, filepath.Join(dir, "pkg", "core.go"), "package pkg\nfunc CoreInit() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "pkg", "worker.py"), "def run_worker():\n    return 1\n")

	res, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{MaxFiles: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.Files != 2 {
		t.Fatalf("expected truncated 2-file map, got %+v", res)
	}
	if !strings.Contains(res.Map, "pkg/core.go") || !strings.Contains(res.Map, "pkg/worker.py") {
		t.Fatalf("expected source files to fill budget before non-code files:\n%s", res.Map)
	}
	for _, noise := range []string{".gitignore", "LICENSE", "README.md", "config.json", "index.html", "notes.txt", "settings.toml", "ci.yml", "deploy.yaml"} {
		if strings.Contains(res.Map, noise) {
			t.Fatalf("non-code noise %q should not displace source files:\n%s", noise, res.Map)
		}
	}
}
