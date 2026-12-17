package desktop_test

import (
	"context"
	"testing"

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
