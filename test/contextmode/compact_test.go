package contextmode_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/contextmode"
)

func TestCompactSequenceDeterminismAndRawImmutability(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	store, err := contextmode.NewStore(t.TempDir(), contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	ctx := contextmode.WithPrincipal(context.Background(), "alice")
	otherCtx := contextmode.WithPrincipal(context.Background(), "bob")

	entries := make([]contextmode.Entry, 0, 5)
	for i := 0; i < 5; i++ {
		store.SetClock(func() time.Time { return base.Add(time.Duration(i) * time.Minute) })
		content := fmt.Sprintf("step %d started\nERROR: synthetic fault %d\ndone\n", i, i)
		e, err := store.Index(ctx, fmt.Sprintf("ci/run-%d", i), content, nil)
		if err != nil {
			t.Fatalf("Index %d: %v", i, err)
		}
		entries = append(entries, e)
	}
	if _, err := store.Index(otherCtx, "ci/bob", "bob entry\n", nil); err != nil {
		t.Fatalf("Index bob: %v", err)
	}

	store.SetClock(func() time.Time { return base.Add(10 * time.Minute) })
	resFirst, err := store.CompactSequence(ctx, contextmode.CompactRequest{
		SourcePrefix: "ci/",
		KeepRecent:   2,
	})
	if err != nil {
		t.Fatalf("CompactSequence first: %v", err)
	}
	if resFirst.Skipped || resFirst.CompactedCount != 3 || resFirst.RetainedCount != 2 {
		t.Fatalf("unexpected compact result: %+v", resFirst)
	}
	if resFirst.DigestEntry.Metadata["kind"] != "compact_digest" || resFirst.DigestEntry.Metadata["compacted_count"] != "3" {
		t.Fatalf("unexpected digest metadata: %+v", resFirst.DigestEntry.Metadata)
	}

	digestContent, err := store.ReadRange(ctx, resFirst.DigestEntry.ID, 1, 20)
	if err != nil {
		t.Fatalf("ReadRange digest: %v", err)
	}
	for i := 0; i < 3; i++ {
		wantRef := fmt.Sprintf("[ref entry_id=%s source=%s", entries[i].ID, entries[i].Source)
		if !strings.Contains(digestContent, wantRef) {
			t.Fatalf("digest missing ref %q:\n%s", wantRef, digestContent)
		}
		if !strings.Contains(digestContent, fmt.Sprintf("ERROR: synthetic fault %d", i)) {
			t.Fatalf("digest missing actionable snippet for entry %d:\n%s", i, digestContent)
		}
		// Original raw entries must remain immutable and queryable.
		raw, err := store.ReadRange(ctx, entries[i].ID, 1, 10)
		if err != nil || !strings.Contains(raw, fmt.Sprintf("step %d started", i)) {
			t.Fatalf("original entry %s mutated or unreadable: err=%v raw=%q", entries[i].ID, err, raw)
		}
	}

	// Second run on same entries excludes existing compact_digest and produces identical SHA-256.
	resSecond, err := store.CompactSequence(ctx, contextmode.CompactRequest{
		SourcePrefix: "ci/",
		KeepRecent:   2,
	})
	if err != nil {
		t.Fatalf("CompactSequence second: %v", err)
	}
	if resSecond.DigestEntry.SHA256 != resFirst.DigestEntry.SHA256 {
		t.Fatalf("expected deterministic digest SHA256 %s, got %s", resFirst.DigestEntry.SHA256, resSecond.DigestEntry.SHA256)
	}

	// KeepRecent >= matched skips compaction.
	resSkip, err := store.CompactSequence(ctx, contextmode.CompactRequest{
		SourcePrefix: "ci/",
		KeepRecent:   10,
	})
	if err != nil {
		t.Fatalf("CompactSequence skip: %v", err)
	}
	if !resSkip.Skipped || resSkip.CompactedCount != 0 || resSkip.RetainedCount != 5 {
		t.Fatalf("expected skipped compaction, got %+v", resSkip)
	}
}
