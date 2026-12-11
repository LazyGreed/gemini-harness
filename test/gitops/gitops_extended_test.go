package gitops_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gitops"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestDiffStatOnlyAndCommitRanges(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "one\ntwo\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "first commit")

	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "one\ntwo\nthree\n")
	testutil.WriteFile(t, filepath.Join(root, "b.txt"), "beta\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "second commit")

	// Modify working tree to verify stat-only omits patch hunks.
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "one\ntwo\nthree\nfour\n")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	statDiff, err := r.Diff(ctx, gitops.DiffOptions{Stat: true})
	if err != nil {
		t.Fatalf("Diff(Stat: true): %v", err)
	}
	if !strings.Contains(statDiff.Text, "a.txt") || !strings.Contains(statDiff.Text, "|") {
		t.Fatalf("expected stat summary in diff text, got %q", statDiff.Text)
	}
	if strings.Contains(statDiff.Text, "@@") || strings.Contains(statDiff.Text, "+four") {
		t.Fatalf("expected stat-only diff without patch hunks, got %q", statDiff.Text)
	}

	// Commit range A..B in Diff.
	rangeDiff, err := r.Diff(ctx, gitops.DiffOptions{Ref: "HEAD~1..HEAD"})
	if err != nil {
		t.Fatalf("Diff(HEAD~1..HEAD): %v", err)
	}
	if !strings.Contains(rangeDiff.Text, "+three") || !strings.Contains(rangeDiff.Text, "+beta") {
		t.Fatalf("expected commit range diff content, got %q", rangeDiff.Text)
	}
	if len(rangeDiff.Files) != 2 {
		t.Fatalf("expected 2 changed files in range, got %+v", rangeDiff.Files)
	}

	// Three-dot merge-base range A...B on a branch.
	testutil.Git(t, root, "checkout", "-q", "--", "a.txt")
	testutil.Git(t, root, "checkout", "-q", "-b", "feature")
	testutil.WriteFile(t, filepath.Join(root, "c.txt"), "gamma\n")
	testutil.Git(t, root, "add", "c.txt")
	testutil.Git(t, root, "commit", "-q", "-m", "feature commit")

	threeDot, err := r.Diff(ctx, gitops.DiffOptions{Ref: "main...feature", Stat: true})
	if err != nil {
		t.Fatalf("Diff(main...feature): %v", err)
	}
	if !strings.Contains(threeDot.Text, "c.txt") || strings.Contains(threeDot.Text, "@@") {
		t.Fatalf("unexpected three-dot stat diff: %q", threeDot.Text)
	}

	// Invalid ranges must be rejected.
	for _, bad := range []string{"..", "...", "HEAD~1..nonexistent", "-n..HEAD", "HEAD~1..HEAD..HEAD"} {
		if _, err := r.Diff(ctx, gitops.DiffOptions{Ref: bad}); err == nil {
			t.Fatalf("expected invalid diff range %q to fail", bad)
		}
	}
}

