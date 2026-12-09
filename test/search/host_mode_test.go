package search_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/search"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestHostModeOutsideWorkspaceSearch(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	outsideCanon, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, filepath.Join(outside, "pkg", "hello.go"), "package pkg\n\nfunc OutsideGreet() string { return \"hi\" }\n")
	testutil.WriteFile(t, filepath.Join(outside, "app.py"), "def outside_marker():\n    return 42\n")
	testutil.WriteFile(t, filepath.Join(workspace, ".harness", "secret.txt"), "OutsideGreet outside_marker\n")

	ctx := context.Background()

	// Native + Go AST in host mode.
	nativeSearcher, err := search.NewWithOptions(workspace, search.Options{DisableRipgrep: true})
	if err != nil {
		t.Fatal(err)
	}
	nativeSearcher.SetHostMode(func() bool { return true })

	goRes, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text: "OutsideGreet",
		Mode: search.ModeGo,
		Path: outside,
	})
	if err != nil {
		t.Fatalf("host-mode Go AST search outside workspace failed: %v", err)
	}
	wantGoPath := filepath.ToSlash(filepath.Join(outsideCanon, "pkg", "hello.go"))
	if goRes.Engine != "go-ast" || goRes.Count != 1 || len(goRes.Matches) != 1 || goRes.Matches[0].Path != wantGoPath {
		t.Fatalf("unexpected host-mode Go AST result: %+v (want path %q)", goRes, wantGoPath)
	}

	nativeRes, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text: "outside_marker",
		Mode: search.ModeText,
		Path: outside,
	})
	if err != nil {
		t.Fatalf("host-mode native search outside workspace failed: %v", err)
	}
	wantPyPath := filepath.ToSlash(filepath.Join(outsideCanon, "app.py"))
	if nativeRes.Engine != "native" || nativeRes.Count != 1 || len(nativeRes.Matches) != 1 || nativeRes.Matches[0].Path != wantPyPath {
		t.Fatalf("unexpected host-mode native result: %+v (want path %q)", nativeRes, wantPyPath)
	}

	// Single file outside workspace.
	fileRes, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text: "outside_marker",
		Mode: search.ModeText,
		Path: filepath.Join(outside, "app.py"),
	})
	if err != nil {
		t.Fatalf("host-mode single-file outside search failed: %v", err)
	}
	if fileRes.Count != 1 || fileRes.Matches[0].Path != wantPyPath {
		t.Fatalf("unexpected single-file outside result: %+v", fileRes)
	}

	// Ripgrep in host mode (when available).
	if _, err := exec.LookPath("rg"); err == nil {
		rgSearcher, err := search.New(workspace)
		if err != nil {
			t.Fatal(err)
		}
		rgSearcher.SetHostMode(func() bool { return true })
		rgRes, err := rgSearcher.SymbolSearch(ctx, search.Query{
			Text: "outside_marker",
			Mode: search.ModeText,
			Path: outside,
		})
		if err != nil {
			t.Fatalf("host-mode ripgrep search outside workspace failed: %v", err)
		}
		if rgRes.Engine != "ripgrep" || rgRes.Count != 1 || len(rgRes.Matches) != 1 || rgRes.Matches[0].Path != wantPyPath {
			t.Fatalf("unexpected host-mode ripgrep result: %+v (want path %q)", rgRes, wantPyPath)
		}
	}

	// Protected .harness paths MUST remain blocked even in host mode.
	for _, blocked := range []string{
		".harness",
		".harness/secret.txt",
		filepath.Join(workspace, ".harness"),
		filepath.Join("..", filepath.Base(workspace), ".harness"),
	} {
		if _, err := nativeSearcher.SymbolSearch(ctx, search.Query{
			Text: "outside_marker",
			Mode: search.ModeText,
			Path: blocked,
		}); err == nil {
			t.Fatalf("expected protected .harness path %q to be rejected in host mode", blocked)
		}
	}

	// Workspace-root search must not leak .harness contents.
	wsRes, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text: "outside_marker",
		Mode: search.ModeText,
	})
	if err != nil {
		t.Fatalf("workspace search failed: %v", err)
	}
	if wsRes.Count != 0 {
		t.Fatalf("expected .harness to be excluded from workspace search, got %+v", wsRes)
	}

	// Non-host mode must still reject outside-workspace paths.
	nativeSearcher.SetHostMode(func() bool { return false })
	if _, err := nativeSearcher.SymbolSearch(ctx, search.Query{
		Text: "outside_marker",
		Mode: search.ModeText,
		Path: outside,
	}); err == nil {
		t.Fatal("expected outside-workspace path to be rejected when host mode is disabled")
	}
}
