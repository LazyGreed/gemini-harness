package testutil_test

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestFileAndSyncHelpers(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "hello.txt")

	var ready atomic.Bool
	go func() {
		testutil.WriteFile(t, target, "world")
		ready.Store(true)
	}()

	testutil.WaitUntil(t, 2*time.Second, "ready flag", ready.Load)
	testutil.WaitForFile(t, target, 2*time.Second)

	if got := testutil.ReadFile(t, target); got != "world" {
		t.Fatalf("ReadFile = %q, want world", got)
	}

	ch := make(chan int, 1)
	ch <- 42
	if got := testutil.WaitForChan(t, ch, time.Second, "value 42"); got != 42 {
		t.Fatalf("WaitForChan = %d, want 42", got)
	}

	gotVal := testutil.WaitUntilValue(t, time.Second, "ready value", func() (string, bool) {
		return "done", ready.Load()
	})
	if gotVal != "done" {
		t.Fatalf("WaitUntilValue = %q, want done", gotVal)
	}

	testutil.AssertNever(t, 30*time.Millisecond, "never false", func() bool {
		return false
	})
}

func TestGitRepoHelpers(t *testing.T) {
	repo := testutil.InitGitRepo(t, "")
	testutil.WriteFile(t, filepath.Join(repo, "README.md"), "hello\n")
	sha := testutil.CommitAll(t, repo, "initial commit")
	if len(sha) < 40 {
		t.Fatalf("expected commit sha, got %q", sha)
	}
	branch := testutil.Git(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	if branch != "main" {
		t.Fatalf("branch = %q, want main", branch)
	}
}
