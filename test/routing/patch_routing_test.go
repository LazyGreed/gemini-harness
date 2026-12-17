package routing_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func TestPrefixPatchPathsBareHeadersTimestampsAndDevNull(t *testing.T) {
	// 1. Bare relative headers with timestamps + /dev/null create/delete.
	patch := strings.Join([]string{
		"--- /dev/null\t1970-01-01 00:00:00 +0000",
		"+++ added.go\t2026-01-01 00:00:00 +0000",
		"@@ -0,0 +1 @@",
		"+package main",
		"--- old.go\t2026-01-01 00:00:00 +0000",
		"+++ /dev/null\t1970-01-01 00:00:00 +0000",
		"@@ -1 +0,0 @@",
		"-package old",
		"--- \"a/sub/my file.txt\"\t2026-01-01",
		"+++ \"b/sub/my file.txt\"\t2026-01-01",
		"@@ -1 +1 @@",
		"-a",
		"+b",
	}, "\n")

	got := routing.PrefixPatchPaths(patch, "projects/alpha")
	wantLines := []string{
		"--- /dev/null\t1970-01-01 00:00:00 +0000",
		"+++ b/projects/alpha/added.go\t2026-01-01 00:00:00 +0000",
		"--- a/projects/alpha/old.go\t2026-01-01 00:00:00 +0000",
		"+++ /dev/null\t1970-01-01 00:00:00 +0000",
		"--- \"a/projects/alpha/sub/my file.txt\"\t2026-01-01",
		"+++ \"b/projects/alpha/sub/my file.txt\"\t2026-01-01",
	}
	for _, want := range wantLines {
		if !strings.Contains(got, want) {
			t.Fatalf("expected routed patch to contain %q, got:\n%s", want, got)
		}
	}

	// 2. Absolute projectRoot emits bare headers (never a//abs/path) and preserves timestamps.
	absPatch := strings.Join([]string{
		"--- a/main.go\t2026-01-01",
		"+++ b/main.go\t2026-01-02",
		"@@ -1 +1 @@",
		"-a",
		"+b",
		"--- util.go",
		"+++ util.go",
		"@@ -1 +1 @@",
		"-x",
		"+y",
	}, "\n")
	absGot := routing.PrefixPatchPaths(absPatch, "/srv/beta")
	for _, want := range []string{
		"--- /srv/beta/main.go\t2026-01-01",
		"+++ /srv/beta/main.go\t2026-01-02",
		"--- /srv/beta/util.go",
		"+++ /srv/beta/util.go",
	} {
		if !strings.Contains(absGot, want) {
			t.Fatalf("expected abs-routed patch to contain %q, got:\n%s", want, absGot)
		}
	}
	if strings.Contains(absGot, "a//srv/") || strings.Contains(absGot, "b//srv/") {
		t.Fatalf("unexpected double-slash header in abs-routed patch:\n%s", absGot)
	}

	// 3. ApplyProjectRouting routes bare apply_patch diffs end-to-end.
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}
	routed, err := routing.ApplyProjectRouting(context.Background(), "apply_patch", map[string]any{
		"project_id": "alpha",
		"patch":      "--- pkg/app.go\n+++ pkg/app.go\n@@ -1 +1 @@\n-old\n+new\n",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	routedPatch, _ := routed["patch"].(string)
	if !strings.Contains(routedPatch, "--- a/projects/alpha/pkg/app.go") || !strings.Contains(routedPatch, "+++ b/projects/alpha/pkg/app.go") {
		t.Fatalf("unexpected ApplyProjectRouting bare patch output:\n%s", routedPatch)
	}
}
