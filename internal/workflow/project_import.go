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

	"golang.org/x/sys/unix"
)

const projectCloneTimeout = 2 * time.Minute

var githubProjectURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?)/([A-Za-z0-9_.-]{1,100})$`)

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

// importProject enters and returns with m.mu held, releasing it while Git clones
// and while staging files are removed. Stop waits for both before closing files.
func (m *Manager) importProject(ctx context.Context, args record) (record, error) {
	if args["root_path"] != nil {
		return nil, errors.New("repo_url and root_path are mutually exclusive")
	}
	url, slug, err := githubProject(str(args, "repo_url"))
	if err != nil {
		return nil, err
	}
	id, err := m.projectImportID(str(args, "project_id"), slug, url)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, projectCloneTimeout)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	if _, err := m.files.Lstat(slug); err == nil {
		repo, err := m.repo(ctx, slug)
		if err == nil {
			err = matchProjectOrigin(ctx, repo, url)
		}
		if stopErr := m.projectImportStatus(ctx); stopErr != nil {
			return nil, stopErr
		}
		if err != nil {
			return nil, fmt.Errorf("project destination %q already exists. A safe full checkout with a matching GitHub origin is required", slug)
		}
		return m.finishProjectImport(ctx, id, slug, url, "", args)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot check project destination %q: %w", slug, err)
	}
	if p := m.state.Projects[id]; p != nil && p.RepoURL == "" {
		return nil, fmt.Errorf("registered project directory %q is missing", slug)
	}
	if m.importingProject {
		return nil, errors.New("another project clone is running; retry when it finishes")
	}
	if err := m.projectImportStatus(ctx); err != nil {
		return nil, err
	}
	stage := filepath.Join(m.dir, "clone-"+uid())
	if err := m.noSymlinks(m.dir); err != nil {
		return nil, err
	}
	if err := m.files.Mkdir(stage, 0700); err != nil {
		return nil, fmt.Errorf("prepare project clone: %w", err)
	}
	m.importingProject = true
	m.wg.Add(1)
	defer func() {
		m.mu.Unlock()
		_ = m.files.RemoveAll(stage)
		m.mu.Lock()
		m.importingProject = false
		m.wg.Done()
	}()

	checkout := filepath.Join(stage, "checkout")
	m.mu.Unlock()
	cloneErr := cloneProject(ctx, filepath.Join(m.root, stage), url)
	if cloneErr == nil {
		repo, err := m.primaryRepo(ctx, checkout)
		if err != nil || matchProjectOrigin(ctx, repo, url) != nil {
			cloneErr = errors.New("Git did not produce a safe full checkout with the requested origin")
		}
	}
	m.mu.Lock()
	if err := m.projectImportStatus(ctx); err != nil {
		return nil, err
	}
	if cloneErr != nil {
		return nil, cloneErr
	}
	if _, err := m.projectImportID(id, slug, url); err != nil {
		return nil, err
	}
	return m.finishProjectImport(ctx, id, slug, url, stage, args)
}

func (m *Manager) projectImportID(id, slug, url string) (string, error) {
	id, err := m.projectID(id, slug)
	if err != nil {
		return "", err
	}
	if p := m.state.Projects[id]; p != nil && p.RepoURL != "" && !strings.EqualFold(p.RepoURL, url) {
		return "", errors.New("repo_url disagrees with the project's registered GitHub repository")
	}
	return id, nil
}

func (m *Manager) finishProjectImport(ctx context.Context, id, slug, url, stage string, args record) (record, error) {
	p := &project{ID: id, Root: slug, RepoURL: url, Name: slug}
	previous := m.state.Projects[id]
	if previous != nil {
		p.Name, p.Description = previous.Name, previous.Description
		if previous.RepoURL != "" {
			p.RepoURL = previous.RepoURL
		}
	}
	if args["name"] != nil {
		p.Name = strings.TrimSpace(str(args, "name"))
		if p.Name == "" {
			p.Name = slug
		}
	}
	if args["description"] != nil {
		p.Description = str(args, "description")
	}
	next := m.state
	var body []byte
	if previous == nil || *previous != *p {
		next.Projects = maps.Clone(next.Projects)
		next.Projects[id] = p
		var err error
		body, err = m.encodeState(next, false)
		if err != nil {
			return nil, err
		}
	}
	if m.projectMetadataEnroller != nil {
		var stagedCheckout string
		if stage != "" {
			stagedCheckout = filepath.Join(stage, "checkout")
		}
		if err := m.projectMetadataEnroller(ctx, slug, stagedCheckout); err != nil {
			return nil, fmt.Errorf("reserve project Git metadata: %w", err)
		}
	}
	if err := m.projectImportStatus(ctx); err != nil {
		return nil, err
	}
	if stage != "" {
		if err := m.publishProject(ctx, stage, slug); err != nil {
			return nil, err
		}
	}
	if body != nil {
		if err := m.writeState(body); err != nil {
			return nil, err
		}
		m.state = next
	}
	return record{"ok": true, "project": p}, nil
}

func (m *Manager) projectImportStatus(ctx context.Context) error {
	if m.failure != nil {
		return m.failure
	}
	if m.stopped || m.ctx.Err() != nil {
		return errManagerStopped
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

func cloneProject(ctx context.Context, stage, url string) error {
	cmd := exec.CommandContext(ctx, "git",
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.sslVerify=true",
		"-c", "credential.helper=", "-c", "credential.interactive=false",
		"-c", "core.hooksPath=/dev/null", "-c", "core.attributesFile=/dev/null", "-c", "submodule.recurse=false",
		"clone", "--quiet", "--template=", "--no-local", "--no-recurse-submodules", "--reject-shallow", "--", url, "checkout")
	cmd.Dir = stage
	// Prevent discovery of any enclosing checkout and its local config.
	cmd.Env = append(workflowGitEnv("https"), "GIT_DIR=/dev/null")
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
			return fmt.Errorf("clone %s failed (Git exit %d). Check that the repository exists, is public, and is reachable", url, exit.ExitCode())
		default:
			return errors.New("could not start Git for project clone. Check that Git is installed and executable")
		}
	}
	return nil
}

func (m *Manager) publishProject(ctx context.Context, stage, slug string) error {
	staging, err := m.files.Open(stage)
	if err != nil {
		return fmt.Errorf("open project clone staging directory: %w", err)
	}
	defer staging.Close()
	root, err := m.files.Open(".")
	if err != nil {
		return fmt.Errorf("open project destination directory: %w", err)
	}
	defer root.Close()
	if err := m.projectImportStatus(ctx); err != nil {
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

// refreshProject enters and returns with m.mu held, releasing it while Git
// fetches from origin and fast-forwards the clean branch checkout.
func (m *Manager) refreshProject(ctx context.Context, id string) (record, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("project_id required for refresh")
	}
	p := m.state.Projects[id]
	if p == nil {
		return nil, errors.New("unknown project")
	}
	if p.RepoURL == "" {
		return nil, errors.New("refresh requires a GitHub-imported project with repo_url")
	}
	url, _, err := githubProject(p.RepoURL)
	if err != nil {
		return nil, err
	}
	if m.importingProject {
		return nil, errors.New("another project clone or refresh is running; retry when it finishes")
	}
	if err := m.projectImportStatus(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, projectCloneTimeout)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()

	repo, err := m.repo(ctx, p.Root)
	if err != nil {
		return nil, err
	}
	if err := matchProjectOrigin(ctx, repo, url); err != nil {
		return nil, err
	}
	dirty, err := git(ctx, repo, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dirty) != "" {
		return nil, errors.New("project working tree has uncommitted local changes; commit or discard before refresh")
	}
	branch, err := gitLine(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return nil, errors.New("project checkout must be on a branch to refresh")
	}
	if err := checkBranch(ctx, repo, branch); err != nil {
		return nil, err
	}
	before, err := commitOID(ctx, repo, "HEAD")
	if err != nil {
		return nil, err
	}
	m.importingProject = true
	m.wg.Add(1)
	defer func() {
		m.importingProject = false
		m.wg.Done()
	}()
	m.mu.Unlock()
	refreshErr := fetchProject(ctx, repo, url, branch)
	if refreshErr == nil {
		if _, err := git(ctx, repo, "merge", "--ff-only", "--quiet", "FETCH_HEAD"); err != nil {
			refreshErr = errors.New("cannot fast-forward project checkout; local history diverged from origin")
		}
	}
	m.mu.Lock()
	if err := m.projectImportStatus(ctx); err != nil {
		return nil, err
	}
	if refreshErr != nil {
		return nil, refreshErr
	}
	after, err := commitOID(ctx, repo, "HEAD")
	if err != nil {
		return nil, err
	}
	return record{
		"ok":              true,
		"project":         p,
		"branch":          branch,
		"previous_commit": before,
		"commit":          after,
		"updated":         before != after,
	}, nil
}

func fetchProject(ctx context.Context, repo, url, branch string) error {
	cmd := exec.CommandContext(ctx, "git",
		"-C", repo,
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.sslVerify=true",
		"-c", "credential.helper=", "-c", "credential.interactive=false",
		"-c", "core.hooksPath=/dev/null", "-c", "core.attributesFile=/dev/null", "-c", "submodule.recurse=false",
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--", "origin", branch)
	cmd.Env = workflowGitEnv("https")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &exit):
			return fmt.Errorf("fetch %s failed (Git exit %d). Check that the repository exists, is public, and is reachable", url, exit.ExitCode())
		default:
			return errors.New("could not start Git for project refresh. Check that Git is installed and executable")
		}
	}
	return nil
}
