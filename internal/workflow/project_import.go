package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"golang.org/x/sys/unix"
)

const projectCloneTimeout = 2 * time.Minute

var githubProjectURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?)/([A-Za-z0-9_.-]{1,100})$`)

type projectImportService struct {
	m *Manager
}

func githubProject(raw string) (canonical, slug string, err error) {
	parts := githubProjectURL.FindStringSubmatch(strings.TrimSuffix(raw, ".git"))
	if len(parts) == 0 {
		return "", "", errors.New("repo_url must be a public GitHub HTTPS repository URL such as https://github.com/OWNER/REPO")
	}
	switch strings.ToLower(parts[2]) {
	case ".", "..", ".git", ".harness", ".wt":
		return "", "", errors.New("repo_url uses a repository slug reserved in the workspace")
	}
	return parts[0] + ".git", parts[2], nil
}

// importRepo enters and returns with m.mu held, releasing it while Git clones
// and while staging files are removed. Stop waits for both before closing files.
func (pi projectImportService) importRepo(ctx context.Context, args map[string]any) (ProjectResult, error) {
	if args["root_path"] != nil {
		return ProjectResult{}, errors.New("repo_url and root_path are mutually exclusive")
	}
	url, slug, err := githubProject(argutil.Str(args, "repo_url", ""))
	if err != nil {
		return ProjectResult{}, err
	}
	id, err := pi.resolveImportID(argutil.Str(args, "project_id", ""), slug, url)
	if err != nil {
		return ProjectResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, projectCloneTimeout)
	defer cancel()
	stop := context.AfterFunc(pi.m.ctx, cancel)
	defer stop()

	wt := worktreeService{m: pi.m}
	if _, err := pi.m.store.files.Lstat(slug); err == nil {
		repo, err := wt.repo(ctx, slug)
		if err == nil {
			err = matchProjectOrigin(ctx, repo, url)
		}
		if stopErr := pi.status(ctx); stopErr != nil {
			return ProjectResult{}, stopErr
		}
		if err != nil {
			return ProjectResult{}, fmt.Errorf("project destination %q already exists. A safe full checkout with a matching GitHub origin is required", slug)
		}
		return pi.finish(ctx, id, slug, url, "", args)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ProjectResult{}, fmt.Errorf("cannot check project destination %q: %w", slug, err)
	}
	if p := pi.m.store.state.Projects[id]; p != nil && p.RepoURL == "" {
		return ProjectResult{}, fmt.Errorf("registered project directory %q is missing", slug)
	}
	if pi.m.importingProject {
		return ProjectResult{}, errors.New("another project clone is running; retry when it finishes")
	}
	if err := pi.status(ctx); err != nil {
		return ProjectResult{}, err
	}
	stage := filepath.Join(pi.m.store.dir, "clone-"+uid())
	if err := pi.m.store.noSymlinks(pi.m.store.dir); err != nil {
		return ProjectResult{}, err
	}
	if err := pi.m.store.files.Mkdir(stage, 0o700); err != nil {
		return ProjectResult{}, fmt.Errorf("prepare project clone: %w", err)
	}
	pi.m.importingProject = true
	pi.m.wg.Add(1)
	defer func() {
		pi.m.mu.Unlock()
		_ = pi.m.store.files.RemoveAll(stage)
		pi.m.mu.Lock()
		pi.m.importingProject = false
		pi.m.wg.Done()
	}()

	checkout := filepath.Join(stage, "checkout")
	pi.m.mu.Unlock()
	cloneErr := cloneProject(ctx, filepath.Join(pi.m.store.root, stage), url)
	if cloneErr == nil {
		repo, err := wt.primaryRepo(ctx, checkout)
		if err != nil || matchProjectOrigin(ctx, repo, url) != nil {
			cloneErr = errors.New("Git did not produce a safe full checkout with the requested origin")
		}
	}
	pi.m.mu.Lock()
	if err := pi.status(ctx); err != nil {
		return ProjectResult{}, err
	}
	if cloneErr != nil {
		return ProjectResult{}, cloneErr
	}
	if _, err := pi.resolveImportID(id, slug, url); err != nil {
		return ProjectResult{}, err
	}
	return pi.finish(ctx, id, slug, url, stage, args)
}

func (pi projectImportService) resolveImportID(id, slug, url string) (string, error) {
	resolved, err := (projectService{m: pi.m}).resolveID(id, slug)
	if err != nil {
		return "", err
	}
	if p := pi.m.store.state.Projects[resolved]; p != nil && p.RepoURL != "" && !strings.EqualFold(p.RepoURL, url) {
		return "", errors.New("repo_url disagrees with the project's registered GitHub repository")
	}
	return resolved, nil
}

func (pi projectImportService) finish(ctx context.Context, id, slug, url, stage string, args map[string]any) (ProjectResult, error) {
	p := &Project{ID: id, Root: slug, RepoURL: url, Name: slug}
	previous := pi.m.store.state.Projects[id]
	if previous != nil {
		p.Name, p.Description = previous.Name, previous.Description
		if previous.RepoURL != "" {
			p.RepoURL = previous.RepoURL
		}
	}
	if args["name"] != nil {
		p.Name = strings.TrimSpace(argutil.Str(args, "name", ""))
		if p.Name == "" {
			p.Name = slug
		}
	}
	if args["description"] != nil {
		p.Description = argutil.Str(args, "description", "")
	}
	next := pi.m.store.state
	var body []byte
	if previous == nil || *previous != *p {
		next.Projects = maps.Clone(next.Projects)
		next.Projects[id] = p
		var err error
		body, err = pi.m.store.encodeState(next, false)
		if err != nil {
			return ProjectResult{}, err
		}
	}
	if pi.m.projectMetadataEnroller != nil {
		var stagedCheckout string
		if stage != "" {
			stagedCheckout = filepath.Join(stage, "checkout")
		}
		if err := pi.m.projectMetadataEnroller(ctx, slug, stagedCheckout); err != nil {
			return ProjectResult{}, fmt.Errorf("reserve project Git metadata: %w", err)
		}
	}
	if err := pi.status(ctx); err != nil {
		return ProjectResult{}, err
	}
	if stage != "" {
		if err := pi.publish(ctx, stage, slug); err != nil {
			return ProjectResult{}, err
		}
	}
	if body != nil {
		if err := pi.m.store.writeState(body, pi.m.cancel); err != nil {
			return ProjectResult{}, err
		}
		pi.m.store.state = next
	}
	return ProjectResult{OK: true, Project: p}, nil
}

func (pi projectImportService) status(ctx context.Context) error {
	if pi.m.store.failure != nil {
		return pi.m.store.failure
	}
	if pi.m.stopped || pi.m.ctx.Err() != nil {
		return ErrManagerStopped
	}
	return ctx.Err()
}

func matchProjectOrigin(ctx context.Context, repo, url string) error {
	// Read the raw config value. Git remote get-url applies insteadOf rewrites.
	raw, err := git(ctx, "/", "config", "--file", filepath.Join(repo, ".git", "config"), "--no-includes", "--null", "--get-all", "remote.origin.url")
	if err != nil {
		return err
	}
	origin, _, err := githubProject(strings.TrimSuffix(raw, "\x00"))
	if err != nil || !strings.EqualFold(origin, url) {
		return errors.New("checkout origin does not match repo_url")
	}
	return nil
}

func runRemoteGit(ctx context.Context, dir, op, url, actionLabel string, extraEnv []string, gitArgs ...string) error {
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(workflowGitEnv("https"), extraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	// Leave remote output in the null device. It may include untrusted messages.
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &exit):
			return fmt.Errorf("%s %s failed (Git exit %d). Check that the repository exists, is public, and is reachable", op, url, exit.ExitCode())
		default:
			return fmt.Errorf("could not start Git for %s. Check that Git is installed and executable", actionLabel)
		}
	}
	return nil
}

func cloneProject(ctx context.Context, stage, url string) error {
	return runRemoteGit(ctx, stage, "clone", url, "project clone", []string{"GIT_DIR=/dev/null"},
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.sslVerify=true",
		"-c", "credential.helper=", "-c", "credential.interactive=false",
		"-c", "core.hooksPath=/dev/null", "-c", "core.attributesFile=/dev/null", "-c", "submodule.recurse=false",
		"clone", "--quiet", "--template=", "--no-local", "--no-recurse-submodules", "--reject-shallow", "--", url, "checkout",
	)
}

func (pi projectImportService) publish(ctx context.Context, stage, slug string) error {
	staging, err := pi.m.store.files.Open(stage)
	if err != nil {
		return fmt.Errorf("open project clone staging directory: %w", err)
	}
	defer staging.Close()
	root, err := pi.m.store.files.Open(".")
	if err != nil {
		return fmt.Errorf("open project destination directory: %w", err)
	}
	defer root.Close()
	if err := pi.status(ctx); err != nil {
		return err
	}
	err = unix.Renameat2(int(staging.Fd()), "checkout", int(root.Fd()), slug, unix.RENAME_NOREPLACE)
	if errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
		return fmt.Errorf("project destination %q appeared during clone", slug)
	}
	if err != nil {
		return fmt.Errorf("publish project checkout %q without overwriting: %w", slug, err)
	}
	if err := root.Sync(); err != nil {
		return fmt.Errorf("sync published project checkout %q: %w", slug, err)
	}
	return nil
}

// refresh enters and returns with m.mu held, releasing it while Git
// fetches from origin and fast-forwards the clean branch checkout.
func (pi projectImportService) refresh(ctx context.Context, id string) (ProjectRefreshResult, error) {
	if strings.TrimSpace(id) == "" {
		return ProjectRefreshResult{}, errors.New("project_id required for refresh")
	}
	p := pi.m.store.state.Projects[id]
	if p == nil {
		return ProjectRefreshResult{}, errors.New("unknown project")
	}
	if p.RepoURL == "" {
		return ProjectRefreshResult{}, errors.New("refresh requires a GitHub-imported project with repo_url")
	}
	url, _, err := githubProject(p.RepoURL)
	if err != nil {
		return ProjectRefreshResult{}, err
	}
	if pi.m.importingProject {
		return ProjectRefreshResult{}, errors.New("another project clone or refresh is running; retry when it finishes")
	}
	if err := pi.status(ctx); err != nil {
		return ProjectRefreshResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, projectCloneTimeout)
	defer cancel()
	stop := context.AfterFunc(pi.m.ctx, cancel)
	defer stop()

	repo, err := (worktreeService{m: pi.m}).repo(ctx, p.Root)
	if err != nil {
		return ProjectRefreshResult{}, err
	}
	if err := matchProjectOrigin(ctx, repo, url); err != nil {
		return ProjectRefreshResult{}, err
	}
	dirty, err := git(ctx, repo, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return ProjectRefreshResult{}, err
	}
	if strings.TrimSpace(dirty) != "" {
		return ProjectRefreshResult{}, errors.New("project working tree has uncommitted local changes; commit or discard before refresh")
	}
	branch, err := gitLine(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return ProjectRefreshResult{}, errors.New("project checkout must be on a branch to refresh")
	}
	if err := checkBranch(ctx, repo, branch); err != nil {
		return ProjectRefreshResult{}, err
	}
	before, err := commitOID(ctx, repo, "HEAD")
	if err != nil {
		return ProjectRefreshResult{}, err
	}
	pi.m.importingProject = true
	pi.m.wg.Add(1)
	defer func() {
		pi.m.importingProject = false
		pi.m.wg.Done()
	}()
	pi.m.mu.Unlock()
	refreshErr := fetchProject(ctx, repo, url, branch)
	if refreshErr == nil {
		if _, err := git(ctx, repo, "merge", "--ff-only", "--quiet", "FETCH_HEAD"); err != nil {
			refreshErr = errors.New("cannot fast-forward project checkout; local history diverged from origin")
		}
	}
	pi.m.mu.Lock()
	if err := pi.status(ctx); err != nil {
		return ProjectRefreshResult{}, err
	}
	if refreshErr != nil {
		return ProjectRefreshResult{}, refreshErr
	}
	after, err := commitOID(ctx, repo, "HEAD")
	if err != nil {
		return ProjectRefreshResult{}, err
	}
	return ProjectRefreshResult{
		OK:             true,
		Project:        p,
		Branch:         branch,
		PreviousCommit: before,
		Commit:         after,
		Updated:        before != after,
	}, nil
}

func fetchProject(ctx context.Context, repo, url, branch string) error {
	return runRemoteGit(ctx, "", "fetch", url, "project refresh", nil,
		"-C", repo,
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.sslVerify=true",
		"-c", "credential.helper=", "-c", "credential.interactive=false",
		"-c", "core.hooksPath=/dev/null", "-c", "core.attributesFile=/dev/null", "-c", "submodule.recurse=false",
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--", "origin", branch,
	)
}
