package routing_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func TestApplyProjectRoutingAndReceiptCompaction(t *testing.T) {
	ctx := context.Background()
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}

	routed, err := routing.ApplyProjectRouting(ctx, "file_write", map[string]any{
		"project_id": "alpha",
		"path":       "sub/file.go",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasPID := routed["project_id"]; hasPID {
		t.Fatalf("expected project_id stripped after routing: %v", routed)
	}
	if routed["path"] != filepath.Join("projects", "alpha", "sub", "file.go") {
		t.Fatalf("unexpected routed path: %v", routed["path"])
	}

	patchOut, err := routing.ApplyProjectRouting(ctx, "apply_patch", map[string]any{
		"project_id": "alpha",
		"patch":      "--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patchOut["patch"].(string), "+++ b/projects/alpha/main.go") {
		t.Fatalf("unexpected prefixed patch: %v", patchOut["patch"])
	}

	compacted := routing.CompactToolReceipt("shell_exec", map[string]any{
		"ok":         true,
		"timed_out":  false,
		"spill_path": nil,
		"stderr":     "",
		"stdout":     "hi\n",
	}).(map[string]any)
	for _, removed := range []string{"timed_out", "spill_path", "stderr"} {
		if _, ok := compacted[removed]; ok {
			t.Fatalf("expected %q removed from compacted receipt: %v", removed, compacted)
		}
	}
}

func TestProjectRoutingMultiFileEditsSemanticNavAndCodemode(t *testing.T) {
	ctx := context.Background()
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}

	// 1. file_edit with edits[] must rewrite each edit.path under project root.
	editOut, err := routing.ApplyProjectRouting(ctx, "file_edit", map[string]any{
		"project_id": "alpha",
		"edits": []any{
			map[string]any{"path": "a.go", "old_text": "x", "new_text": "y"},
			map[string]any{"path": "pkg/b.go", "old_text": "1", "new_text": "2"},
		},
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	edits, ok := editOut["edits"].([]any)
	if !ok || len(edits) != 2 {
		t.Fatalf("expected 2 routed edits, got %#v", editOut["edits"])
	}
	if edits[0].(map[string]any)["path"] != filepath.Join("projects", "alpha", "a.go") {
		t.Fatalf("unexpected edits[0].path: %v", edits[0].(map[string]any)["path"])
	}
	if edits[1].(map[string]any)["path"] != filepath.Join("projects", "alpha", "pkg", "b.go") {
		t.Fatalf("unexpected edits[1].path: %v", edits[1].(map[string]any)["path"])
	}

	// 2. semantic_nav must route path (defaulting to project root when omitted).
	semOut, err := routing.ApplyProjectRouting(ctx, "semantic_nav", map[string]any{
		"project_id": "alpha",
		"action":     "symbols",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if semOut["path"] != filepath.Join("projects", "alpha") {
		t.Fatalf("expected semantic_nav path routed to project root, got %v", semOut["path"])
	}

	// 3. codemode must preserve project_id for native propagation.
	cmOut, err := routing.ApplyProjectRouting(ctx, "codemode", map[string]any{
		"project_id": "alpha",
		"code":       "return 1",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if cmOut["project_id"] != "alpha" {
		t.Fatalf("expected codemode to retain project_id=alpha, got %#v", cmOut)
	}
}

func TestResolveProjectRootByIDNameAndPath(t *testing.T) {
	ctx := context.Background()
	list := func(context.Context) (any, error) {
		return map[string]any{
			"projects": []map[string]any{
				{"project_id": "proj-1", "name": "Alpha Service", "root_path": "apps/alpha"},
				{"project_id": "proj-2", "name": "Beta Service", "root_path": "/srv/beta/"},
				{"project_id": "proj-3", "name": "Shared", "root_path": "apps/shared-a"},
				{"project_id": "proj-4", "name": "Shared", "root_path": "apps/shared-b"},
			},
		}, nil
	}

	cases := []struct {
		ref      string
		wantRoot string
	}{
		{"proj-1", "apps/alpha"},
		{"Alpha Service", "apps/alpha"},
		{"alpha service", "apps/alpha"},
		{"./apps/alpha/", "apps/alpha"},
		{"/srv/beta", "/srv/beta/"},
	}
	for _, tc := range cases {
		got, err := routing.ResolveProjectRoot(ctx, list, tc.ref)
		if err != nil || got != tc.wantRoot {
			t.Fatalf("ResolveProjectRoot(%q) = (%q, %v), want (%q, nil)", tc.ref, got, err, tc.wantRoot)
		}
	}

	if _, err := routing.ResolveProjectRoot(ctx, list, "Shared"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous error for duplicate project name, got %v", err)
	}
	if _, err := routing.ResolveProjectRoot(ctx, list, "does-not-exist"); err == nil || !strings.Contains(err.Error(), "unknown project_id") {
		t.Fatalf("expected unknown project_id error, got %v", err)
	}
}

func TestApplyProjectRoutingProjectAlias(t *testing.T) {
	ctx := context.Background()
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}

	// Native op normalizes project -> project_id.
	bootOut, err := routing.ApplyProjectRouting(ctx, "workspace_bootstrap", map[string]any{
		"project": "alpha",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if bootOut["project_id"] != "alpha" {
		t.Fatalf("expected project_id=alpha, got %#v", bootOut)
	}
	if _, hasAlias := bootOut["project"]; hasAlias {
		t.Fatalf("expected project alias removed, got %#v", bootOut)
	}

	// Path-routed op uses project alias and strips both project and project_id.
	readOut, err := routing.ApplyProjectRouting(ctx, "file_read", map[string]any{
		"project": "alpha",
		"path":    "README.md",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if readOut["path"] != filepath.Join("projects", "alpha", "README.md") {
		t.Fatalf("unexpected routed path: %#v", readOut)
	}
	if _, hasAlias := readOut["project"]; hasAlias {
		t.Fatalf("expected project alias stripped: %#v", readOut)
	}
	if _, hasPID := readOut["project_id"]; hasPID {
		t.Fatalf("expected project_id stripped: %#v", readOut)
	}

	// job_start keeps normalized project_id and routes cwd.
	jobOut, err := routing.ApplyProjectRouting(ctx, "job_start", map[string]any{
		"project": "alpha",
		"cwd":     "sub",
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if jobOut["project_id"] != "alpha" || jobOut["cwd"] != filepath.Join("projects", "alpha", "sub") {
		t.Fatalf("unexpected job_start routed args: %#v", jobOut)
	}
	if _, hasAlias := jobOut["project"]; hasAlias {
		t.Fatalf("expected project alias stripped from job_start: %#v", jobOut)
	}
}

func TestJoinProjectPathAvoidsDoublePrefix(t *testing.T) {
	cases := []struct {
		root string
		raw  string
		want string
	}{
		{"projects/alpha", "", "projects/alpha"},
		{"projects/alpha", ".", "projects/alpha"},
		{"projects/alpha", "projects/alpha", "projects/alpha"},
		{"projects/alpha/", "projects/alpha", "projects/alpha"},
		{"projects/alpha", "projects/alpha/sub/file.go", filepath.Join("projects", "alpha", "sub", "file.go")},
		{"projects/alpha/", "./projects/alpha/sub/file.go", filepath.Join("projects", "alpha", "sub", "file.go")},
		{"projects/alpha", "projects/alpha-beta/file.go", filepath.Join("projects", "alpha", "projects", "alpha-beta", "file.go")},
		{"projects/alpha", "sub/file.go", filepath.Join("projects", "alpha", "sub", "file.go")},
		{".", "sub/file.go", filepath.Join("sub", "file.go")},
		{"projects/alpha", "/abs/path.go", "/abs/path.go"},
		{"projects/alpha", "~/notes.md", "~/notes.md"},
	}
	for _, tc := range cases {
		if got := routing.JoinProjectPath(tc.root, tc.raw); got != tc.want {
			t.Fatalf("JoinProjectPath(%q, %q) = %q, want %q", tc.root, tc.raw, got, tc.want)
		}
	}
}

func TestProjectRoutingFileEditInheritsTopLevelPath(t *testing.T) {
	ctx := context.Background()
	resolve := func(_ context.Context, pid string) (string, error) {
		return filepath.Join("projects", pid), nil
	}

	editOut, err := routing.ApplyProjectRouting(ctx, "file_edit", map[string]any{
		"project_id": "alpha",
		"path":       "a.go",
		"edits": []any{
			map[string]any{"old_text": "x", "new_text": "y"},
			map[string]any{"path": "pkg/b.go", "old_text": "1", "new_text": "2"},
		},
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasPID := editOut["project_id"]; hasPID {
		t.Fatalf("expected project_id stripped: %#v", editOut)
	}
	wantA := filepath.Join("projects", "alpha", "a.go")
	wantB := filepath.Join("projects", "alpha", "pkg", "b.go")
	if editOut["path"] != wantA {
		t.Fatalf("expected top-level path=%q, got %#v", wantA, editOut["path"])
	}
	edits, ok := editOut["edits"].([]any)
	if !ok || len(edits) != 2 {
		t.Fatalf("expected 2 routed edits, got %#v", editOut["edits"])
	}
	if edits[0].(map[string]any)["path"] != wantA {
		t.Fatalf("expected edits[0].path=%q, got %#v", wantA, edits[0].(map[string]any)["path"])
	}
	if edits[1].(map[string]any)["path"] != wantB {
		t.Fatalf("expected edits[1].path=%q, got %#v", wantB, edits[1].(map[string]any)["path"])
	}

	multiOut, err := routing.ApplyProjectRouting(ctx, "multi_edit", map[string]any{
		"project_id": "alpha",
		"path":       "c.go",
		"edits": []any{
			map[string]any{"old_text": "m", "new_text": "n"},
		},
	}, resolve)
	if err != nil {
		t.Fatal(err)
	}
	wantC := filepath.Join("projects", "alpha", "c.go")
	if multiOut["path"] != wantC {
		t.Fatalf("expected multi_edit top-level path=%q, got %#v", wantC, multiOut["path"])
	}
	mEdits := multiOut["edits"].([]any)
	if mEdits[0].(map[string]any)["path"] != wantC {
		t.Fatalf("expected multi_edit edits[0].path=%q, got %#v", wantC, mEdits[0].(map[string]any)["path"])
	}
}
