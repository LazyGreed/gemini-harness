package contextmode_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/contextmode"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestStoreIndexGetListDeleteAndReadRange(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ctx-state")
	store, err := contextmode.NewStore(dir, contextmode.IndexOptions{
		MaxChunkLines: 3,
		MaxChunkBytes: 256,
		OverlapLines:  1,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	ctx := context.Background()
	content := strings.Join([]string{
		"# Build Output",
		"compiling package alpha",
		"compiling package beta",
		"# Test Results",
		"FAIL TestWidgetTimeout: deadline exceeded",
		"expected 200 got 504",
	}, "\n") + "\n"

	meta := map[string]string{"tool": "shell_exec", "cmd": "go test ./..."}
	entry, err := store.Index(ctx, "shell:go-test", content, meta)
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if err := entry.ID.Validate(); err != nil {
		t.Fatalf("generated EntryID invalid: %v", err)
	}
	if entry.Source != "shell:go-test" {
		t.Fatalf("Source = %q, want shell:go-test", entry.Source)
	}
	if entry.LineCount != 6 {
		t.Fatalf("LineCount = %d, want 6", entry.LineCount)
	}
	if entry.ContentBytes != len(content) {
		t.Fatalf("ContentBytes = %d, want %d", entry.ContentBytes, len(content))
	}
	if entry.ChunkCount < 2 {
		t.Fatalf("ChunkCount = %d, want >= 2", entry.ChunkCount)
	}

	wantSum := sha256.Sum256([]byte(content))
	if entry.SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("SHA256 mismatch: got %s", entry.SHA256)
	}

	// Verify raw file persisted intact on disk.
	rawDisk := testutil.ReadFile(t, filepath.Join(dir, string(entry.ID)+".raw"))
	if rawDisk != content {
		t.Fatalf("persisted raw content mismatch")
	}

	got, err := store.Get(ctx, entry.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != entry.ID || got.Metadata["tool"] != "shell_exec" {
		t.Fatalf("Get returned unexpected entry: %+v", got)
	}

	// ReadRange 1-based inclusive.
	rng, err := store.ReadRange(ctx, entry.ID, 4, 6)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	wantRange := "# Test Results\nFAIL TestWidgetTimeout: deadline exceeded\nexpected 200 got 504\n"
	if rng != wantRange {
		t.Fatalf("ReadRange = %q, want %q", rng, wantRange)
	}

	// Clamping endLine past LineCount succeeds.
	clamped, err := store.ReadRange(ctx, entry.ID, 5, 99)
	if err != nil {
		t.Fatalf("ReadRange clamped: %v", err)
	}
	if !strings.Contains(clamped, "expected 200 got 504") {
		t.Fatalf("ReadRange clamped missing tail: %q", clamped)
	}

	// Invalid range checks.
	if _, err := store.ReadRange(ctx, entry.ID, 0, 2); !errors.Is(err, contextmode.ErrInvalidRange) {
		t.Fatalf("expected ErrInvalidRange for start=0, got %v", err)
	}
	if _, err := store.ReadRange(ctx, entry.ID, 4, 2); !errors.Is(err, contextmode.ErrInvalidRange) {
		t.Fatalf("expected ErrInvalidRange for end<start, got %v", err)
	}
	if _, err := store.ReadRange(ctx, entry.ID, 10, 12); !errors.Is(err, contextmode.ErrInvalidRange) {
		t.Fatalf("expected ErrInvalidRange for start>lines, got %v", err)
	}

	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != entry.ID {
		t.Fatalf("List = %+v, want single entry %s", list, entry.ID)
	}

	if err := store.Delete(ctx, entry.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, entry.ID); !errors.Is(err, contextmode.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}
	if err := store.Delete(ctx, entry.ID); !errors.Is(err, contextmode.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second Delete, got %v", err)
	}
}

func TestStoreQueryBM25RankingAndByteBudget(t *testing.T) {
	t.Parallel()
	store, err := contextmode.NewStore(t.TempDir(), contextmode.IndexOptions{
		MaxChunkLines: 4,
		MaxChunkBytes: 512,
		OverlapLines:  0,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	docA := strings.Join([]string{
		"line one normal startup log",
		"line two normal startup log",
		"line three normal startup log",
		"line four normal startup log",
		"ERROR: database connection pool exhausted in postgres adapter",
		"retrying database connection pool after backoff",
		"database connection pool recovered",
		"shutdown complete",
	}, "\n") + "\n"

	docB := strings.Join([]string{
		"frontend build started",
		"bundling typescript modules",
		"warning: unused import in dashboard",
		"database migration skipped in dry run",
	}, "\n") + "\n"

	entryA, err := store.Index(ctx, "logs/backend", docA, nil)
	if err != nil {
		t.Fatalf("Index docA: %v", err)
	}
	entryB, err := store.Index(ctx, "logs/frontend", docB, nil)
	if err != nil {
		t.Fatalf("Index docB: %v", err)
	}

	res, err := store.Query(ctx, contextmode.QueryRequest{
		Query:   "database connection pool",
		MaxHits: 5,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(res.Hits) < 2 {
		t.Fatalf("expected >= 2 hits, got %d", len(res.Hits))
	}
	// Chunk 1 of entryA has all three query terms + exact phrase, so it must rank first.
	if res.Hits[0].EntryID != entryA.ID {
		t.Fatalf("top hit EntryID = %s, want %s", res.Hits[0].EntryID, entryA.ID)
	}
	if res.Hits[0].StartLine != 5 || res.Hits[0].EndLine != 8 {
		t.Fatalf("top hit lines = %d..%d, want 5..8", res.Hits[0].StartLine, res.Hits[0].EndLine)
	}
	if res.Hits[0].Score <= res.Hits[1].Score {
		t.Fatalf("expected strictly higher score for top hit: %f vs %f", res.Hits[0].Score, res.Hits[1].Score)
	}

	// SourcePrefix filtering restricts results to logs/frontend.
	filtered, err := store.Query(ctx, contextmode.QueryRequest{
		Query:        "database",
		SourcePrefix: "logs/frontend",
	})
	if err != nil {
		t.Fatalf("Query filtered: %v", err)
	}
	if len(filtered.Hits) != 1 || filtered.Hits[0].EntryID != entryB.ID {
		t.Fatalf("filtered hits = %+v, want only entryB", filtered.Hits)
	}

	// Byte budget enforcement preserves valid UTF-8 and marks BudgetCapped.
	budgetRes, err := store.Query(ctx, contextmode.QueryRequest{
		Query:    "database connection pool",
		MaxHits:  5,
		MaxBytes: 40,
	})
	if err != nil {
		t.Fatalf("Query with byte budget: %v", err)
	}
	if !budgetRes.BudgetCapped {
		t.Fatalf("expected BudgetCapped=true")
	}
	if budgetRes.ReturnedBytes > 40 {
		t.Fatalf("ReturnedBytes = %d, exceeds budget 40", budgetRes.ReturnedBytes)
	}
	for _, h := range budgetRes.Hits {
		if !utf8.ValidString(h.Excerpt) {
			t.Fatalf("hit excerpt is not valid UTF-8")
		}
	}
}

func TestStoreValidationCancellationAndConcurrency(t *testing.T) {
	t.Parallel()
	store, err := contextmode.NewStore(t.TempDir(), contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	// Reject traversal IDs.
	for _, bad := range []contextmode.EntryID{"", ".", "..", "../escape", "a/b", "bad id", "x\x00y"} {
		if _, err := store.Get(context.Background(), bad); !errors.Is(err, contextmode.ErrInvalidID) {
			t.Fatalf("Get(%q) err = %v, want ErrInvalidID", bad, err)
		}
		if err := store.Delete(context.Background(), bad); !errors.Is(err, contextmode.ErrInvalidID) {
			t.Fatalf("Delete(%q) err = %v, want ErrInvalidID", bad, err)
		}
	}

	// Context cancellation.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Index(canceled, "src", "hello", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Index, got %v", err)
	}
	if _, err := store.Query(canceled, contextmode.QueryRequest{Query: "hello"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Query, got %v", err)
	}

	// Concurrent Index + Query + List under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			content := fmt.Sprintf("worker %d processed token_alpha_%d successfully\n", n, n)
			if _, err := store.Index(context.Background(), fmt.Sprintf("worker/%d", n), content, nil); err != nil {
				t.Errorf("concurrent Index %d: %v", n, err)
			}
			if _, err := store.Query(context.Background(), contextmode.QueryRequest{Query: "processed"}); err != nil {
				t.Errorf("concurrent Query %d: %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	entries, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List after concurrent writes: %v", err)
	}
	if len(entries) != 8 {
		t.Fatalf("len(entries) = %d, want 8", len(entries))
	}
}
