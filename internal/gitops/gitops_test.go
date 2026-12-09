package gitops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	testGit(t, root, "init", "-q", "-b", "main")
	testGit(t, root, "config", "user.name", "Test")
	testGit(t, root, "config", "user.email", "test@example.invalid")
	return root
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStatusDiffLog(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "mod.txt"), "line1\nline2\n")
	writeFile(t, filepath.Join(root, "staged.txt"), "old\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")

	writeFile(t, filepath.Join(root, "mod.txt"), "line1\nline2 changed\n")
	writeFile(t, filepath.Join(root, "staged.txt"), "staged content\n")
	testGit(t, root, "add", "staged.txt")
	writeFile(t, filepath.Join(root, "untracked.txt"), "fresh\n")

	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	status, err := r.Status(ctx, StatusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if status.Branch != "main" || status.Head == "" || status.Clean {
		t.Fatalf("unexpected status: %+v", status)
	}
	byPath := make(map[string]StatusEntry)
	for _, e := range status.Entries {
		byPath[e.Path] = e
	}
	if e := byPath["mod.txt"]; e.Status != "modified" || e.Unstaged == false {
		t.Fatalf("unexpected mod.txt entry: %+v", e)
	}
	if e := byPath["staged.txt"]; e.Status != "modified" || e.Staged == false || e.Unstaged {
		t.Fatalf("unexpected staged.txt entry: %+v", e)
	}
	if e := byPath["untracked.txt"]; e.Status != "untracked" {
		t.Fatalf("unexpected untracked entry: %+v", e)
	}

	unstaged, err := r.Diff(ctx, DiffOptions{Paths: []string{"mod.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unstaged.Text, "+line2 changed") {
		t.Fatalf("unstaged diff missing change: %q", unstaged.Text)
	}
	if len(unstaged.Files) != 1 || unstaged.Files[0].Path != "mod.txt" {
		t.Fatalf("unexpected unstaged file list: %+v", unstaged.Files)
	}
	staged, err := r.Diff(ctx, DiffOptions{Staged: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(staged.Text, "+staged content") {
		t.Fatalf("staged diff missing change: %q", staged.Text)
	}
	if len(staged.Files) != 1 || staged.Files[0].Path != "staged.txt" {
		t.Fatalf("unexpected staged file list: %+v", staged.Files)
	}

	logs, err := r.Log(ctx, LogOptions{MaxCount: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.Entries) != 1 || logs.Entries[0].Subject != "init" || logs.Entries[0].Commit == "" {
		t.Fatalf("unexpected log: %+v", logs)
	}
}

func TestWorkspaceConfinement(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "ok.txt"), "ok\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../outside.txt", "/etc/passwd", "escape/secret.txt"} {
		if _, err := r.Status(ctx, StatusOptions{Paths: []string{bad}}); err == nil {
			t.Fatalf("expected path %q to be rejected", bad)
		}
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New(sub); err == nil {
		t.Fatal("expected a subdirectory workspace to be rejected")
	}
	if _, err := New(t.TempDir()); err == nil {
		t.Fatal("expected a non-repository workspace to be rejected")
	}
}

func TestCommitStagedOnlyAndExplicitPaths(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a\n")
	writeFile(t, filepath.Join(root, "b.txt"), "b\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Staged-only commit must not pick up an unstaged sibling.
	writeFile(t, filepath.Join(root, "a.txt"), "a staged\n")
	writeFile(t, filepath.Join(root, "b.txt"), "b modified\n")
	testGit(t, root, "add", "a.txt")
	res, err := r.Commit(ctx, CommitOptions{Message: "stage a only"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Commit == "" || res.Subject != "stage a only" || res.Amended {
		t.Fatalf("unexpected commit result: %+v", res)
	}
	status, err := r.Status(ctx, StatusOptions{})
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
	writeFile(t, filepath.Join(root, "a.txt"), "a explicit\n")
	writeFile(t, filepath.Join(root, "b.txt"), "b explicit\n")
	testGit(t, root, "add", "a.txt", "b.txt")
	if _, err := r.Commit(ctx, CommitOptions{Message: "explicit a", Paths: []string{"a.txt"}}); err != nil {
		t.Fatal(err)
	}
	status, err = r.Status(ctx, StatusOptions{})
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
	testGit(t, root, "reset", "-q", "--", "b.txt")

	// Nothing staged is an explicit error rather than an empty commit.
	if _, err := r.Commit(ctx, CommitOptions{Message: "nothing"}); err == nil {
		t.Fatal("expected no staged changes error")
	}
}

func TestCommitAmendGuardrails(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Amending an unpublished HEAD is allowed.
	writeFile(t, filepath.Join(root, "a.txt"), "a amended\n")
	testGit(t, root, "add", "a.txt")
	res, err := r.Commit(ctx, CommitOptions{Message: "amended", Amend: true})
	if err != nil || !res.Amended {
		t.Fatalf("unpushed amend failed: %+v %v", res, err)
	}
	if count := testGit(t, root, "rev-list", "--count", "HEAD"); count != "1" {
		t.Fatalf("expected one commit after amend, got %s", count)
	}

	// Publishing HEAD makes amend unsafe.
	bare := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, bare, "init", "-q", "--bare", "-b", "main")
	testGit(t, root, "remote", "add", "origin", bare)
	testGit(t, root, "push", "-q", "-u", "origin", "main")
	writeFile(t, filepath.Join(root, "a.txt"), "a published change\n")
	testGit(t, root, "add", "a.txt")
	if _, err := r.Commit(ctx, CommitOptions{Message: "rewrite published", Amend: true}); !errors.Is(err, ErrAmendPublished) {
		t.Fatalf("expected ErrAmendPublished, got %v", err)
	}
}

func TestBranchOperations(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	list, err := r.Branch(ctx, BranchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Branches) != 1 || list.Branches[0].Name != "main" || !list.Branches[0].Current {
		t.Fatalf("unexpected initial branches: %+v", list.Branches)
	}
	if _, err := r.Branch(ctx, BranchOptions{Action: "create", Name: "feature"}); err != nil {
		t.Fatal(err)
	}
	list, err = r.Branch(ctx, BranchOptions{Action: "list"})
	if err != nil || len(list.Branches) != 2 {
		t.Fatalf("expected feature branch: %+v %v", list, err)
	}
	if _, err := r.Branch(ctx, BranchOptions{Action: "delete", Name: "feature"}); err != nil {
		t.Fatal(err)
	}
	list, err = r.Branch(ctx, BranchOptions{Action: "list"})
	if err != nil || len(list.Branches) != 1 {
		t.Fatalf("expected feature deletion: %+v %v", list, err)
	}
	if _, err := r.Branch(ctx, BranchOptions{Action: "delete", Name: "main"}); err == nil {
		t.Fatal("expected deleting the current branch to fail")
	}
	if _, err := r.Branch(ctx, BranchOptions{Action: "create", Name: "bad name"}); err == nil {
		t.Fatal("expected invalid branch name to fail")
	}
	if _, err := r.Branch(ctx, BranchOptions{Action: "delete", Name: "feature", Force: true}); err == nil {
		t.Fatal("expected forced branch operation to be rejected")
	}
}

func TestPushForceGuard(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := r.Push(ctx, PushOptions{Force: true}); !errors.Is(err, ErrForcePush) {
		t.Fatalf("expected ErrForcePush, got %v", err)
	}
	if _, err := r.Push(ctx, PushOptions{Refspecs: []string{"+main:main"}}); !errors.Is(err, ErrForcePush) {
		t.Fatalf("expected force refspec rejection, got %v", err)
	}
	if _, err := r.Push(ctx, PushOptions{Refspecs: []string{":main"}}); !errors.Is(err, ErrForcePush) {
		t.Fatalf("expected remote deletion refspec rejection, got %v", err)
	}
}

func TestCommitIncludeUntrackedStagesAll(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	writeFile(t, filepath.Join(root, "a.txt"), "a updated\n")
	writeFile(t, filepath.Join(root, "arch_answer.json"), "{\"answer\": 42}\n")

	res, err := r.Commit(ctx, CommitOptions{
		Message:          "commit tracked and untracked",
		IncludeUntracked: true,
	})
	if err != nil {
		t.Fatalf("Commit with IncludeUntracked failed: %v", err)
	}
	if res.Commit == "" {
		t.Fatalf("expected non-empty commit hash, got %+v", res)
	}
	if porcelain := testGit(t, root, "status", "--porcelain"); porcelain != "" {
		t.Fatalf("expected clean working tree, got git status --porcelain:\n%s", porcelain)
	}
}

func TestCommitDotPathStagesUntracked(t *testing.T) {
	root := newTestRepo(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a\n")
	testGit(t, root, "add", ".")
	testGit(t, root, "commit", "-q", "-m", "init")
	r, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	writeFile(t, filepath.Join(root, "a.txt"), "a updated\n")
	writeFile(t, filepath.Join(root, "arch_answer.json"), "{\"answer\": 42}\n")

	res, err := r.Commit(ctx, CommitOptions{
		Message: "commit dot path with untracked",
		Paths:   []string{"."},
	})
	if err != nil {
		t.Fatalf("Commit with Paths: [\".\"] failed: %v", err)
	}
	if res.Commit == "" {
		t.Fatalf("expected non-empty commit hash, got %+v", res)
	}
	if porcelain := testGit(t, root, "status", "--porcelain"); porcelain != "" {
		t.Fatalf("expected clean working tree, got git status --porcelain:\n%s", porcelain)
	}
}
