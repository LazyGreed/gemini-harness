package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const projectTestURL = "https://github.com/LazyGreed/gemini-harness"

func projectGitShim(t *testing.T, source, extra string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
for arg do
    if [ "$arg" = clone ]; then
        printf 'clone\n' >> %q
        break
    fi
    if [ "$arg" = -C ]; then
        exec %q "$@"
    fi
done
case " $* " in
    *" -c http.followRedirects=false "*" --no-recurse-submodules "*" -- https://github.com/LazyGreed/gemini-harness.git checkout ") ;;
    *) exit 99 ;;
esac
[ "$GIT_ALLOW_PROTOCOL" = https ] && [ "$GIT_DIR" = /dev/null ] && [ "$HOME" = /dev/null ] || exit 98
[ -z "${HTTPS_PROXY-}${GIT_CONFIG_COUNT-}${GIT_EXEC_PATH-}${GIT_SSL_NO_VERIFY-}${GIT_CONFIG_PARAMETERS-}${PROJECT_SECRET-}" ] || exit 97
[ "$(stat -c '%%a' .)" = 700 ] || exit 96
case "$PWD" in */.harness/state/workflow-go-v1/clone-*) ;; *) exit 95 ;; esac
%s
GIT_ALLOW_PROTOCOL=file %q clone --quiet --no-local --template= -- %q checkout
unset GIT_DIR
%q -C checkout config remote.origin.url %q
`, calls, git, extra, git, source, git, projectTestURL+".git")
	shim := filepath.Join(bin, "git")
	writeFile(t, shim, script)
	if err := os.Chmod(shim, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

func assertProjectImportClean(t *testing.T, m *Manager) {
	t.Helper()
	if count := call(t, m, "project_manage", nil)["count"]; count != float64(0) {
		t.Fatalf("unexpected project count %v", count)
	}
	staged, err := filepath.Glob(filepath.Join(m.root, m.dir, "clone-*"))
	if err != nil || len(staged) != 0 {
		t.Fatalf("staged clone remains: %v, %v", staged, err)
	}
}

func TestProjectImportCloneAndReuse(t *testing.T) {
	root, source, _ := fixture(t)
	calls := projectGitShim(t, source, "")
	for _, name := range []string{"HTTPS_PROXY", "GIT_CONFIG_COUNT", "GIT_EXEC_PATH", "GIT_SSL_NO_VERIFY", "GIT_CONFIG_PARAMETERS", "PROJECT_SECRET"} {
		t.Setenv(name, "forbidden")
	}
	m := start(t, root, nil)
	args := record{"action": "upsert", "repo_url": projectTestURL}
	p := getRow(call(t, m, "project_manage", args), "project")
	id := p["project_id"]
	if p["root_path"] != "gemini-harness" || p["name"] != "gemini-harness" || p["repo_url"] != projectTestURL+".git" {
		t.Fatalf("wrong project defaults: %v", p)
	}
	checkout := filepath.Join(root, "gemini-harness")
	if body, err := os.ReadFile(filepath.Join(checkout, "seed")); err != nil || string(body) != "seed\n" {
		t.Fatalf("working checkout missing seed: %q, %v", body, err)
	}
	writeFile(t, filepath.Join(checkout, "seed"), "local edit\n")
	updated := getRow(call(t, m, "project_manage", record{"action": "upsert", "repo_url": projectTestURL + ".git", "name": "Harness", "description": "Local notes"}), "project")
	if updated["project_id"] != id || updated["name"] != "Harness" || updated["description"] != "Local notes" {
		t.Fatalf("wrong project update: %v", updated)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, nil)
	repeat := getRow(call(t, m, "project_manage", args), "project")
	got := getRow(call(t, m, "project_manage", record{"action": "get", "project_id": id}), "project")
	listed := call(t, m, "project_manage", nil)["projects"].([]any)
	if repeat["project_id"] != id || repeat["name"] != "Harness" || repeat["description"] != "Local notes" || got["project_id"] != id || len(listed) != 1 || listed[0].(map[string]any)["project_id"] != id {
		t.Fatalf("project changed across restart: repeat %v, get %v, list %v", repeat, got, listed)
	}
	if body, err := os.ReadFile(filepath.Join(checkout, "seed")); err != nil || string(body) != "local edit\n" {
		t.Fatalf("working copy edit lost: %q, %v", body, err)
	}
	rejected(t, m, "project_manage", record{"action": "upsert", "repo_url": "https://github.com/another/gemini-harness"}, "registered GitHub repository")
	if body, err := os.ReadFile(calls); err != nil || string(body) != "clone\n" {
		t.Fatalf("expected one clone, got %q, %v", body, err)
	}
	local := getRow(call(t, m, "project_manage", record{"action": "upsert", "root_path": "p", "name": "Existing directory"}), "project")
	if local["project_id"] == id || local["root_path"] != "p" || local["name"] != "Existing directory" {
		t.Fatalf("wrong local project: %v", local)
	}
}

func TestProjectImportRejectsUnsafeURLsAndCollisions(t *testing.T) {
	root, source, _ := fixture(t)
	calls := projectGitShim(t, source, "exit 99")
	m := start(t, root, nil)
	for _, url := range []string{
		"", "http://github.com/Owner/repo", "https://github.com.evil.test/Owner/repo", "https://github.com@evil.test/Owner/repo",
		"https://user:secret@github.com/Owner/repo", "https://github.com:443/Owner/repo", "https://github.com/Owner/%72epo",
		"https://github.com/Owner/repo?x=1", "https://github.com/Owner/repo#main", "https://github.com/Owner/repo/tree/main",
		"https://github.com/../repo", "https://github.com/Owner/..", "https://github.com/Owner/.harness", "https://github.com/Owner/.git",
		"https://github.com/Owner/repo/", "https://github.com/Owner/repo\n", "git@github.com:Owner/repo", "/tmp/repo",
	} {
		rejected(t, m, "project_manage", record{"action": "upsert", "repo_url": url}, "repo_url")
	}
	rejected(t, m, "project_manage", record{"action": "upsert", "repo_url": projectTestURL, "root_path": "p"}, "mutually exclusive")
	args := record{"action": "upsert", "repo_url": projectTestURL}
	dest := filepath.Join(root, "gemini-harness")
	writeFile(t, dest, "collision")
	rejected(t, m, "project_manage", args, "already exists")
	if body, err := os.ReadFile(dest); err != nil || string(body) != "collision" {
		t.Fatalf("collision contents changed: %q, %v", body, err)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, dest); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", args, "already exists")
	if link, err := os.Readlink(dest); err != nil || link != source {
		t.Fatalf("symlink changed: %q, %v", link, err)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "project_manage", args, "already exists")
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, dest); err != nil {
		t.Fatal(err)
	}
	command(t, dest, "config", "remote.origin.url", "https://github.com/another/gemini-harness.git")
	command(t, dest, "config", "url."+projectTestURL+".git.insteadOf", "https://github.com/another/gemini-harness.git")
	rejected(t, m, "project_manage", args, "matching GitHub origin")
	command(t, dest, "config", "remote.origin.url", projectTestURL)
	command(t, dest, "config", "--add", "remote.origin.url", projectTestURL)
	rejected(t, m, "project_manage", args, "matching GitHub origin")
	command(t, dest, "config", "--replace-all", "remote.origin.url", projectTestURL)
	writeFile(t, filepath.Join(dest, ".git", "shallow"), command(t, dest, "rev-parse", "HEAD")+"\n")
	rejected(t, m, "project_manage", args, "safe full checkout")
	if err := os.Remove(filepath.Join(dest, ".git", "shallow")); err != nil {
		t.Fatal(err)
	}
	assertProjectImportClean(t, m)
	if p := getRow(call(t, m, "project_manage", args), "project"); p["root_path"] != "gemini-harness" {
		t.Fatalf("matching pre-existing checkout was not adopted: %v", p)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-existing paths or unsafe URLs should never invoke Git clone: %v", err)
	}
}

func TestProjectImportFailedClone(t *testing.T) {
	root, source, _ := fixture(t)
	projectGitShim(t, source, `mkdir checkout; printf 'private Git output\n' >&2; exit 128`)
	m := start(t, root, nil)
	_, err := m.Call(context.Background(), "project_manage", record{"action": "upsert", "repo_url": projectTestURL})
	if err == nil || !strings.Contains(err.Error(), "exists, is public, and is reachable") || strings.Contains(err.Error(), "private Git output") {
		t.Fatalf("unexpected clone failure: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "gemini-harness")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed clone left a destination: %v", err)
	}
	assertProjectImportClean(t, m)
}

func TestProjectImportChecksCapacityAndEnrollsBeforePublication(t *testing.T) {
	root, source, _ := fixture(t)
	projectGitShim(t, source, "")
	m := start(t, root, nil)
	dest := filepath.Join(root, "gemini-harness")
	args := record{"action": "upsert", "repo_url": projectTestURL}
	calls := 0
	m.SetProjectMetadataEnroller(func(_ context.Context, slug, stagedCheckout string) error {
		calls++
		if slug != "gemini-harness" {
			t.Errorf("unexpected slug %q", slug)
		}
		if _, err := os.Stat(filepath.Join(root, stagedCheckout, ".git", "HEAD")); err != nil {
			t.Errorf("staged checkout unavailable during enrollment: %v", err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("checkout already visible during enrollment: %v", err)
		}
		if calls == 1 {
			return errors.New("inventory write failed")
		}
		return nil
	})
	m.mu.Lock()
	m.evidenceReserved = maxState
	m.mu.Unlock()
	rejected(t, m, "project_manage", args, "state capacity")
	if calls != 0 {
		t.Fatalf("capacity rejection called enrollment %d times", calls)
	}
	assertProjectImportClean(t, m)
	m.mu.Lock()
	m.evidenceReserved = 0
	m.mu.Unlock()
	rejected(t, m, "project_manage", args, "inventory write failed")
	assertProjectImportClean(t, m)
	call(t, m, "project_manage", args)
	if calls != 2 {
		t.Fatalf("wanted two enrollment attempts, got %d", calls)
	}
	if _, err := os.Stat(filepath.Join(dest, ".git", "HEAD")); err != nil {
		t.Fatalf("successful enrollment did not publish the checkout: %v", err)
	}
}

func TestProjectImportRetryAfterStateWriteFailure(t *testing.T) {
	root, source, _ := fixture(t)
	calls := projectGitShim(t, source, "")
	m, err := New(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	statePath := filepath.Join(root, m.dir, "state.json")
	if err := os.Symlink("missing-state-file", statePath); err != nil {
		t.Fatal(err)
	}
	args := record{"action": "upsert", "repo_url": projectTestURL}
	rejected(t, m, "project_manage", args, "persist workflow state")
	if err := m.Close(); err == nil {
		t.Fatal("manager did not report its persistence failure")
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	m = start(t, root, nil)
	assertProjectImportClean(t, m)
	call(t, m, "project_manage", args)
	if body, err := os.ReadFile(calls); err != nil || string(body) != "clone\n" {
		t.Fatalf("retry should reuse the published checkout, got %q, %v", body, err)
	}
}

func TestProjectImportInFlight(t *testing.T) {
	for _, mode := range []string{"collision", "caller cancellation", "manager stop"} {
		t.Run(mode, func(t *testing.T) {
			root, source, _ := fixture(t)
			signals := t.TempDir()
			ready, release := filepath.Join(signals, "ready"), filepath.Join(signals, "release")
			projectGitShim(t, source, fmt.Sprintf(`sleep 30 &
