package checkpoint_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestCheckpointInWorkspaceAbsolutePathCreateAndRestore(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "nested", "app.txt")
	created := filepath.Join(root, "nested", "created.txt")
	testutil.WriteFile(t, existing, "original-content\n")

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	res, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{
		"action": "create",
		"label":  "abs-in-workspace",
		"paths":  []any{existing, created},
	})
	if err != nil {
		t.Fatalf("expected in-workspace absolute paths to succeed, got: %v", err)
	}
	cp := res.(map[string]any)["checkpoint"].(checkpoint.Manifest)
	if len(cp.Files) != 2 {
		t.Fatalf("expected 2 entries, got %+v", cp.Files)
	}
	if cp.Files[0].Path != filepath.Join("nested", "app.txt") || !cp.Files[0].Existed {
		t.Fatalf("expected normalized relative path for existing file, got %+v", cp.Files[0])
	}
	if cp.Files[1].Path != filepath.Join("nested", "created.txt") || cp.Files[1].Existed {
		t.Fatalf("expected normalized relative path for non-existent file, got %+v", cp.Files[1])
	}

	testutil.WriteFile(t, existing, "mutated-content\n")
	testutil.WriteFile(t, created, "newly-created\n")

	if _, err := m.Call(context.Background(), "checkpoint_manage", map[string]any{
		"action":        "restore",
		"checkpoint_id": cp.ID,
	}); err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	if got := testutil.ReadFile(t, existing); got != "original-content\n" {
		t.Fatalf("expected restored content, got %q", got)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatalf("expected newly created file to be removed on restore, stat err=%v", err)
	}
}

func TestCheckpointInWorkspaceAbsolutePathRejectsSymlinksAndProtectedDirs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	testutil.WriteFile(t, outsideFile, "outside\n")

	gitFile := filepath.Join(root, ".git", "config")
	harnessFile := filepath.Join(root, ".harness", "config.toml")
	wtFile := filepath.Join(root, ".wt", "stream", "target.txt")
	testutil.WriteFile(t, gitFile, "git-cfg\n")
	testutil.WriteFile(t, harnessFile, "harness-cfg\n")
	testutil.WriteFile(t, wtFile, "wt-target\n")

	directLink := filepath.Join(root, "escape.txt")
	if err := os.Symlink(outsideFile, directLink); err != nil {
		t.Fatal(err)
	}
	gitAliasDir := filepath.Join(root, "git-alias")
	if err := os.Symlink(filepath.Join(root, ".git"), gitAliasDir); err != nil {
		t.Fatal(err)
	}
	outsideAliasDir := filepath.Join(root, "outside-alias")
	if err := os.Symlink(outside, outsideAliasDir); err != nil {
		t.Fatal(err)
	}

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
	}{
		{name: "direct-symlink", path: directLink},
		{name: "symlink-dir-to-git", path: filepath.Join(gitAliasDir, "config")},
		{name: "symlink-dir-to-outside", path: filepath.Join(outsideAliasDir, "secret.txt")},
		{name: "protected-git", path: gitFile},
		{name: "protected-harness", path: harnessFile},
		{name: "protected-wt", path: wtFile},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Create("abs-reject-"+tc.name, []string{tc.path}); err == nil {
				t.Fatalf("expected Create to reject %s (%q), but succeeded", tc.name, tc.path)
			}
		})
	}
}

func TestCheckpointOutsideWorkspaceReturnsClearConfinementError(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "external.txt")
	testutil.WriteFile(t, outsideFile, "external\n")

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
	}{
		{name: "outside-absolute", path: outsideFile},
		{name: "parent-traversal", path: "../escape.txt"},
		{name: "nested-traversal", path: "a/../../escape.txt"},
		{name: "tilde-home", path: "~/secret.txt"},
		{name: "tilde-only", path: "~"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.Create("outside-"+tc.name, []string{tc.path})
			if err == nil {
				t.Fatalf("expected error for %s (%q), got nil", tc.name, tc.path)
			}
			if !errors.Is(err, safefs.ErrPathEscape) {
				t.Fatalf("expected error wrapping safefs.ErrPathEscape for %s, got: %v", tc.name, err)
			}
			msg := strings.ToLower(err.Error())
			if !strings.Contains(msg, "workspace-confined") || !strings.Contains(msg, "host mode") {
				t.Fatalf("expected clear workspace-confined host-mode error for %s, got: %v", tc.name, err)
			}
		})
	}
}

func TestCheckpointRejectsDirectories(t *testing.T) {
	root := t.TempDir()
	subDir := filepath.Join(root, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := checkpoint.New(root)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
	}{
		{name: "relative-dir", path: "subdir"},
		{name: "absolute-dir", path: subDir},
		{name: "workspace-root-relative", path: "."},
		{name: "workspace-root-absolute", path: root},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.Create("dir-"+tc.name, []string{tc.path})
			if err == nil {
				t.Fatalf("expected directory path %s (%q) to be rejected", tc.name, tc.path)
			}
			if !strings.Contains(err.Error(), "must be a regular file") {
				t.Fatalf("expected regular file error for %s, got: %v", tc.name, err)
			}
		})
	}
}
