package dispatch_test

import (
	"context"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func BenchmarkDispatcherCatalogLookup(b *testing.B) {
	d := newTestDispatcherWithRoutes(nil)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, ok := d.CatalogOperation("git_ops"); !ok {
			b.Fatal("missing git_ops")
		}
	}
}

func BenchmarkDispatcherPrepareActionOp(b *testing.B) {
	d := newTestDispatcherWithRoutes(nil)
	args := map[string]any{"action": "status"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := d.Prepare("git_ops", args); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDispatcherPrepareAliasArg(b *testing.B) {
	d := newTestDispatcherWithRoutes(nil)
	args := map[string]any{"code": "print(1)", "path": "."}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := d.Prepare("code_run", args); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDispatcherDescribeCompact(b *testing.B) {
	d := newTestDispatcherWithRoutes(nil)
	ctx := context.Background()
	args := map[string]any{"compact": true}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := d.Call(ctx, "describe", args); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDispatcherCallInspectHotPath(b *testing.B) {
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"compute": func(ctx context.Context, name string, args map[string]any) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})
	ctx := context.Background()
	req := map[string]any{
		"name": "file_read",
		"args": map[string]any{"path": "README.md"},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := d.Call(ctx, "inspect", req); err != nil {
			b.Fatal(err)
		}
	}
}
