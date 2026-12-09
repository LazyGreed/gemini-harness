package receipts_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/receipts"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestOutcomeAndKindParsing(t *testing.T) {
	for _, raw := range []string{"success", "FAILED", " uncertain ", "timeout", "cancelled"} {
		got, err := receipts.ParseOutcome(raw)
		if err != nil || !got.Valid() {
			t.Fatalf("ParseOutcome(%q) failed: got=%q err=%v", raw, got, err)
		}
	}
	if _, err := receipts.ParseOutcome("bogus"); !errors.Is(err, receipts.ErrInvalidOutcome) {
		t.Fatalf("expected ErrInvalidOutcome, got %v", err)
	}

	for _, raw := range []string{"edit", "TEST", " command ", "batch"} {
		got, err := receipts.ParseReceiptKind(raw)
		if err != nil || !got.Valid() {
			t.Fatalf("ParseReceiptKind(%q) failed: got=%q err=%v", raw, got, err)
		}
	}
	if _, err := receipts.ParseReceiptKind("unknown"); !errors.Is(err, receipts.ErrInvalidKind) {
		t.Fatalf("expected ErrInvalidKind, got %v", err)
	}
}

func TestBuildEditReceiptAndVerifyDigest(t *testing.T) {
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	diff := []byte("--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-old\n+new\n")
	builder := receipts.NewBuilder(receipts.WithClock(func() time.Time { return fixedTime }))

	rec, err := builder.BuildEditReceipt(receipts.EditInput{
		ID:           "edit_one",
		Tool:         "file_edit",
		Duration:     42 * time.Millisecond,
		ChangedFiles: []string{"b.go", "a.go", "a.go", "  "},
		DiffContent:  diff,
		ArtifactID:   "art_diff",
	})
	if err != nil {
		t.Fatalf("BuildEditReceipt: %v", err)
	}
	if rec.Kind != receipts.KindEdit || rec.Outcome != receipts.OutcomeSuccess {
		t.Fatalf("unexpected kind/outcome: %+v", rec)
	}
	if rec.DurationMS != 42 || !rec.Timestamp.Equal(fixedTime) {
		t.Fatalf("unexpected timing: %+v", rec)
	}
	if len(rec.ChangedFiles) != 2 || rec.ChangedFiles[0] != "a.go" || rec.ChangedFiles[1] != "b.go" {
		t.Fatalf("expected sorted deduplicated changed files, got %v", rec.ChangedFiles)
	}

	ok, err := receipts.VerifyDigest(rec, diff)
	if err != nil || !ok {
		t.Fatalf("VerifyDigest expected match: ok=%v err=%v", ok, err)
	}
	ok, err = receipts.VerifyDigest(rec, []byte("tampered"))
	if err != nil || ok {
		t.Fatalf("VerifyDigest expected mismatch: ok=%v err=%v", ok, err)
	}

	// Edit without changed files or diff becomes uncertain rather than silently succeeding.
	uncertain, err := builder.BuildEditReceipt(receipts.EditInput{
		Tool: "file_edit",
	})
	if err != nil {
		t.Fatalf("BuildEditReceipt uncertain: %v", err)
	}
	if uncertain.Outcome != receipts.OutcomeUncertain || uncertain.UncertaintyReason == "" {
		t.Fatalf("expected uncertain edit receipt, got %+v", uncertain)
	}
}

