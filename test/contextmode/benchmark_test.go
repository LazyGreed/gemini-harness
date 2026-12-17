package contextmode_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/contextmode"
)

func buildBenchCorpus(lines int) string {
	var sb strings.Builder
	sb.Grow(lines * 64)
	for i := 0; i < lines; i++ {
		if i%40 == 0 {
			fmt.Fprintf(&sb, "## Section %d Diagnostics\n", i/40)
		}
		if i%25 == 0 {
			fmt.Fprintf(&sb, "line %d ERROR database connection timeout retry_budget=3 host=db-primary\n", i)
		} else {
			fmt.Fprintf(&sb, "line %d INFO worker processed request_id=req_%d latency_ms=%d status=ok\n", i, i, i%50)
		}
	}
	return sb.String()
}

func BenchmarkStoreIndex(b *testing.B) {
	store, err := contextmode.NewStore(b.TempDir(), contextmode.IndexOptions{
		MaxEntries: 16,
	})
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	doc := buildBenchCorpus(400)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.Index(ctx, "bench:log", doc, nil); err != nil {
			b.Fatalf("Index: %v", err)
		}
	}
}

func BenchmarkStoreQueryBM25(b *testing.B) {
	store, err := contextmode.NewStore(b.TempDir(), contextmode.IndexOptions{
		MaxEntries: 32,
	})
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	doc := buildBenchCorpus(600)
	entry, err := store.Index(ctx, "bench:service", doc, nil)
	if err != nil {
		b.Fatalf("Index: %v", err)
	}

	req := contextmode.QueryRequest{
		Query:    "database connection timeout",
		EntryIDs: []contextmode.EntryID{entry.ID},
		MaxHits:  5,
		MaxBytes: 4096,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := store.Query(ctx, req)
		if err != nil || len(res.Hits) == 0 {
			b.Fatalf("Query failed: hits=%d err=%v", len(res.Hits), err)
		}
	}
}
