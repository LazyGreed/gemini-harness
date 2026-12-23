package contextmode_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

	// ReadRange 1-based inclusive with default N: line numbers.
	rng, err := store.ReadRange(ctx, entry.ID, 4, 6)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	wantRange := "4: # Test Results\n5: FAIL TestWidgetTimeout: deadline exceeded\n6: expected 200 got 504\n"
	if rng != wantRange {
		t.Fatalf("ReadRange = %q, want %q", rng, wantRange)
	}

	// ReadRangeWithOptions with LineNumbers=false omits prefixes.
	rawRng, err := store.ReadRangeWithOptions(ctx, entry.ID, 4, 6, contextmode.ReadRangeOptions{
		LineNumbers: contextmode.BoolPtr(false),
	})
	if err != nil {
		t.Fatalf("ReadRangeWithOptions: %v", err)
	}
	wantRawRange := "# Test Results\nFAIL TestWidgetTimeout: deadline exceeded\nexpected 200 got 504\n"
	if rawRng != wantRawRange {
		t.Fatalf("ReadRangeWithOptions(LineNumbers=false) = %q, want %q", rawRng, wantRawRange)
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

func TestStoreQueryRegexLineNumbersAndNarrowWindows(t *testing.T) {
	t.Parallel()
	store, err := contextmode.NewStore(t.TempDir(), contextmode.IndexOptions{
		MaxChunkLines: 80,
		MaxChunkBytes: 8192,
		OverlapLines:  0,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	lines := make([]string, 80)
	for i := 0; i < 80; i++ {
		lines[i] = fmt.Sprintf("info log line number %d normal activity", i+1)
	}
	lines[14] = "ERR-404: upstream widget timeout occurred"     // line 15
	lines[17] = "ERR-503: upstream widget timeout retry fail"   // line 18 (within +/-3 of line 15 -> merged)
	lines[59] = "ERR-504: upstream widget timeout final abort"  // line 60 (disjoint window)
	content := strings.Join(lines, "\n") + "\n"

	entry, err := store.Index(ctx, "logs/service", content, nil)
	if err != nil {
		t.Fatalf("Index: %v", err)
	}

	// 1. Literal/BM25 query returns narrow +/-3 merged line windows with N: prefixes (not all 80 lines).
	litRes, err := store.Query(ctx, contextmode.QueryRequest{
		Query:    "widget timeout",
		EntryIDs: []contextmode.EntryID{entry.ID},
	})
	if err != nil {
		t.Fatalf("literal Query: %v", err)
	}
	if len(litRes.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(litRes.Hits))
	}
	hit := litRes.Hits[0]
	if hit.StartLine != 12 || hit.EndLine != 63 {
		t.Fatalf("hit line bounds = %d..%d, want 12..63", hit.StartLine, hit.EndLine)
	}
	for _, wantSub := range []string{
		"12: info log line number 12",
		"15: ERR-404: upstream widget timeout occurred",
		"18: ERR-503: upstream widget timeout retry fail",
		"21: info log line number 21",
		"...\n",
		"57: info log line number 57",
		"60: ERR-504: upstream widget timeout final abort",
		"63: info log line number 63",
	} {
		if !strings.Contains(hit.Excerpt, wantSub) {
			t.Fatalf("literal excerpt missing %q:\n%s", wantSub, hit.Excerpt)
		}
	}
	// Middle non-matching lines must be excluded (narrow window, not full 80-line chunk).
	if strings.Contains(hit.Excerpt, "35: info log line number 35") || strings.Contains(hit.Excerpt, "1: info log line number 1") {
		t.Fatalf("expected narrow line windows excluding distant lines, got:\n%s", hit.Excerpt)
	}

	// 2. LineNumbers=false disables N: prefixes.
	noNumRes, err := store.Query(ctx, contextmode.QueryRequest{
		Query:       "ERR-504",
		EntryIDs:    []contextmode.EntryID{entry.ID},
		LineNumbers: contextmode.BoolPtr(false),
	})
	if err != nil {
		t.Fatalf("Query LineNumbers=false: %v", err)
	}
	if len(noNumRes.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(noNumRes.Hits))
	}
	if strings.Contains(noNumRes.Hits[0].Excerpt, "60: ") {
		t.Fatalf("expected no line number prefix when LineNumbers=false, got:\n%s", noNumRes.Hits[0].Excerpt)
	}
	if !strings.Contains(noNumRes.Hits[0].Excerpt, "ERR-504: upstream widget timeout final abort") {
		t.Fatalf("missing match in unnumbered excerpt:\n%s", noNumRes.Hits[0].Excerpt)
	}

	// 3. Regex=true matches pattern with narrow numbered windows.
	reRes, err := store.Query(ctx, contextmode.QueryRequest{
		Query:    `ERR-50[34]: .*timeout`,
		EntryIDs: []contextmode.EntryID{entry.ID},
		Regex:    true,
	})
	if err != nil {
		t.Fatalf("regex Query: %v", err)
	}
	if len(reRes.Hits) != 1 {
		t.Fatalf("expected 1 regex hit, got %d", len(reRes.Hits))
	}
	reHit := reRes.Hits[0]
	if reHit.StartLine != 15 || reHit.EndLine != 63 {
		t.Fatalf("regex hit bounds = %d..%d, want 15..63", reHit.StartLine, reHit.EndLine)
	}
	if !strings.Contains(reHit.Excerpt, "18: ERR-503:") || !strings.Contains(reHit.Excerpt, "60: ERR-504:") || !strings.Contains(reHit.Excerpt, "...\n") {
		t.Fatalf("unexpected regex excerpt:\n%s", reHit.Excerpt)
	}
	if strings.Contains(reHit.Excerpt, "35: ") {
		t.Fatalf("regex excerpt should be narrow windows, got:\n%s", reHit.Excerpt)
	}

	// 4. Invalid regex returns clear ErrInvalidRequest error.
	_, err = store.Query(ctx, contextmode.QueryRequest{
		Query: "[unclosed",
		Regex: true,
	})
	if !errors.Is(err, contextmode.ErrInvalidRequest) {
		t.Fatalf("invalid regex err = %v, want ErrInvalidRequest", err)
	}
}

func TestStorePerPrincipalEvictionStartupTTLSweepAndLazyRawLoad(t *testing.T) {
	t.Parallel()

	t.Run("per_principal_eviction", func(t *testing.T) {
		t.Parallel()
		store, err := contextmode.NewStore(t.TempDir(), contextmode.IndexOptions{
			MaxEntries:    2,
			MaxTotalBytes: 1 << 20,
			TTL:           time.Hour,
		})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		defer store.Close()

		now := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
		store.SetClock(func() time.Time { return now })

		ctxA := contextmode.WithPrincipal(context.Background(), "principal-a")
		ctxB := contextmode.WithPrincipal(context.Background(), "principal-b")

		entryA, err := store.Index(ctxA, "a/first", "alpha payload\n", nil)
		if err != nil {
			t.Fatalf("Index A: %v", err)
		}
		now = now.Add(time.Second)
		entryB1, err := store.Index(ctxB, "b/one", "beta one\n", nil)
		if err != nil {
			t.Fatalf("Index B1: %v", err)
		}
		now = now.Add(time.Second)
		entryB2, err := store.Index(ctxB, "b/two", "beta two\n", nil)
		if err != nil {
			t.Fatalf("Index B2: %v", err)
		}
		now = now.Add(time.Second)
		entryB3, err := store.Index(ctxB, "b/three", "beta three\n", nil)
		if err != nil {
			t.Fatalf("Index B3: %v", err)
		}

		// Noisy principal B evicts its own oldest entry (B1), NOT principal A's entry.
		if _, err := store.Get(ctxA, entryA.ID); err != nil {
			t.Fatalf("principal-a entry must not be evicted by principal-b: %v", err)
		}
		if _, err := store.Get(ctxB, entryB1.ID); !errors.Is(err, contextmode.ErrNotFound) {
			t.Fatalf("expected principal-b oldest entry evicted, got %v", err)
		}
		if _, err := store.Get(ctxB, entryB2.ID); err != nil {
			t.Fatalf("expected principal-b second entry retained, got %v", err)
		}
		if _, err := store.Get(ctxB, entryB3.ID); err != nil {
			t.Fatalf("expected principal-b newest entry retained, got %v", err)
		}
	})

	t.Run("startup_ttl_sweep", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		s1, err := contextmode.NewStore(dir, contextmode.IndexOptions{
			TTL: 10 * time.Minute,
		})
		if err != nil {
			t.Fatalf("NewStore 1: %v", err)
		}
		s1.SetClock(func() time.Time { return time.Now().UTC().Add(-30 * time.Minute) })
		expired, err := s1.Index(context.Background(), "stale/doc", "expired payload\n", nil)
		if err != nil {
			t.Fatalf("Index expired: %v", err)
		}
		s1.SetClock(func() time.Time { return time.Now().UTC() })
		fresh, err := s1.Index(context.Background(), "fresh/doc", "fresh payload\n", nil)
		if err != nil {
			t.Fatalf("Index fresh: %v", err)
		}
		if err := s1.Close(); err != nil {
			t.Fatalf("Close 1: %v", err)
		}

		// Reopening store triggers startup TTL sweep immediately.
		s2, err := contextmode.NewStore(dir, contextmode.IndexOptions{
			TTL: 10 * time.Minute,
		})
		if err != nil {
			t.Fatalf("NewStore 2: %v", err)
		}
		defer s2.Close()

		if _, err := s2.Get(context.Background(), expired.ID); !errors.Is(err, contextmode.ErrNotFound) {
			t.Fatalf("expected expired entry swept on NewStore startup, got %v", err)
		}
		if _, err := s2.Get(context.Background(), fresh.ID); err != nil {
			t.Fatalf("expected fresh entry retained on NewStore startup, got %v", err)
		}
	})

	t.Run("lazy_raw_load_skips_non_matching_entries", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		store, err := contextmode.NewStore(dir, contextmode.IndexOptions{})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		defer store.Close()

		ctx := context.Background()
		matchEntry, err := store.Index(ctx, "match/doc", "unique_needle_token found here\n", nil)
		if err != nil {
			t.Fatalf("Index match: %v", err)
		}
		otherEntry, err := store.Index(ctx, "other/doc", "completely unrelated haystack text\n", nil)
		if err != nil {
			t.Fatalf("Index other: %v", err)
		}

		// Remove the .raw file of the non-matching entry to prove Query() does not read it from disk.
		if err := os.Remove(filepath.Join(dir, string(otherEntry.ID)+".raw")); err != nil {
			t.Fatalf("remove other .raw: %v", err)
		}

		res, err := store.Query(ctx, contextmode.QueryRequest{
			Query: "unique_needle_token",
		})
		if err != nil {
			t.Fatalf("lazy BM25 Query should not read non-matching .raw: %v", err)
		}
		if len(res.Hits) != 1 || res.Hits[0].EntryID != matchEntry.ID {
			t.Fatalf("expected 1 hit for matchEntry, got %+v", res.Hits)
		}
	})

	t.Run("indexed_read_range_and_missing_offsets_fallback", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		store, err := contextmode.NewStore(dir, contextmode.IndexOptions{})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		defer store.Close()

		ctx := context.Background()
		prefix := strings.Repeat("a", 128<<10)
		suffix := strings.Repeat("z", 128<<10)
		content := prefix + "\nline-two\nline-three\n" + suffix + "\n"
		entry, err := store.Index(ctx, "indexed/large", content, nil)
		if err != nil {
			t.Fatalf("Index: %v", err)
		}

		res, err := store.ReadRangeBounded(ctx, entry.ID, 2, 3, contextmode.ReadRangeOptions{})
		if err != nil {
			t.Fatalf("ReadRangeBounded indexed: %v", err)
		}
		if res.Content != "2: line-two\n3: line-three\n" || res.Truncated || res.StartLine != 2 || res.EndLine != 3 {
			t.Fatalf("unexpected indexed ReadRangeBounded result: %+v", res)
		}

		// MaxBytes cap triggers exact truncation and NextStartLine.
		capped, err := store.ReadRangeBounded(ctx, entry.ID, 2, 3, contextmode.ReadRangeOptions{MaxBytes: 12})
		if err != nil {
			t.Fatalf("ReadRangeBounded capped: %v", err)
		}
		if !capped.Truncated || capped.Content != "2: line-two\n" || capped.EndLine != 2 || capped.NextStartLine != 3 {
			t.Fatalf("unexpected capped ReadRangeBounded result: %+v", capped)
		}

		// Clear line_offsets in persisted index to exercise bounded sequential fallback.
		idxPath := filepath.Join(dir, string(entry.ID)+".idx.json")
		rawIdx, err := os.ReadFile(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(rawIdx, &doc); err != nil {
			t.Fatal(err)
		}
		delete(doc, "line_offsets")
		updatedIdx, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(idxPath, updatedIdx, 0o600); err != nil {
			t.Fatal(err)
		}

		fallback, err := store.ReadRangeBounded(ctx, entry.ID, 2, 3, contextmode.ReadRangeOptions{})
		if err != nil {
			t.Fatalf("ReadRangeBounded fallback: %v", err)
		}
		if fallback.Content != "2: line-two\n3: line-three\n" || fallback.Truncated || fallback.EndLine != 3 {
			t.Fatalf("unexpected fallback ReadRangeBounded result: %+v", fallback)
		}

		fallbackCapped, err := store.ReadRangeBounded(ctx, entry.ID, 2, 3, contextmode.ReadRangeOptions{MaxBytes: 12})
		if err != nil {
			t.Fatalf("ReadRangeBounded fallback capped: %v", err)
		}
		if !fallbackCapped.Truncated || fallbackCapped.Content != "2: line-two\n" || fallbackCapped.NextStartLine != 3 {
			t.Fatalf("unexpected fallbackCapped result: %+v", fallbackCapped)
		}

		// Corrupt offset out of file bounds fails explicitly.
		doc["line_offsets"] = []int{0, len(content) + 100, len(content) + 200, len(content) + 300}
		badIdx, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(idxPath, badIdx, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ReadRangeBounded(ctx, entry.ID, 2, 3, contextmode.ReadRangeOptions{}); err == nil {
			t.Fatal("expected error for out-of-bounds line_offsets")
		}
	})
}
