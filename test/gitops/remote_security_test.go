package gitops_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gitops"
)

func initSecurityTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial")
	return dir
}

func TestNormalizeRemoteRejectsURLsAndPaths(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", "origin"},
		{"  ", "origin"},
		{"origin", "origin"},
		{"upstream", "upstream"},
		{"my-remote_1", "my-remote_1"},
	}
	for _, tc := range valid {
		got, err := gitops.NormalizeRemote(tc.in)
		if err != nil {
			t.Fatalf("NormalizeRemote(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeRemote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"file:///tmp/repo",
		"http://example.com/repo.git",
		"https://github.com/org/repo.git",
		"ssh://git@github.com/org/repo.git",
		"git@github.com:org/repo.git",
		"ext::sh -c id",
		"fd::3",
		"/tmp/repo",
		"./repo",
		"../repo",
		"origin..bad",
		"-oProxyCommand=id",
		"origin foo",
		"origin\nbar",
	}
	for _, raw := range invalid {
		if _, err := gitops.NormalizeRemote(raw); err == nil {
			t.Fatalf("NormalizeRemote(%q) expected error, got nil", raw)
		}
	}
}

func TestValidateRemoteURL(t *testing.T) {
	ctx := context.Background()

	allowed := []string{
		"https://github.com/org/repo.git",
		"ssh://git@github.com:22/org/repo.git",
		"git@github.com:org/repo.git",
	}
	for _, raw := range allowed {
		if err := gitops.ValidateRemoteURL(ctx, raw); err != nil {
			t.Fatalf("ValidateRemoteURL(%q) unexpected error: %v", raw, err)
		}
	}

	disallowed := []string{
		"",
		"file:///tmp/repo",
		"http://github.com/org/repo.git",
		"git://github.com/org/repo.git",
		"ftp://example.com/repo.git",
		"ext::sh -c id",
		"fd::3",
		"/tmp/local-repo",
		"./local-repo",
		"../local-repo",
		"https://169.254.169.254/latest/meta-data",
		"https://metadata.google.internal/repo.git",
		"https://127.0.0.1:8765/mcp",
		"ssh://git@169.254.169.254/repo.git",
		"ssh://git@127.0.0.1:8765/repo.git",
		"git@169.254.169.254:org/repo.git",
		"git@metadata.google.internal:org/repo.git",
	}
	for _, raw := range disallowed {
		err := gitops.ValidateRemoteURL(ctx, raw)
		if !errors.Is(err, gitops.ErrDisallowedRemote) {
			t.Fatalf("ValidateRemoteURL(%q) = %v, want ErrDisallowedRemote", raw, err)
		}
	}
}

func TestFetchPullPushRejectArbitraryAndDisallowedRemotes(t *testing.T) {
	upstream := initSecurityTestRepo(t)
	work := initSecurityTestRepo(t)

	repo, err := gitops.New(work)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Inline file:// URL must be rejected without touching FETCH_HEAD.
	if _, err := repo.Fetch(ctx, gitops.FetchOptions{Remote: "file://" + upstream}); !errors.Is(err, gitops.ErrDisallowedRemote) {
		t.Fatalf("Fetch(file://) = %v, want ErrDisallowedRemote", err)
	}
	if _, err := os.Stat(filepath.Join(work, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("FETCH_HEAD should not exist after rejected fetch, stat err=%v", err)
	}
	if _, err := repo.Pull(ctx, gitops.PullOptions{Remote: "file://" + upstream}); !errors.Is(err, gitops.ErrDisallowedRemote) {
		t.Fatalf("Pull(file://) = %v, want ErrDisallowedRemote", err)
	}
	if _, err := repo.Push(ctx, gitops.PushOptions{Remote: "file://" + upstream}); !errors.Is(err, gitops.ErrDisallowedRemote) {
		t.Fatalf("Push(file://) = %v, want ErrDisallowedRemote", err)
	}

	// Unconfigured remote name must be rejected.
	if _, err := repo.Fetch(ctx, gitops.FetchOptions{Remote: "unconfigured"}); !errors.Is(err, gitops.ErrDisallowedRemote) {
		t.Fatalf("Fetch(unconfigured) = %v, want ErrDisallowedRemote", err)
	}

	// Configured remotes with disallowed protocols or SSRF hosts must be rejected.
	addRemote := func(name, remoteURL string) {
		t.Helper()
		cmd := exec.Command("git", "-C", work, "remote", "add", name, remoteURL)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git remote add %s failed: %v\n%s", name, err, out)
		}
	}
	addRemote("badfile", "file://"+upstream)
	addRemote("badhttp", "http://example.com/repo.git")
	addRemote("badmeta", "https://169.254.169.254/repo.git")
	addRemote("badpush", "https://github.com/org/repo.git")
	if out, err := exec.Command("git", "-C", work, "remote", "set-url", "--push", "badpush", "file://"+upstream).CombinedOutput(); err != nil {
		t.Fatalf("git remote set-url --push failed: %v\n%s", err, out)
	}

	for _, name := range []string{"badfile", "badhttp", "badmeta"} {
		if _, err := repo.Fetch(ctx, gitops.FetchOptions{Remote: name}); !errors.Is(err, gitops.ErrDisallowedRemote) {
			t.Fatalf("Fetch(%s) = %v, want ErrDisallowedRemote", name, err)
		}
		if _, err := repo.Pull(ctx, gitops.PullOptions{Remote: name}); !errors.Is(err, gitops.ErrDisallowedRemote) {
			t.Fatalf("Pull(%s) = %v, want ErrDisallowedRemote", name, err)
		}
		if _, err := repo.Push(ctx, gitops.PushOptions{Remote: name}); !errors.Is(err, gitops.ErrDisallowedRemote) {
			t.Fatalf("Push(%s) = %v, want ErrDisallowedRemote", name, err)
		}
	}

	// badpush has valid fetch URL but disallowed pushurl.
	if _, err := repo.Push(ctx, gitops.PushOptions{Remote: "badpush"}); !errors.Is(err, gitops.ErrDisallowedRemote) {
		t.Fatalf("Push(badpush) = %v, want ErrDisallowedRemote", err)
	}
}

func TestFetchEnforcesGitAllowProtocolOnInsteadOfRewrite(t *testing.T) {
	upstream := initSecurityTestRepo(t)
	work := initSecurityTestRepo(t)

	// Configure a remote with an allowed https:// URL, then rewrite it via insteadOf to file://.
	// GIT_ALLOW_PROTOCOL=https:ssh must cause git itself to reject the rewritten file:// transport.
	for _, args := range [][]string{
		{"remote", "add", "rewritten", "https://github.com/example/rewritten.git"},
		{"config", "--local", "url.file://" + upstream + ".insteadOf", "https://github.com/example/rewritten.git"},
	} {
		cmd := exec.Command("git", append([]string{"-C", work}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	repo, err := gitops.New(work)
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.Fetch(context.Background(), gitops.FetchOptions{Remote: "rewritten"})
	if err == nil {
		t.Fatal("expected Fetch to fail when insteadOf rewrites to file:// under GIT_ALLOW_PROTOCOL=https:ssh")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "protocol") && !strings.Contains(strings.ToLower(err.Error()), "transport") && !strings.Contains(strings.ToLower(err.Error()), "not allowed") {
		t.Fatalf("expected protocol/transport restriction error, got: %v", err)
	}
}
