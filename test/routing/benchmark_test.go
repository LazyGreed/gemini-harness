package routing_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func buildBenchmarkMachineRegistry(tb testing.TB, count int) *routing.MachineRegistry {
	tb.Helper()
	reg, err := routing.NewMachineRegistry(filepath.Join(tb.TempDir(), "machines.json"))
	if err != nil {
		tb.Fatal(err)
	}
	for i := range count {
		tags := []string{"pool-general"}
		if i == count/2 {
			tags = append(tags, "gpu-h100")
		}
		if err := reg.Register(routing.MachineSpec{
			ID:            routing.MachineID(fmt.Sprintf("node-%03d", i)),
			Transport:     routing.TransportLocal,
			WorkspaceRoot: "/tmp/ws",
			Tags:          tags,
			Enabled:       true,
		}); err != nil {
			tb.Fatal(err)
		}
	}
	return reg
}

func buildBenchmarkProjectRows(count int) []map[string]any {
	rows := make([]map[string]any, 0, count)
	for i := range count {
		rows = append(rows, map[string]any{
			"project_id": fmt.Sprintf("proj-%03d", i),
			"name":       fmt.Sprintf("Service-%03d", i),
			"root_path":  fmt.Sprintf("/workspace/service-%03d", i),
		})
	}
	return rows
}

func TestProjectIndexResolutionAndAmbiguity(t *testing.T) {
	rows := []map[string]any{
		{"project_id": "p-alpha", "name": "Alpha", "root_path": "/ws/alpha"},
		{"project_id": "p-dup-1", "name": "Shared", "root_path": "/ws/shared-one"},
		{"project_id": "p-dup-2", "name": "Shared", "root_path": "/ws/shared-two"},
	}
	idx := routing.NewProjectIndex(rows)

	if root, err := idx.Resolve("p-alpha"); err != nil || root != "/ws/alpha" {
		t.Fatalf("Resolve(id) = (%q, %v), want (/ws/alpha, nil)", root, err)
	}
	if root, err := idx.Resolve("Alpha"); err != nil || root != "/ws/alpha" {
		t.Fatalf("Resolve(exact name) = (%q, %v), want (/ws/alpha, nil)", root, err)
	}
	if root, err := idx.Resolve("alpha"); err != nil || root != "/ws/alpha" {
		t.Fatalf("Resolve(fold name) = (%q, %v), want (/ws/alpha, nil)", root, err)
	}
	if root, err := idx.Resolve("/ws/alpha/"); err != nil || root != "/ws/alpha" {
		t.Fatalf("Resolve(norm root) = (%q, %v), want (/ws/alpha, nil)", root, err)
	}
	if _, err := idx.Resolve("Shared"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("Resolve(ambiguous) err = %v, want ambiguous error", err)
	}
	if _, err := idx.Resolve("missing"); err == nil || !strings.Contains(err.Error(), "unknown project_id") {
		t.Fatalf("Resolve(missing) err = %v, want unknown project_id error", err)
	}
}

func BenchmarkMachineRegistryResolve(b *testing.B) {
	reg := buildBenchmarkMachineRegistry(b, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := reg.Resolve("node-032"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMachineRegistryResolveByTag(b *testing.B) {
	reg := buildBenchmarkMachineRegistry(b, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matches := reg.ResolveByTag("gpu-h100")
		if len(matches) != 1 {
			b.Fatalf("expected 1 match, got %d", len(matches))
		}
	}
}

func BenchmarkProjectIndexResolveByID(b *testing.B) {
	idx := routing.NewProjectIndex(buildBenchmarkProjectRows(128))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := idx.Resolve("proj-099"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProjectIndexResolveByName(b *testing.B) {
	idx := routing.NewProjectIndex(buildBenchmarkProjectRows(128))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := idx.Resolve("Service-099"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResolveProjectRootSinglePass(b *testing.B) {
	payload := map[string]any{"projects": buildBenchmarkProjectRows(128)}
	listFn := func(context.Context) (any, error) { return payload, nil }
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := routing.ResolveProjectRoot(ctx, listFn, "proj-099"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkApplyProjectRoutingHotPath(b *testing.B) {
	idx := routing.NewProjectIndex(buildBenchmarkProjectRows(128))
	resolver := func(_ context.Context, pid string) (string, error) {
		return idx.Resolve(pid)
	}
	ctx := context.Background()
	args := map[string]any{"project_id": "proj-099", "path": "cmd/main.go"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := routing.ApplyProjectRouting(ctx, "file_read", args, resolver); err != nil {
			b.Fatal(err)
		}
	}
}
