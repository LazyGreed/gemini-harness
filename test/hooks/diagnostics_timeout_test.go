package hooks_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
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

func TestRunWithEditMiddlewareConcurrentDiagnosticsAndSingleHooksLoad(t *testing.T) {
	root := t.TempDir()
	hdir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(hdir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(hdir, "hooks.toml")
	if err := os.WriteFile(hooksPath, []byte("[[on_edit]]\nname = \"check\"\nglob = \"*.go\"\ncommand = \"echo ok\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	files := []string{"a.go", "b.go", "c.go", "d.go", "e.go"}
	entered := make(chan struct{}, len(files))
	release := make(chan struct{})
	var hookCalls atomic.Int32

	res, err := hooks.RunWithEditMiddleware(context.Background(), hooks.EditMiddlewareOptions{
		WorkspaceRoot:   root,
		WantDiagnostics: true,
		RunCommand: func(context.Context, string, string, int) (int, string, error) {
			hookCalls.Add(1)
			return 0, "ok", nil
		},
		Diagnostics: func(ctx context.Context, path string) (any, error) {
			entered <- struct{}{}
			select {
			case <-release:
				return map[string]any{"path": path, "ok": true}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}, func() (map[string]any, []string, error) {
		// Corrupt hooks.toml during apply(): if RunWithEditMiddleware loaded hooks.toml
		// once before apply(), post-edit hooks must still succeed without re-reading disk.
		if err := os.WriteFile(hooksPath, []byte("invalid = [toml\n"), 0o600); err != nil {
			return nil, nil, err
		}
		go func() {
			for range len(files) {
				<-entered
			}
			close(release)
		}()
		return map[string]any{"ok": true}, files, nil
	})
	if err != nil {
		t.Fatalf("RunWithEditMiddleware failed: %v", err)
	}
	if hookCalls.Load() != int32(len(files)) {
		t.Fatalf("expected %d hook calls from single pre-loaded config, got %d", len(files), hookCalls.Load())
	}
	diags, ok := res["diagnostics"].([]any)
	if !ok || len(diags) != len(files) {
		t.Fatalf("expected %d diagnostics entries, got %#v", len(files), res["diagnostics"])
	}
	for i, wantPath := range files {
		entry, ok := diags[i].(map[string]any)
		if !ok || entry["path"] != wantPath || entry["ok"] != true {
			t.Fatalf("diagnostics[%d] expected path=%s ok=true, got %#v", i, wantPath, diags[i])
		}
	}
}
