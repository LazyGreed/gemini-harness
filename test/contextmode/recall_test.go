package contextmode_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/contextmode"
)

func TestSampleEvenly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		total      int
		maxSamples int
		want       []int
	}{
		{name: "zero_total", total: 0, maxSamples: 5, want: nil},
		{name: "zero_max", total: 5, maxSamples: 0, want: nil},
		{name: "negative_total", total: -2, maxSamples: 4, want: nil},
		{name: "single_total_single_max", total: 1, maxSamples: 1, want: []int{0}},
		{name: "two_total_one_max", total: 2, maxSamples: 1, want: []int{1}},
		{name: "n_less_than_k", total: 4, maxSamples: 8, want: []int{0, 1, 2, 3}},
		{name: "n_equal_k", total: 5, maxSamples: 5, want: []int{0, 1, 2, 3, 4}},
		{name: "n_gt_k_one_max", total: 10, maxSamples: 1, want: []int{9}},
		{name: "n_gt_k_two_max", total: 10, maxSamples: 2, want: []int{0, 9}},
		{name: "n_gt_k_three_even", total: 9, maxSamples: 3, want: []int{0, 4, 8}},
		{name: "n_gt_k_three_round", total: 10, maxSamples: 3, want: []int{0, 5, 9}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := contextmode.SampleEvenly(tc.total, tc.maxSamples)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SampleEvenly(%d, %d) = %v, want %v", tc.total, tc.maxSamples, got, tc.want)
			}
		})
	}
}