func TestBuildTestAndCommandReceiptsWithLogStore(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "logs")
	store, err := receipts.NewLogStore(storeDir)
	if err != nil {
		t.Fatalf("NewLogStore: %v", err)
	}
	builder := receipts.NewBuilder(
		receipts.WithLogStore(store),
		receipts.WithMaxSummaryBytes(80),
	)

	rawLog := []byte("ok pkg/a\n--- FAIL: TestBroken\n    error: expected 1 got 2 " + strings.Repeat("🔥", 30) + "\nFAIL\n")
	testRec, err := builder.BuildTestReceipt(receipts.TestInput{
		ID:       "test_run",
		Tool:     "shell_exec",
		Command:  "go test ./...",
		Duration: 250 * time.Millisecond,
		ExitCode: 1,
		Passed:   5,
		Failed:   1,
		Skipped:  2,
		RawLog:   rawLog,
	})
	if err != nil {
		t.Fatalf("BuildTestReceipt: %v", err)
	}
	if testRec.Outcome != receipts.OutcomeFailed || testRec.Passed != 5 || testRec.Failed != 1 || testRec.Skipped != 2 {
		t.Fatalf("unexpected test receipt: %+v", testRec)
	}
	if !utf8.ValidString(testRec.FailureSummary) || len(testRec.FailureSummary) > 80 {
		t.Fatalf("failure summary not bounded UTF-8: %q (len=%d)", testRec.FailureSummary, len(testRec.FailureSummary))
	}
	if testRec.RawLogRef == "" {
		t.Fatalf("expected persisted raw log ref")
	}

	storedRaw, err := store.ReadRawLog(testRec.RawLogRef)
	if err != nil {
		t.Fatalf("ReadRawLog: %v", err)
	}
	if string(storedRaw) != string(rawLog) {
		t.Fatalf("ground-truth raw log mismatch")
	}
	// Verify file exists on disk via testutil.
	diskLog := testutil.ReadFile(t, filepath.Join(storeDir, testRec.RawLogRef))
	if diskLog != string(rawLog) {
		t.Fatalf("disk raw log mismatch")
	}

	// Persist and reload the receipt JSON atomically.
	recRef, err := store.WriteReceipt(testRec)
	if err != nil {
		t.Fatalf("WriteReceipt: %v", err)
	}
	loaded, err := store.ReadReceipt(recRef)
	if err != nil {
		t.Fatalf("ReadReceipt: %v", err)
	}
	if loaded.ID != testRec.ID || loaded.Outcome != testRec.Outcome || loaded.RawLogRef != testRec.RawLogRef {
		t.Fatalf("loaded receipt mismatch: got=%+v want=%+v", loaded, testRec)
	}

	// Zero-test clean exit becomes uncertain.
	zeroRec, err := receipts.BuildTestReceipt(receipts.TestInput{
		Command:  "go test ./empty",
		ExitCode: 0,
	})
	if err != nil {
		t.Fatalf("BuildTestReceipt zero: %v", err)
	}
	if zeroRec.Outcome != receipts.OutcomeUncertain {
		t.Fatalf("expected uncertain for zero tests, got %+v", zeroRec)
	}

	// Command timeout and cancellation precedence.
	toRec, err := receipts.BuildCommandReceipt(receipts.CommandInput{
		Command:  "sleep 60",
		TimedOut: true,
		ExitCode: 124,
	})
	if err != nil || toRec.Outcome != receipts.OutcomeTimeout {
		t.Fatalf("expected timeout outcome: rec=%+v err=%v", toRec, err)
	}
	cancelRec, err := receipts.BuildCommandReceipt(receipts.CommandInput{
		Command:   "sleep 60",
		Cancelled: true,
		TimedOut:  true,
	})
	if err != nil || cancelRec.Outcome != receipts.OutcomeCancelled {
		t.Fatalf("expected cancelled outcome: rec=%+v err=%v", cancelRec, err)
	}

	// Path traversal in LogStore is rejected by safefs.
	if _, err := store.ReadRawLog("../escape.log"); !errors.Is(err, safefs.ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape for traversal, got %v", err)
	}
}

func TestBuildBatchReceiptAndValidation(t *testing.T) {
	rOne, err := receipts.BuildEditReceipt(receipts.EditInput{
		ID:           "e_a",
		ChangedFiles: []string{"a.go"},
		DiffContent:  []byte("diff-a"),
		Duration:     10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	rTwo, err := receipts.BuildTestReceipt(receipts.TestInput{
		ID:       "t_b",
		ExitCode: 1,
		Passed:   3,
		Failed:   1,
		Duration: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	batch, err := receipts.BuildBatchReceipt(receipts.BatchInput{
		ID:       "batch_all",
		Tool:     "verify",
		Receipts: []receipts.ExecutionReceipt{rOne, rTwo},
	})
	if err != nil {
		t.Fatalf("BuildBatchReceipt: %v", err)
	}
	if batch.Kind != receipts.KindBatch || batch.Outcome != receipts.OutcomeFailed {
		t.Fatalf("unexpected batch kind/outcome: %+v", batch)
	}
	if batch.DurationMS != 35 || batch.Passed != 3 || batch.Failed != 1 {
		t.Fatalf("unexpected batch rollups: %+v", batch)
	}
	if batch.DiffDigest == "" {
		t.Fatalf("expected combined diff digest")
	}

	// Invalid digest rejected by VerifyDigest.
	if _, err := receipts.VerifyDigest(receipts.ExecutionReceipt{DiffDigest: "md5:123"}, []byte("x")); !errors.Is(err, receipts.ErrInvalidDigest) {
		t.Fatalf("expected ErrInvalidDigest, got %v", err)
	}
}
