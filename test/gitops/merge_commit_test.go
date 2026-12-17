package gitops_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gitops"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestMergeCommitWithExplicitPathsAndStatusFiltering(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "base.txt"), "initial\n")
	testutil.WriteFile(t, filepath.Join(root, "other.txt"), "unchanged\n")
	testutil.CommitAll(t, root, "init")

	testutil.Git(t, root, "checkout", "-b", "feature")
	testutil.WriteFile(t, filepath.Join(root, "base.txt"), "feature change\n")
	testutil.CommitAll(t, root, "feature edit")

	testutil.Git(t, root, "checkout", "main")
	testutil.WriteFile(t, filepath.Join(root, "base.txt"), "main change\n")
	testutil.CommitAll(t, root, "main edit")

	// Start a conflicting merge so MERGE_HEAD exists.
	mergeCmd := exec.Command("git", "merge", "--no-commit", "feature")
	mergeCmd.Dir = root
	if err := mergeCmd.Run(); err == nil {
		t.Fatal("expected merge conflict on base.txt")
	}

	// Leave an unrelated unstaged modification in other.txt to verify Status
	// honors opts.Paths even while MERGE_HEAD exists.
	testutil.WriteFile(t, filepath.Join(root, "other.txt"), "unstaged edit\n")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	filtered, err := r.Status(ctx, gitops.StatusOptions{Paths: []string{"base.txt"}})
	if err != nil {
		t.Fatalf("Status with path filter failed: %v", err)
	}
	if len(filtered.Entries) != 1 || filtered.Entries[0].Path != "base.txt" {
		t.Fatalf("expected Status(Paths=[base.txt]) to return only base.txt during merge, got %+v", filtered.Entries)
	}

	// Resolve conflict and commit passing explicit Paths (RFC-0002).
	testutil.WriteFile(t, filepath.Join(root, "base.txt"), "resolved content\n")
	res, err := r.Commit(ctx, gitops.CommitOptions{
		Message: "merge feature into main",
		Paths:   []string{"base.txt"},
	})
	if err != nil {
		t.Fatalf("Commit during merge with explicit Paths failed: %v", err)
	}
	if res.Commit == "" || res.Subject != "merge feature into main" {
		t.Fatalf("unexpected commit result: %+v", res)
	}

	// Verify the resulting commit has two parents (a real merge commit).
	parentsLine := strings.TrimSpace(testutil.Git(t, root, "rev-list", "--parents", "-n", "1", "HEAD"))
	if fields := strings.Fields(parentsLine); len(fields) != 3 {
		t.Fatalf("expected merge commit with 2 parents, got %q", parentsLine)
	}
	// MERGE_HEAD should be cleared after the merge commit completes.
	verifyCmd := exec.Command("git", "rev-parse", "-q", "--verify", "MERGE_HEAD")
	verifyCmd.Dir = root
	if err := verifyCmd.Run(); err == nil {
		t.Fatal("expected MERGE_HEAD to be cleared after merge commit")
	}
}

func TestMergeCommitNoDiffBypassesEmptyCheck(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "file.txt"), "same\n")
	testutil.CommitAll(t, root, "init")

	testutil.Git(t, root, "checkout", "-b", "side")
	testutil.WriteFile(t, filepath.Join(root, "file.txt"), "temp\n")
	testutil.CommitAll(t, root, "temp")
	testutil.WriteFile(t, filepath.Join(root, "file.txt"), "same\n")
	testutil.CommitAll(t, root, "revert to same")

	testutil.Git(t, root, "checkout", "main")
	// --no-commit --no-ff creates MERGE_HEAD with zero staged tree diff against HEAD.
	testutil.Git(t, root, "merge", "--no-commit", "--no-ff", "side")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Commit(context.Background(), gitops.CommitOptions{
		Message: "merge no-diff side branch",
	})
	if err != nil {
		t.Fatalf("Commit during no-diff merge failed: %v", err)
	}
	if res.Commit == "" {
		t.Fatalf("expected commit SHA, got %+v", res)
	}
	parentsLine := strings.TrimSpace(testutil.Git(t, root, "rev-list", "--parents", "-n", "1", "HEAD"))
	if fields := strings.Fields(parentsLine); len(fields) != 3 {
		t.Fatalf("expected merge commit with 2 parents, got %q", parentsLine)
	}
}
