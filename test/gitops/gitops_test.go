package gitops_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gitops"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestStatusDiffLog(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "mod.txt"), "line1\nline2\n")
	testutil.WriteFile(t, filepath.Join(root, "staged.txt"), "old\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")

	testutil.WriteFile(t, filepath.Join(root, "mod.txt"), "line1\nline2 changed\n")
	testutil.WriteFile(t, filepath.Join(root, "staged.txt"), "staged content\n")
	testutil.Git(t, root, "add", "staged.txt")
	testutil.WriteFile(t, filepath.Join(root, "untracked.txt"), "fresh\n")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	status, err := r.Status(ctx, gitops.StatusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if status.Branch != "main" || status.Head == "" || status.Clean {
		t.Fatalf("unexpected status: %+v", status)
	}
	byPath := make(map[string]gitops.StatusEntry)
	for _, e := range status.Entries {
		byPath[e.Path] = e
	}
	if e := byPath["mod.txt"]; e.Status != "modified" || !e.Unstaged {
		t.Fatalf("unexpected mod.txt entry: %+v", e)
	}
	if e := byPath["staged.txt"]; e.Status != "modified" || !e.Staged || e.Unstaged {
		t.Fatalf("unexpected staged.txt entry: %+v", e)
	}
	if e := byPath["untracked.txt"]; e.Status != "untracked" {
		t.Fatalf("unexpected untracked entry: %+v", e)
	}

	unstaged, err := r.Diff(ctx, gitops.DiffOptions{Paths: []string{"mod.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unstaged.Text, "+line2 changed") {
		t.Fatalf("unstaged diff missing change: %q", unstaged.Text)
	}
	if len(unstaged.Files) != 1 || unstaged.Files[0].Path != "mod.txt" {
		t.Fatalf("unexpected unstaged file list: %+v", unstaged.Files)
	}
	staged, err := r.Diff(ctx, gitops.DiffOptions{Staged: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(staged.Text, "+staged content") {
		t.Fatalf("staged diff missing change: %q", staged.Text)
	}
	if len(staged.Files) != 1 || staged.Files[0].Path != "staged.txt" {
		t.Fatalf("unexpected staged file list: %+v", staged.Files)
	}

	logs, err := r.Log(ctx, gitops.LogOptions{MaxCount: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.Entries) != 1 || logs.Entries[0].Subject != "init" || logs.Entries[0].Commit == "" {
		t.Fatalf("unexpected log: %+v", logs)
	}
}

func TestWorkspaceConfinement(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "ok.txt"), "ok\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	outside := t.TempDir()
	testutil.WriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../outside.txt", "/etc/passwd", "escape/secret.txt"} {
		if _, err := r.Status(ctx, gitops.StatusOptions{Paths: []string{bad}}); err == nil {
			t.Fatalf("expected path %q to be rejected", bad)
		}
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := gitops.New(sub); err == nil {
		t.Fatal("expected a subdirectory workspace to be rejected")
	}
	if _, err := gitops.New(t.TempDir()); err == nil {
		t.Fatal("expected a non-repository workspace to be rejected")
	}
}

func TestCommitStagedOnlyAndExplicitPaths(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.WriteFile(t, filepath.Join(root, "b.txt"), "b\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Staged-only commit must not pick up an unstaged sibling.
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a staged\n")
	testutil.WriteFile(t, filepath.Join(root, "b.txt"), "b modified\n")
	testutil.Git(t, root, "add", "a.txt")
	res, err := r.Commit(ctx, gitops.CommitOptions{Message: "stage a only"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Commit == "" || res.Subject != "stage a only" || res.Amended {
		t.Fatalf("unexpected commit result: %+v", res)
	}
	status, err := r.Status(ctx, gitops.StatusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range status.Entries {
		if e.Path == "a.txt" {
			t.Fatalf("a.txt should be clean after commit: %+v", e)
		}
		if e.Path == "b.txt" && !e.Unstaged {
			t.Fatalf("b.txt should remain unstaged: %+v", e)
		}
	}

	// Explicit path commit leaves other staged paths staged.
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a explicit\n")
	testutil.WriteFile(t, filepath.Join(root, "b.txt"), "b explicit\n")
	testutil.Git(t, root, "add", "a.txt", "b.txt")
	if _, err := r.Commit(ctx, gitops.CommitOptions{Message: "explicit a", Paths: []string{"a.txt"}}); err != nil {
		t.Fatal(err)
	}
	status, err = r.Status(ctx, gitops.StatusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	foundStagedB := false
	for _, e := range status.Entries {
		if e.Path == "b.txt" {
			foundStagedB = e.Staged
		}
		if e.Path == "a.txt" {
			t.Fatalf("a.txt should be clean after explicit commit: %+v", e)
		}
	}
	if !foundStagedB {
		t.Fatalf("b.txt should remain staged, entries: %+v", status.Entries)
	}

	// Unstage the remaining path before checking the empty-index guardrail.
	testutil.Git(t, root, "reset", "-q", "--", "b.txt")

	// Nothing staged is an explicit error rather than an empty commit.
	if _, err := r.Commit(ctx, gitops.CommitOptions{Message: "nothing"}); err == nil {
		t.Fatal("expected no staged changes error")
	}
}

func TestCommitAmendGuardrails(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Amending an unpublished HEAD is allowed.
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a amended\n")
	testutil.Git(t, root, "add", "a.txt")
	res, err := r.Commit(ctx, gitops.CommitOptions{Message: "amended", Amend: true})
	if err != nil || !res.Amended {
		t.Fatalf("unpushed amend failed: %+v %v", res, err)
	}
	if count := testutil.Git(t, root, "rev-list", "--count", "HEAD"); count != "1" {
		t.Fatalf("expected one commit after amend, got %s", count)
	}

	// Publishing HEAD makes amend unsafe.
	bare := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, bare, "init", "-q", "--bare", "-b", "main")
	testutil.Git(t, root, "remote", "add", "origin", bare)
	testutil.Git(t, root, "push", "-q", "-u", "origin", "main")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a published change\n")
	testutil.Git(t, root, "add", "a.txt")
	if _, err := r.Commit(ctx, gitops.CommitOptions{Message: "rewrite published", Amend: true}); !errors.Is(err, gitops.ErrAmendPublished) {
		t.Fatalf("expected ErrAmendPublished, got %v", err)
	}
}

func TestBranchOperations(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	list, err := r.Branch(ctx, gitops.BranchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Branches) != 1 || list.Branches[0].Name != "main" || !list.Branches[0].Current {
		t.Fatalf("unexpected initial branches: %+v", list.Branches)
	}
	if _, err := r.Branch(ctx, gitops.BranchOptions{Action: "create", Name: "feature"}); err != nil {
		t.Fatal(err)
	}
	list, err = r.Branch(ctx, gitops.BranchOptions{Action: "list"})
	if err != nil || len(list.Branches) != 2 {
		t.Fatalf("expected feature branch: %+v %v", list, err)
	}
	if _, err := r.Branch(ctx, gitops.BranchOptions{Action: "delete", Name: "feature"}); err != nil {
		t.Fatal(err)
	}
	list, err = r.Branch(ctx, gitops.BranchOptions{Action: "list"})
	if err != nil || len(list.Branches) != 1 {
		t.Fatalf("expected feature deletion: %+v %v", list, err)
	}
	if _, err := r.Branch(ctx, gitops.BranchOptions{Action: "delete", Name: "main"}); err == nil {
		t.Fatal("expected deleting the current branch to fail")
	}
	if _, err := r.Branch(ctx, gitops.BranchOptions{Action: "create", Name: "bad name"}); err == nil {
		t.Fatal("expected invalid branch name to fail")
	}
	if _, err := r.Branch(ctx, gitops.BranchOptions{Action: "delete", Name: "feature", Force: true}); err == nil {
		t.Fatal("expected forced branch operation to be rejected")
	}
}

func TestPushForceGuard(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := r.Push(ctx, gitops.PushOptions{Force: true}); !errors.Is(err, gitops.ErrForcePush) {
		t.Fatalf("expected ErrForcePush, got %v", err)
	}
	if _, err := r.Push(ctx, gitops.PushOptions{Refspecs: []string{"+main:main"}}); !errors.Is(err, gitops.ErrForcePush) {
		t.Fatalf("expected force refspec rejection, got %v", err)
	}
	if _, err := r.Push(ctx, gitops.PushOptions{Refspecs: []string{":main"}}); !errors.Is(err, gitops.ErrForcePush) {
		t.Fatalf("expected remote deletion refspec rejection, got %v", err)
	}
}

func TestCommitIncludeUntrackedStagesAll(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a updated\n")
	testutil.WriteFile(t, filepath.Join(root, "arch_answer.json"), "{\"answer\": 42}\n")

	res, err := r.Commit(ctx, gitops.CommitOptions{
		Message:          "commit tracked and untracked",
		IncludeUntracked: true,
	})
	if err != nil {
		t.Fatalf("Commit with IncludeUntracked failed: %v", err)
	}
	if res.Commit == "" {
		t.Fatalf("expected non-empty commit hash, got %+v", res)
	}
	if porcelain := testutil.Git(t, root, "status", "--porcelain"); porcelain != "" {
		t.Fatalf("expected clean working tree, got git status --porcelain:\n%s", porcelain)
	}
}

func TestCommitDotPathStagesUntracked(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")
	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a updated\n")
	testutil.WriteFile(t, filepath.Join(root, "arch_answer.json"), "{\"answer\": 42}\n")

	res, err := r.Commit(ctx, gitops.CommitOptions{
		Message: "commit dot path with untracked",
		Paths:   []string{"."},
	})
	if err != nil {
		t.Fatalf("Commit with Paths: [\".\"] failed: %v", err)
	}
	if res.Commit == "" {
		t.Fatalf("expected non-empty commit hash, got %+v", res)
	}
	if porcelain := testutil.Git(t, root, "status", "--porcelain"); porcelain != "" {
		t.Fatalf("expected clean working tree, got git status --porcelain:\n%s", porcelain)
	}
}
