package search

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeSearchFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGoASTSymbolSearch(t *testing.T) {
	root := t.TempDir()
	writeSearchFile(t, filepath.Join(root, "pkg", "greet.go"), `package pkg

type Greeter struct {
	Name string
}

type Speaker interface {
	Speak()
}

const Greeting = "hi"

var GreeterCount int

func Greet(name string) string {
	return name
}

func (g *Greeter) Speak() {
}
`)
	s, err := NewWithOptions(root, Options{DisableRipgrep: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	res, err := s.SymbolSearch(ctx, Query{Text: "^Greet$", Regex: true, Mode: ModeGo})
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "go-ast" || len(res.Matches) != 1 {
		t.Fatalf("expected one func symbol, got %+v", res)
	}
	m := res.Matches[0]
	if m.Kind != "func" || m.Symbol != "Greet" || m.Path != "pkg/greet.go" || m.Line != 15 || m.Column != 6 || m.Snippet == "" {
		t.Fatalf("unexpected symbol match: %+v", m)
	}

	res, err = s.SymbolSearch(ctx, Query{Text: "Speak", Mode: ModeGo, Kinds: []string{"method"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Kind != "method" || res.Matches[0].Symbol != "Greeter.Speak" {
		t.Fatalf("expected method symbol, got %+v", res.Matches)
	}

	res, err = s.SymbolSearch(ctx, Query{Text: "Greet", Mode: ModeGo, Kinds: []string{"type"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Kind != "struct" || res.Matches[0].Symbol != "Greeter" {
		t.Fatalf("expected filtered struct symbol, got %+v", res.Matches)
	}

	res, err = s.SymbolSearch(ctx, Query{Text: "greet", Mode: ModeGo, CaseSensitive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 0 {
		t.Fatalf("expected case-sensitive miss, got %+v", res.Matches)
	}
}

func TestNativeTextFallback(t *testing.T) {
	root := t.TempDir()
	writeSearchFile(t, filepath.Join(root, "notes.txt"), "alpha one\nBeta alpha\nnothing\n")
	writeSearchFile(t, filepath.Join(root, "blob.bin"), "alpha\x00binary\n")
	outside := t.TempDir()
	writeSearchFile(t, filepath.Join(outside, "secret.txt"), "alpha outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	s, err := NewWithOptions(root, Options{DisableRipgrep: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	res, err := s.SymbolSearch(ctx, Query{Text: "alpha", Mode: ModeText})
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "native" || res.Count != 2 || len(res.Matches) != 2 {
		t.Fatalf("unexpected native results: %+v", res)
	}
	if res.Matches[0].Path != "notes.txt" || res.Matches[0].Line != 1 || res.Matches[0].Column != 1 {
		t.Fatalf("unexpected first match: %+v", res.Matches[0])
	}
	if res.Matches[1].Line != 2 || res.Matches[1].Column != 6 || !strings.Contains(res.Matches[1].Snippet, "Beta alpha") {
		t.Fatalf("unexpected second match: %+v", res.Matches[1])
	}

	res, err = s.SymbolSearch(ctx, Query{Text: "beta", Mode: ModeText, CaseSensitive: true})
	if err != nil || len(res.Matches) != 0 {
		t.Fatalf("expected case-sensitive miss, got %+v %v", res, err)
	}
	res, err = s.SymbolSearch(ctx, Query{Text: "^alpha", Regex: true, Mode: ModeText})
	if err != nil || len(res.Matches) != 1 {
		t.Fatalf("expected regex match, got %+v %v", res, err)
	}
	if _, err := s.SymbolSearch(ctx, Query{Text: "alpha", Mode: ModeText, Path: "../outside"}); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
	if _, err := s.SymbolSearch(ctx, Query{Text: "alpha", Mode: ModeText, Path: "escape/secret.txt"}); err == nil {
		t.Fatal("expected symlink escape to be rejected")
	}
}

func TestRipgrepFallbackWhenAvailable(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep is not installed")
	}
	root := t.TempDir()
	writeSearchFile(t, filepath.Join(root, "one.txt"), "needle here\n")
	writeSearchFile(t, filepath.Join(root, "two.txt"), "another needle\n")
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SymbolSearch(context.Background(), Query{Text: "needle", Mode: ModeText})
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "ripgrep" || res.Count < 2 {
		t.Fatalf("expected ripgrep results, got %+v", res)
	}
	for _, m := range res.Matches {
		if m.Path == "" || m.Line < 1 || m.Column < 1 || m.Snippet == "" {
			t.Fatalf("incomplete ripgrep match: %+v", m)
		}
	}
}

func TestSearchAutoBoundsAndCall(t *testing.T) {
	root := t.TempDir()
	writeSearchFile(t, filepath.Join(root, "code.go"), "package demo\n\nfunc Target() {}\n")
	writeSearchFile(t, filepath.Join(root, "plain.txt"), "target text\n")
	s, err := NewWithOptions(root, Options{DisableRipgrep: true, MaxResults: 2})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	res, err := s.SymbolSearch(ctx, Query{Text: "Target"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "go-ast" || len(res.Matches) != 1 || res.Matches[0].Kind != "func" {
		t.Fatalf("expected Go AST precedence, got %+v", res)
	}

	res, err = s.SymbolSearch(ctx, Query{Text: "target", CaseSensitive: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "native" || len(res.Matches) != 1 || res.Matches[0].Path != "plain.txt" {
		t.Fatalf("expected native text fallback, got %+v", res)
	}

	for i := 0; i < 5; i++ {
		writeSearchFile(t, filepath.Join(root, "many", "f"+string(rune('a'+i))+".txt"), "needle\n")
	}
	res, err = s.SymbolSearch(ctx, Query{Text: "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 2 || !res.Truncated || res.Count != 2 {
		t.Fatalf("expected bounded results, got %+v", res)
	}

	out, err := s.Call(ctx, "symbol_search", map[string]any{"query": "Target", "mode": "go"})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["ok"] != true || m["count"] != 1 || m["engine"] != "go-ast" {
		t.Fatalf("unexpected Call result: %+v", m)
	}
	if _, err := s.Call(ctx, "unknown", nil); err == nil {
		t.Fatal("expected unknown tool error")
	}
}
