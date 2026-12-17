package desktop_test

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/desktop"
)

func TestCaptureEvidencePersistsIntent(t *testing.T) {
	mgr, err := desktop.New(desktop.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	ctx := desktop.WithTaskID(context.Background(), "task-intent")
	_, err = mgr.CaptureEvidence(ctx, "cua_verify_state", map[string]any{
		"intent": "Verify login button is visible before submitting",
	}, desktop.Result{
		Content:           []desktop.Content{{Type: "text", Text: `{"matched":true}`}},
		StructuredContent: map[string]any{"matched": true, "window_title": "Browser"},
	})
	if err != nil {
		t.Fatalf("CaptureEvidence failed: %v", err)
	}

	rows, err := mgr.ListEvidence("task-intent", 10)
	if err != nil {
		t.Fatalf("ListEvidence failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 evidence row, got %d", len(rows))
	}
	if rows[0].Intent != "Verify login button is visible before submitting" {
		t.Fatalf("expected persisted intent, got %q", rows[0].Intent)
	}
}

func TestCaptureEvidenceTruncatesIntentOnUTF8Boundary(t *testing.T) {
	mgr, err := desktop.New(desktop.Config{Root: testRoot(t)})
	if err != nil {
		t.Fatal(err)
	}

	// 510 ASCII bytes + 4-byte emoji "🎉" straddles byte 512; raw intent[:512] would split the rune.
	prefix := strings.Repeat("a", 510)
	longIntent := prefix + "🎉trailing"

	ctx := desktop.WithTaskID(context.Background(), "task-utf8-intent")
	_, err = mgr.CaptureEvidence(ctx, "cua_verify_state", map[string]any{
		"intent": longIntent,
	}, desktop.Result{
		Content:           []desktop.Content{{Type: "text", Text: `{"matched":true}`}},
		StructuredContent: map[string]any{"matched": true, "window_title": "Browser"},
	})
	if err != nil {
		t.Fatalf("CaptureEvidence failed: %v", err)
	}

	rows, err := mgr.ListEvidence("task-utf8-intent", 10)
	if err != nil {
		t.Fatalf("ListEvidence failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 evidence row, got %d", len(rows))
	}
	got := rows[0].Intent
	if !utf8.ValidString(got) {
		t.Fatalf("truncated intent is not valid UTF-8: %q", got)
	}
	if len(got) > 512 {
		t.Fatalf("expected truncated intent <= 512 bytes, got %d", len(got))
	}
	if got != prefix {
		t.Fatalf("expected intent truncated cleanly before 4-byte rune (len=%d), got len=%d", len(prefix), len(got))
	}

	// Pure multi-byte CJK intent > 512 bytes (3 bytes per rune -> 510 bytes max = 170 runes).
	cjkIntent := strings.Repeat("漢", 200)
	ctx2 := desktop.WithTaskID(context.Background(), "task-utf8-cjk")
	_, err = mgr.CaptureEvidence(ctx2, "cua_verify_state", map[string]any{
		"intent": cjkIntent,
	}, desktop.Result{
		Content:           []desktop.Content{{Type: "text", Text: `{"matched":true}`}},
		StructuredContent: map[string]any{"matched": true, "window_title": "Browser"},
	})
	if err != nil {
		t.Fatalf("CaptureEvidence CJK failed: %v", err)
	}
	rows2, err := mgr.ListEvidence("task-utf8-cjk", 10)
	if err != nil {
		t.Fatalf("ListEvidence CJK failed: %v", err)
	}
	if len(rows2) != 1 {
		t.Fatalf("expected 1 CJK evidence row, got %d", len(rows2))
	}
	gotCJK := rows2[0].Intent
	if !utf8.ValidString(gotCJK) {
		t.Fatalf("truncated CJK intent is not valid UTF-8: %q", gotCJK)
	}
	if len(gotCJK) != 510 {
		t.Fatalf("expected CJK intent truncated to 510 bytes (170 runes), got %d bytes", len(gotCJK))
	}
}
