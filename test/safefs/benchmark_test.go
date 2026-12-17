package safefs_test

import (
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

func BenchmarkHasProtectedSegmentClean(b *testing.B) {
	p := "internal/compute/files_linux.go"
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if seg, ok := safefs.HasProtectedSegment(p); ok {
			b.Fatalf("unexpected protected segment %q", seg)
		}
	}
}

func BenchmarkHasProtectedSegmentHit(b *testing.B) {
	p := "workspace/.harness/private/tokens.json"
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, ok := safefs.HasProtectedSegment(p); !ok {
			b.Fatal("expected protected segment")
		}
	}
}

func BenchmarkHasProtectedSegmentExtra(b *testing.B) {
	p := "workspace/sub/dir/file.go"
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if seg, ok := safefs.HasProtectedSegment(p, ".wt"); ok {
			b.Fatalf("unexpected protected segment %q", seg)
		}
	}
}