func TestRecallWindowTimeParsingAndOrdering(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store, err := contextmode.NewStore(t.TempDir(), contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	offsets := []time.Duration{-3 * time.Hour, -90 * time.Minute, -4 * time.Minute, -60 * time.Second}
	ids := make([]contextmode.EntryID, 0, len(offsets))
	for i, off := range offsets {
		store.SetClock(func() time.Time { return now.Add(off) })
		e, err := store.Index(ctx, fmt.Sprintf("logs/t%d", i), fmt.Sprintf("event %d at %s\n", i, off), nil)
		if err != nil {
			t.Fatalf("Index %d: %v", i, err)
		}
		ids = append(ids, e.ID)
	}
	store.SetClock(func() time.Time { return now })

	// "last 5m" matches the last 2 entries in chronological order (oldest first).
	res, err := store.RecallWindow(ctx, contextmode.RecallRequest{SinceExpr: "last 5m"})
	if err != nil {
		t.Fatalf("RecallWindow last 5m: %v", err)
	}
	if res.TotalMatched != 2 || len(res.Samples) != 2 || res.Sampled {
		t.Fatalf("unexpected last 5m result: %+v", res)
	}
	if res.Samples[0].EntryID != ids[2] || res.Samples[1].EntryID != ids[3] {
		t.Fatalf("expected chronological ids [%s %s], got [%s %s]", ids[2], ids[3], res.Samples[0].EntryID, res.Samples[1].EntryID)
	}

	// "120s" matches only the newest entry.
	resSec, err := store.RecallWindow(ctx, contextmode.RecallRequest{SinceExpr: "120s"})
	if err != nil {
		t.Fatalf("RecallWindow 120s: %v", err)
	}
	if resSec.TotalMatched != 1 || resSec.Samples[0].EntryID != ids[3] {
		t.Fatalf("unexpected 120s result: %+v", resSec)
	}

	// RFC3339 SinceExpr matches last 3 entries.
	resRFC, err := store.RecallWindow(ctx, contextmode.RecallRequest{
		SinceExpr: now.Add(-2 * time.Hour).Format(time.RFC3339),
		MaxSamples: 2,
	})
	if err != nil {
		t.Fatalf("RecallWindow RFC3339: %v", err)
	}
	if resRFC.TotalMatched != 3 || len(resRFC.Samples) != 2 || !resRFC.Sampled {
		t.Fatalf("unexpected sampled RFC3339 result: %+v", resRFC)
	}
	if resRFC.Samples[0].EntryID != ids[1] || resRFC.Samples[1].EntryID != ids[3] {
		t.Fatalf("expected uniform endpoints [%s %s], got [%s %s]", ids[1], ids[3], resRFC.Samples[0].EntryID, resRFC.Samples[1].EntryID)
	}

	// Invalid SinceExpr returns ErrInvalidRequest.
	if _, err := store.RecallWindow(ctx, contextmode.RecallRequest{SinceExpr: "not-a-time"}); !errors.Is(err, contextmode.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for invalid since_expr, got %v", err)
	}
	// Both Since and SinceExpr rejected.
	since := now.Add(-time.Hour)
	if _, err := store.RecallWindow(ctx, contextmode.RecallRequest{Since: &since, SinceExpr: "last 5m"}); !errors.Is(err, contextmode.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest when both since and since_expr set, got %v", err)
	}
}

func TestRecallWindowPrincipalIsolationAndQueryTimeFilter(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store, err := contextmode.NewStore(t.TempDir(), contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	aliceCtx := contextmode.WithPrincipal(context.Background(), "alice")
	bobCtx := contextmode.WithPrincipal(context.Background(), "bob")

	store.SetClock(func() time.Time { return now.Add(-20 * time.Minute) })
	if _, err := store.Index(aliceCtx, "build/old", "needle old failure\n", nil); err != nil {
		t.Fatalf("index alice old: %v", err)
	}
	store.SetClock(func() time.Time { return now.Add(-2 * time.Minute) })
	aliceNew, err := store.Index(aliceCtx, "build/new", "needle fresh failure\n", nil)
	if err != nil {
		t.Fatalf("index alice new: %v", err)
	}
	if _, err := store.Index(bobCtx, "build/bob", "needle bob secret\n", nil); err != nil {
		t.Fatalf("index bob: %v", err)
	}
	store.SetClock(func() time.Time { return now })

	rec, err := store.RecallWindow(aliceCtx, contextmode.RecallRequest{
		SinceExpr:    "last 10m",
		SourcePrefix: "build/",
		Query:        "needle",
	})
	if err != nil {
		t.Fatalf("RecallWindow alice: %v", err)
	}
	if rec.TotalMatched != 1 || rec.Samples[0].EntryID != aliceNew.ID || !strings.Contains(rec.Samples[0].Excerpt, "fresh failure") {
		t.Fatalf("unexpected principal-scoped recall result: %+v", rec)
	}

	since := now.Add(-10 * time.Minute)
	qRes, err := store.Query(aliceCtx, contextmode.QueryRequest{
		Query: "needle",
		Since: &since,
	})
	if err != nil {
		t.Fatalf("Query with Since: %v", err)
	}
	if len(qRes.Hits) != 1 || qRes.Hits[0].EntryID != aliceNew.ID {
		t.Fatalf("expected only aliceNew hit from time-filtered Query, got %+v", qRes.Hits)
	}
}

func TestRecallWindowMultiTermAndSemantics(t *testing.T) {
	t.Parallel()
	store, err := contextmode.NewStore(t.TempDir(), contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	if _, err := store.Index(ctx, "logs/alpha", "alpha only event\n", nil); err != nil {
		t.Fatalf("index alpha: %v", err)
	}
	if _, err := store.Index(ctx, "logs/beta", "beta only event\n", nil); err != nil {
		t.Fatalf("index beta: %v", err)
	}
	both, err := store.Index(ctx, "logs/both", "alpha and beta together x->y\n", nil)
	if err != nil {
		t.Fatalf("index both: %v", err)
	}

	res, err := store.RecallWindow(ctx, contextmode.RecallRequest{Query: "alpha beta"})
	if err != nil {
		t.Fatalf("RecallWindow multi-term: %v", err)
	}
	if res.TotalMatched != 1 || len(res.Samples) != 1 || res.Samples[0].EntryID != both.ID {
		t.Fatalf("expected only entry containing both terms, got %+v", res)
	}

	phraseRes, err := store.RecallWindow(ctx, contextmode.RecallRequest{Query: "x->y"})
	if err != nil {
		t.Fatalf("RecallWindow punctuation fallback: %v", err)
	}
	if phraseRes.TotalMatched != 1 || phraseRes.Samples[0].EntryID != both.ID {
		t.Fatalf("expected punctuation phrase fallback match, got %+v", phraseRes)
	}
}
