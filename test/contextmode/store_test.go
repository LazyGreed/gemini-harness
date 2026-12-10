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
	"time"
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


func TestStorePrincipalIsolation(t *testing.T) {
	t.Parallel()
	store, err := contextmode.NewStore(t.TempDir(), contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	ctxA := contextmode.WithPrincipal(context.Background(), "principal-a")
	ctxB := contextmode.WithPrincipal(context.Background(), "principal-b")

	entryA, err := store.Index(ctxA, "logs/alpha", "secret token alpha_only_secret\nline two\n", nil)
	if err != nil {
		t.Fatalf("Index A: %v", err)
	}
	if entryA.OwnerPrincipal != "principal-a" {
		t.Fatalf("OwnerPrincipal = %q, want principal-a", entryA.OwnerPrincipal)
	}
	entryB, err := store.Index(ctxB, "logs/beta", "beta payload beta_only_token\nline two\n", nil)
	if err != nil {
		t.Fatalf("Index B: %v", err)
	}

	// Principal B cannot Get, ReadRange, Query, or Delete Principal A's entry.
	if _, err := store.Get(ctxB, entryA.ID); !errors.Is(err, contextmode.ErrNotFound) {
		t.Fatalf("cross-principal Get: want ErrNotFound, got %v", err)
	}
	if _, err := store.ReadRange(ctxB, entryA.ID, 1, 2); !errors.Is(err, contextmode.ErrNotFound) {
		t.Fatalf("cross-principal ReadRange: want ErrNotFound, got %v", err)
	}
	if err := store.Delete(ctxB, entryA.ID); !errors.Is(err, contextmode.ErrNotFound) {
		t.Fatalf("cross-principal Delete: want ErrNotFound, got %v", err)
	}
	if _, err := store.Query(ctxB, contextmode.QueryRequest{Query: "alpha_only_secret", EntryIDs: []contextmode.EntryID{entryA.ID}}); !errors.Is(err, contextmode.ErrNotFound) {
		t.Fatalf("cross-principal explicit Query: want ErrNotFound, got %v", err)
	}
	qB, err := store.Query(ctxB, contextmode.QueryRequest{Query: "alpha_only_secret"})
	if err != nil {
		t.Fatalf("unscoped Query B: %v", err)
	}
	if len(qB.Hits) != 0 {
		t.Fatalf("expected 0 cross-principal query hits, got %+v", qB.Hits)
	}

	// List only returns caller's own entries.
	listB, err := store.List(ctxB)
	if err != nil {
		t.Fatalf("List B: %v", err)
	}
	if len(listB) != 1 || listB[0].ID != entryB.ID {
		t.Fatalf("List B = %+v, want only entryB (%s)", listB, entryB.ID)
	}

	// Principal A still owns and can read/delete its entry.
	if gotA, err := store.Get(ctxA, entryA.ID); err != nil || gotA.ID != entryA.ID {
		t.Fatalf("owner Get A failed: got=%+v err=%v", gotA, err)
	}
	if err := store.Delete(ctxA, entryA.ID); err != nil {
		t.Fatalf("owner Delete A failed: %v", err)
	}
}

func TestStoreBoundedEviction(t *testing.T) {
	t.Parallel()

	// 1. MaxEntries cap evicts oldest entries.
	t.Run("MaxEntries", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		store, err := contextmode.NewStore(t.TempDir(), contextmode.IndexOptions{
			MaxEntries:    3,
			MaxTotalBytes: 1 << 20,
			TTL:           24 * time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.SetClock(func() time.Time { return now })

		var ids []contextmode.EntryID
		for i := 0; i < 5; i++ {
			now = now.Add(time.Minute)
			e, err := store.Index(context.Background(), fmt.Sprintf("src/%d", i), fmt.Sprintf("payload-%d\n", i), nil)
			if err != nil {
				t.Fatalf("Index %d: %v", i, err)
			}
			ids = append(ids, e.ID)
		}
		entries, err := store.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 3 {
			t.Fatalf("len(entries) = %d, want 3", len(entries))
		}
		for _, evicted := range ids[:2] {
			if _, err := store.Get(context.Background(), evicted); !errors.Is(err, contextmode.ErrNotFound) {
				t.Fatalf("expected %s to be evicted, got err=%v", evicted, err)
			}
		}
		for _, kept := range ids[2:] {
			if _, err := store.Get(context.Background(), kept); err != nil {
				t.Fatalf("expected %s to be retained, got err=%v", kept, err)
			}
		}
	})

	// 2. MaxTotalBytes cap evicts oldest entries until within byte budget.
	t.Run("MaxTotalBytes", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		store, err := contextmode.NewStore(t.TempDir(), contextmode.IndexOptions{
			MaxEntries:    100,
			MaxTotalBytes: 100,
			TTL:           24 * time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.SetClock(func() time.Time { return now })

		payload := strings.Repeat("a", 40) + "\n" // 41 bytes each
		var ids []contextmode.EntryID
		for i := 0; i < 4; i++ {
			now = now.Add(time.Minute)
			e, err := store.Index(context.Background(), fmt.Sprintf("bytes/%d", i), payload, nil)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, e.ID)
		}
		entries, err := store.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 {
			t.Fatalf("len(entries) = %d, want 2 (82 <= 100 bytes)", len(entries))
		}
		if _, err := store.Get(context.Background(), ids[0]); !errors.Is(err, contextmode.ErrNotFound) {
			t.Fatalf("expected oldest entry evicted, got %v", err)
		}
		if _, err := store.Get(context.Background(), ids[3]); err != nil {
			t.Fatalf("expected newest entry retained, got %v", err)
		}
	})

	// 3. TTL cap evicts expired entries on subsequent Index.
	t.Run("TTL", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		store, err := contextmode.NewStore(t.TempDir(), contextmode.IndexOptions{
			MaxEntries:    100,
			MaxTotalBytes: 1 << 20,
			TTL:           10 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.SetClock(func() time.Time { return now })

		oldEntry, err := store.Index(context.Background(), "ttl/old", "old content\n", nil)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(15 * time.Minute)
		freshEntry, err := store.Index(context.Background(), "ttl/fresh", "fresh content\n", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Get(context.Background(), oldEntry.ID); !errors.Is(err, contextmode.ErrNotFound) {
			t.Fatalf("expected expired entry evicted, got %v", err)
		}
		if _, err := store.Get(context.Background(), freshEntry.ID); err != nil {
			t.Fatalf("expected fresh entry retained, got %v", err)
		}
	})
}