func TestLogRangesFiltersAndStat(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "v1\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "feat: alpha")

	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "v2\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "--author=Alice <alice@example.com>", "-m", "fix: beta issue")

	testutil.WriteFile(t, filepath.Join(root, "b.txt"), "v3\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "--author=Bob <bob@example.com>", "-m", "docs: gamma")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	rangeLog, err := r.Log(ctx, gitops.LogOptions{Ref: "HEAD~2..HEAD"})
	if err != nil {
		t.Fatalf("Log(HEAD~2..HEAD): %v", err)
	}
	if len(rangeLog.Entries) != 2 {
		t.Fatalf("expected 2 entries in HEAD~2..HEAD, got %+v", rangeLog.Entries)
	}

	grepLog, err := r.Log(ctx, gitops.LogOptions{Grep: "beta"})
	if err != nil {
		t.Fatalf("Log(Grep): %v", err)
	}
	if len(grepLog.Entries) != 1 || grepLog.Entries[0].Subject != "fix: beta issue" {
		t.Fatalf("unexpected grep log: %+v", grepLog.Entries)
	}

	authorLog, err := r.Log(ctx, gitops.LogOptions{Author: "Alice"})
	if err != nil {
		t.Fatalf("Log(Author): %v", err)
	}
	if len(authorLog.Entries) != 1 || authorLog.Entries[0].Author != "Alice" {
		t.Fatalf("unexpected author log: %+v", authorLog.Entries)
	}

	statLog, err := r.Log(ctx, gitops.LogOptions{MaxCount: 2, Stat: true, Since: "2000-01-01", Until: "2035-01-01"})
	if err != nil {
		t.Fatalf("Log(Stat): %v", err)
	}
	if len(statLog.Entries) != 2 {
		t.Fatalf("expected 2 stat log entries, got %+v", statLog.Entries)
	}
	if !strings.Contains(statLog.Entries[0].Stat, "b.txt") || !strings.Contains(statLog.Entries[1].Stat, "a.txt") {
		t.Fatalf("expected per-commit stat output, got %+v", statLog.Entries)
	}
}

func TestShowAndBlame(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "file.txt"), "line1\nline2\nline3\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "--author=Alice <alice@example.com>", "-m", "initial file")

	testutil.WriteFile(t, filepath.Join(root, "file.txt"), "line1\nline2 updated\nline3\n")
	testutil.WriteFile(t, filepath.Join(root, "other.txt"), "other\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "--author=Bob <bob@example.com>", "-m", "update line2")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	showStat, err := r.Show(ctx, gitops.ShowOptions{Ref: "HEAD", Stat: true, Paths: []string{"file.txt"}})
	if err != nil {
		t.Fatalf("Show(Stat): %v", err)
	}
	if showStat.Subject != "update line2" || showStat.Author != "Bob" {
		t.Fatalf("unexpected show metadata: %+v", showStat)
	}
	if !strings.Contains(showStat.Text, "file.txt") || strings.Contains(showStat.Text, "other.txt") || strings.Contains(showStat.Text, "@@") {
		t.Fatalf("unexpected show stat text: %q", showStat.Text)
	}
	if len(showStat.Files) != 1 || showStat.Files[0].Path != "file.txt" {
		t.Fatalf("unexpected show files: %+v", showStat.Files)
	}

	blameRange, err := r.Blame(ctx, gitops.BlameOptions{Path: "file.txt", StartLine: 1, EndLine: 2})
	if err != nil {
		t.Fatalf("Blame(1..2): %v", err)
	}
	if len(blameRange.Lines) != 2 {
		t.Fatalf("expected 2 blame lines, got %+v", blameRange.Lines)
	}
	if blameRange.Lines[0].Author != "Alice" || blameRange.Lines[0].Content != "line1" {
		t.Fatalf("unexpected line 1 blame: %+v", blameRange.Lines[0])
	}
	if blameRange.Lines[1].Author != "Bob" || blameRange.Lines[1].Content != "line2 updated" {
		t.Fatalf("unexpected line 2 blame: %+v", blameRange.Lines[1])
	}

	blamePrev, err := r.Blame(ctx, gitops.BlameOptions{Path: "file.txt", StartLine: 2, EndLine: 2, Ref: "HEAD~1"})
	if err != nil {
		t.Fatalf("Blame(HEAD~1): %v", err)
	}
	if len(blamePrev.Lines) != 1 || blamePrev.Lines[0].Author != "Alice" || blamePrev.Lines[0].Content != "line2" {
		t.Fatalf("unexpected HEAD~1 blame: %+v", blamePrev.Lines)
	}

	if _, err := r.Blame(ctx, gitops.BlameOptions{Path: "../outside.txt"}); err == nil {
		t.Fatal("expected outside path to be rejected by Blame")
	}
	if _, err := r.Blame(ctx, gitops.BlameOptions{Path: "file.txt", StartLine: 5, EndLine: 2}); err == nil {
		t.Fatal("expected inverted line range to be rejected by Blame")
	}
}

func TestBranchListIncludeRemote(t *testing.T) {
	root := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(root, "a.txt"), "a\n")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "-q", "-m", "init")

	bare := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, bare, "init", "-q", "--bare", "-b", "main")
	testutil.Git(t, root, "remote", "add", "origin", bare)
	testutil.Git(t, root, "push", "-q", "-u", "origin", "main")

	r, err := gitops.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	localOnly, err := r.Branch(ctx, gitops.BranchOptions{Action: "list"})
	if err != nil {
		t.Fatalf("Branch(local): %v", err)
	}
	for _, b := range localOnly.Branches {
		if b.Remote || strings.HasPrefix(b.Name, "origin/") {
			t.Fatalf("unexpected remote branch when IncludeRemote=false: %+v", localOnly.Branches)
		}
	}

	withRemote, err := r.Branch(ctx, gitops.BranchOptions{Action: "list", IncludeRemote: true})
	if err != nil {
		t.Fatalf("Branch(IncludeRemote): %v", err)
	}
	foundRemote := false
	for _, b := range withRemote.Branches {
		if b.Name == "origin/main" && b.Remote {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Fatalf("expected origin/main with Remote=true, got %+v", withRemote.Branches)
	}
}
