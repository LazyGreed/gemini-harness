package hooks_test

import (
	"context"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/hooks"
)

func TestRunWithEditMiddlewareDiagnosticsTimeoutBudgetAndIndicator(t *testing.T) {
	root := t.TempDir()

	var observedBudget time.Duration
	res, err := hooks.RunWithEditMiddleware(context.Background(), hooks.EditMiddlewareOptions{
		WorkspaceRoot:   root,
		WantDiagnostics: true,
		Diagnostics: func(ctx context.Context, path string) (any, error) {
			if dl, ok := ctx.Deadline(); ok {
				observedBudget = time.Until(dl)
			}
			return nil, context.DeadlineExceeded
		},
	}, func() (map[string]any, []string, error) {
		return map[string]any{"ok": true}, []string{"app.go"}, nil
	})
	if err != nil {
		t.Fatalf("RunWithEditMiddleware failed: %v", err)
	}
	if observedBudget < 3*time.Second {
		t.Fatalf("expected diagnostics context timeout budget ~5s, got %v", observedBudget)
	}
	diags, ok := res["diagnostics"].([]any)
	if !ok || len(diags) != 1 {
		t.Fatalf("expected 1 diagnostics entry, got %#v", res["diagnostics"])
	}
	entry, ok := diags[0].(map[string]any)
	if !ok || entry["timed_out"] != true {
		t.Fatalf("expected timed_out=true on timeout diagnostics entry, got %#v", diags[0])
	}
}
