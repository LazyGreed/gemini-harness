package compute_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func TestManagedWorktreesProtectedInFileTools(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "project")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{root, nested} {
		git(t, repo, "init", "-q")
		writeFixture(t, filepath.Join(repo, "tracked"), "checkout content\n")
		git(t, repo, "add", "tracked")
		git(t, repo, "-c", "user.name=Compute Test", "-c", "user.email=compute@example.invalid", "commit", "-qm", "fixture")
	}
	writeFixture(t, filepath.Join(root, ".git/info/exclude"), "/project/\n")
	e, err := compute.New(compute.Config{Root: root, RepositoryRoots: []string{"project"}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, repo := range []string{root, nested} {
		if err := e.CheckWorktreeRoot(repo); err != nil {
			t.Fatal(err)
		}
		if got := git(t, repo, "check-ignore", "--", ".wt/task/future"); got != ".wt/task/future" {
			t.Fatalf("startup .wt was not excluded: %q", got)
		}
		if got := git(t, repo, "status", "--porcelain", "--untracked-files=all"); got != "" {
			t.Fatalf("worktree setup dirtied the repository: %q", got)
		}
	}
	if err := e.CheckWorktreeRoot("unexpected-project"); err == nil {
		t.Fatal("unreserved project accepted for managed worktree creation")
	}

	for _, repo := range []string{root, nested} {
		checkout := filepath.Join(repo, ".wt/task/future")
		git(t, repo, "worktree", "add", "--detach", "-q", checkout)
		if data, err := os.ReadFile(filepath.Join(checkout, "tracked")); err != nil || string(data) != "checkout content\n" {
			t.Fatalf("host could not read newly managed checkout: %q, %v", data, err)
		}
	}
	for _, path := range []string{".wt/task/future/tracked", "project/.wt/task/future/tracked"} {
		failCall(t, e, "file_read", map[string]any{"path": path})
	}
	tree := call(t, e, "file_tree", nil)
	if strings.Contains(tree["tree"].(string), ".wt") {
		t.Fatal(tree)
	}
	if err := os.Link(filepath.Join(root, ".wt/task/future/tracked"), filepath.Join(root, "worktree-hardlink")); err != nil {
		t.Fatal(err)
	}
	failCall(t, e, "file_read", map[string]any{"path": "worktree-hardlink"})
}

func TestReservedNameStubsDoNotConsumeMetadataInventory(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		for i := range 515 {
			dir := filepath.Join(cfg.Root, fmt.Sprintf("fixture-%03d", i))
			if i%2 == 0 {
				writeFixture(t, filepath.Join(dir, ".git"), "ordinary text")
			} else {
				writeFixture(t, filepath.Join(dir, ".git/notes"), "ordinary directory")
			}
			writeFixture(t, filepath.Join(dir, ".harness/notes"), "ordinary directory")
		}
	})
	// Entries resembling real metadata cannot enlarge the approved inventory,
	// even after a service restart.
	initNestedGit(t, e.Root(), "after-startup")
	for i := range 515 {
		path := filepath.Join(e.Root(), fmt.Sprintf("fixture-%03d/.harness/state", i))
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := compute.New(compute.Config{Root: e.Root()})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	masks, err := reopened.MetadataMaskPaths(context.Background())
	if err != nil || len(masks) != 3 {
		t.Fatalf("expected only the three reserved root metadata paths: %v, %v", masks, err)
	}
	r := call(t, reopened, "shell_exec", map[string]any{"command": "printf available"})
	if r["exit_code"] != 0 || r["stdout"] != "available" {
		t.Fatal(r)
	}
}

func TestReservedWorktreeRejectsSymlinkAndReplacement(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".wt")); err != nil {
		t.Fatal(err)
	}
	if e, err := compute.New(compute.Config{Root: root}); err == nil {
		e.Close()
		t.Fatal("accepted a host-symlink worktree directory")
	}
	e := engine(t, nil)
	path := filepath.Join(e.Root(), ".wt")
	if err := os.Rename(path, filepath.Join(e.Root(), "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := e.CheckWorktreeRoot("."); err == nil {
		t.Fatal("admitted replaced .wt directory")
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
}

func TestExternalHardlinksAllowedInMetadataScanButRejectedInFileRead(t *testing.T) {
	parent := t.TempDir()
	external := filepath.Join(parent, "store-file")
	writeFixture(t, external, "shared store content\n")

	root := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(filepath.Join(root, "node_modules/pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "node_modules/pkg/index.js")
	if err := os.Link(external, linked); err != nil {
		t.Fatal(err)
	}

	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatalf("compute.New rejected workspace with external hardlink: %v", err)
	}
	defer e.Close()

	if _, err := e.MetadataMaskPaths(context.Background()); err != nil {
		t.Fatalf("MetadataMaskPaths rejected workspace with external hardlink: %v", err)
	}

	stagedRel := ".harness/state/workflow-go-v1/clone-0123456789abcdef0123456789abcdef/checkout"
	stagedDir := filepath.Join(root, stagedRel)
	if err := os.MkdirAll(filepath.Join(stagedDir, ".venv/lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(external, filepath.Join(stagedDir, ".venv/lib/mod.py")); err != nil {
		t.Fatal(err)
	}
	if err := e.EnrollProjectMetadata(context.Background(), "demo-app", stagedRel); err != nil {
		t.Fatalf("EnrollProjectMetadata rejected staged checkout with external hardlink: %v", err)
	}

	failCall(t, e, "file_read", map[string]any{"path": "node_modules/pkg/index.js"})
}