child=$!
trap 'kill "$child" 2>/dev/null || true; wait "$child" || true' EXIT
printf '%%s %%s\n' "$$" "$child" > %q
while [ ! -e %q ]; do sleep 0.02; done`, ready, release))
			m := start(t, root, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			args := record{"action": "upsert", "repo_url": projectTestURL}
			done := make(chan error, 1)
			go func() {
				_, err := m.Call(ctx, "project_manage", args)
				done <- err
			}()
			var pids []string
			for len(pids) < 2 && ctx.Err() == nil {
				select {
				case err := <-done:
					t.Fatalf("clone finished before reaching the blocking Git fixture: %v", err)
				default:
				}
				body, _ := os.ReadFile(ready)
				pids = strings.Fields(string(body))
				time.Sleep(10 * time.Millisecond)
			}
			if len(pids) != 2 {
				t.Fatal("clone did not reach the blocking Git fixture")
			}
			if _, err := m.Call(ctx, "project_manage", nil); err != nil {
				t.Fatalf("list was blocked by the running clone: %v", err)
			}
			if _, err := m.Call(ctx, "project_manage", args); err == nil || !strings.Contains(err.Error(), "another project clone") {
				t.Fatalf("running clone did not reserve the import slot: %v", err)
			}
			dest := filepath.Join(root, "gemini-harness")
			switch mode {
			case "collision":
				if err := os.Mkdir(dest, 0700); err != nil {
					t.Fatal(err)
				}
				writeFile(t, release, "continue")
			case "caller cancellation":
				cancel()
			case "manager stop":
				stopDone := make(chan struct{})
				go func() { m.Stop(); close(stopDone) }()
				select {
				case <-stopDone:
				case <-ctx.Done():
					t.Fatal("manager stop waited for the caller deadline")
				}
			}
			var result error
			select {
			case result = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("project call did not finish")
			}
			switch mode {
			case "collision":
				if result == nil || !strings.Contains(result.Error(), "appeared during clone") {
					t.Fatalf("racing destination was not rejected: %v", result)
				}
				entries, err := os.ReadDir(dest)
				if err != nil || len(entries) != 0 {
					t.Fatalf("racing empty directory was replaced: %v, %v", entries, err)
				}
			case "caller cancellation", "manager stop":
				want := context.Canceled
				if mode == "manager stop" {
					want = errManagerStopped
				}
				if !errors.Is(result, want) {
					t.Fatalf("wanted %v, got %v", want, result)
				}
				if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("cancellation left a destination: %v", err)
				}
				for _, pid := range pids {
					limit := time.Now().Add(time.Second)
					for {
						status, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
						if errors.Is(err, os.ErrNotExist) || strings.Contains(string(status), ") Z ") {
							break
						}
						if time.Now().After(limit) {
							t.Fatalf("Git process %s survived cancellation", pid)
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
			}
			assertProjectImportClean(t, m)
		})
	}
}

func TestProjectRefreshFastForwardAndGuards(t *testing.T) {
	root, source, _ := fixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
set -eu
for arg do
    if [ "$arg" = clone ]; then
        GIT_ALLOW_PROTOCOL=file %q clone --quiet --no-local --template= -- %q checkout
        unset GIT_DIR
        %q -C checkout config remote.origin.url %q
        exit 0
    fi
    if [ "$arg" = fetch ]; then
        repo=""
        branch=""
        prev=""
        for a do
            if [ "$prev" = -C ]; then repo="$a"; fi
            prev="$a"
            branch="$a"
        done
        exec env GIT_ALLOW_PROTOCOL=file %q -C "$repo" fetch --quiet --no-tags --no-recurse-submodules -- %q "$branch"
    fi
done
exec %q "$@"
`, realGit, source, realGit, projectTestURL+".git", realGit, source, realGit)
	shim := filepath.Join(bin, "git")
	writeFile(t, shim, script)
	if err := os.Chmod(shim, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	m := start(t, root, nil)
	p := getRow(call(t, m, "project_manage", record{"action": "upsert", "repo_url": projectTestURL}), "project")
	id := p["project_id"].(string)
	checkout := filepath.Join(root, "gemini-harness")

	// Already up-to-date refresh reports updated=false.
	same := call(t, m, "project_manage", record{"action": "refresh", "project_id": id})
	if same["updated"] != false || same["previous_commit"] != same["commit"] {
		t.Fatalf("expected no-op refresh, got %v", same)
	}

	// Advance upstream and refresh fast-forwards cleanly.
	writeFile(t, filepath.Join(source, "seed"), "upstream v2\n")
	command(t, source, "add", "seed")
	command(t, source, "commit", "-m", "upstream v2")
	upstreamHead := command(t, source, "rev-parse", "HEAD")

	refreshed := call(t, m, "project_manage", record{"action": "refresh", "project_id": id})
	if refreshed["updated"] != true || refreshed["commit"] != upstreamHead {
		t.Fatalf("expected fast-forward to %s, got %v", upstreamHead, refreshed)
	}
	if body, err := os.ReadFile(filepath.Join(checkout, "seed")); err != nil || string(body) != "upstream v2\n" {
		t.Fatalf("refreshed checkout missing upstream v2: %q, %v", body, err)
	}

	// Dirty tracked file blocks refresh.
	writeFile(t, filepath.Join(checkout, "seed"), "dirty local\n")
	rejected(t, m, "project_manage", record{"action": "refresh", "project_id": id}, "uncommitted local changes")
	writeFile(t, filepath.Join(checkout, "seed"), "upstream v2\n")

	// Local non-GitHub project cannot be refreshed.
	local := getRow(call(t, m, "project_manage", record{"action": "upsert", "root_path": "p", "name": "Local"}), "project")
	rejected(t, m, "project_manage", record{"action": "refresh", "project_id": local["project_id"]}, "repo_url")
}
