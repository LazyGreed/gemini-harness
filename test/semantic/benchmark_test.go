package semantic_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
)

func buildSemanticBenchIndex(b *testing.B, fileCount, symsPerFile int) *semantic.Index {
	b.Helper()
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/bench\n\ngo 1.24\n"), 0o644); err != nil {
		b.Fatalf("write go.mod: %v", err)
	}
	for f := 0; f < fileCount; f++ {
		pkgDir := filepath.Join(root, fmt.Sprintf("pkg%02d", f%10))
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			b.Fatalf("mkdir: %v", err)
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "package pkg%02d\n\n", f%10)
		fmt.Fprintf(&sb, "type Service%02d struct{}\n\n", f)
		for s := 0; s < symsPerFile; s++ {
			fmt.Fprintf(&sb, "func (s *Service%02d) HandleOperation%02d(x int) int {\n\treturn TargetHelper(x + %d)\n}\n\n", f, s, s)
		}
		if f == 0 {
			sb.WriteString("func TargetHelper(v int) int { return v * 2 }\n")
		}
		if err := os.WriteFile(filepath.Join(pkgDir, fmt.Sprintf("file_%02d.go", f)), []byte(sb.String()), 0o644); err != nil {
			b.Fatalf("write go file: %v", err)
		}
	}

	idx, err := semantic.NewIndex(semantic.IndexOptions{Root: root})
	if err != nil {
		b.Fatalf("NewIndex: %v", err)
	}
	b.Cleanup(func() { _ = idx.Close() })
	if _, err := idx.Refresh(context.Background()); err != nil {
		b.Fatalf("Refresh: %v", err)
	}
	return idx
}

func BenchmarkSymbolsLookup(b *testing.B) {
	idx := buildSemanticBenchIndex(b, 30, 15)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		syms := idx.Symbols("HandleOperation07", semantic.KindMethod, 10)
		if len(syms) == 0 {
			b.Fatal("expected matching symbols")
		}
	}
}

func BenchmarkReferencesLookup(b *testing.B) {
	idx := buildSemanticBenchIndex(b, 30, 15)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		refs := idx.References("TargetHelper", 20)
		if len(refs) == 0 {
			b.Fatal("expected matching references")
		}
	}
}
