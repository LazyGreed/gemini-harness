package compute

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const worktreeDir = ".wt"

// CheckWorktreeRoot is the admission check for trusted checkout creation.
// Call it with the primary repository root before creating a managed checkout.
// Hosts must leave the reserved directory and its ancestors in place for the
// lifetime of any full-workspace sandbox, including detached jobs.
func (e *Engine) CheckWorktreeRoot(repoRoot string) error {
	rel, err := e.relative(repoRoot)
	if err != nil {
		return err
	}
	return e.checkWorktreeDir(filepath.Join(rel, worktreeDir))
}

func (e *Engine) checkWorktreeDir(path string) error {
	original, reserved := e.worktreeDirs[path]
	if !reserved {
		return errors.New("primary repository has no startup-reserved .wt directory")
	}
	dir, err := e.openDir(path, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	current, err := dir.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) {
		return errors.New("reserved .wt directory was replaced")
	}
	return nil
}

func (e *Engine) reserveWorktreeDirs() error {
	e.worktreeDirs = make(map[string]os.FileInfo)
	for _, repo := range append([]string{"."}, e.cfg.RepositoryRoots...) {
		rel, err := e.relative(repo)
		if err != nil {
			return err
		}
		path := filepath.Join(rel, worktreeDir)
		if _, reserved := e.worktreeDirs[path]; reserved {
			continue
		}
		dir, err := e.openDir(rel, false)
		if err != nil {
			return fmt.Errorf("open managed repository %s: %w", rel, err)
		}
		dir.Close()
		if err := e.excludeWorktreeDir(rel); err != nil {
			return fmt.Errorf("exclude .wt in %s: %w", rel, err)
		}
		dir, err = e.openDir(path, true)
		if err != nil {
			return fmt.Errorf("reserve %s: %w", path, err)
		}
		info, err := dir.Stat()
		dir.Close()
		if err != nil {
			return err
		}
		e.worktreeDirs[path] = info
	}
	return nil
}

// Update the primary repository's local exclude during trusted startup only.
// A linked checkout's .git file may point outside Root, so leave that target
// alone. Never execute Git or follow a pathname supplied by its configuration.
func (e *Engine) excludeWorktreeDir(repo string) error {
	metadata := filepath.Join(repo, ".git")
	git, info, err := e.openPath(metadata)
	if errors.Is(err, os.ErrNotExist) {
		if repo != "." {
			return errors.New("configured repository must have a local .git directory")
		}
		// Bubblewrap needs an existing mountpoint to reserve the name in a
		// writable workspace. An empty directory leaves host git init usable.
		return syscall.Mkdirat(int(e.root.Fd()), ".git", 0700)
	}
	if err != nil {
		return err
	}
	defer git.Close()
	if !info.IsDir() {
		if repo != "." {
			return errors.New("configured repository must have a local .git directory")
		}
		return nil
	}
	if repo == "." {
		// Keep the placeholder empty on subsequent startups.
		if _, err := git.Readdirnames(1); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	path := filepath.Join(metadata, "info")
	dir, err := e.openDir(path, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	file, current, err := e.openNode(dir, "exclude")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	text := ""
	mode := os.FileMode(0644)
	if file != nil {
		defer file.Close()
		if !current.Mode().IsRegular() {
			return errors.New("Git info/exclude must be a regular file")
		}
		data, err := readBounded(file, maxFileSize)
		if err != nil {
			return err
		}
		text, mode = string(data), current.Mode().Perm()
	}
	exclusions := "/.wt/\n"
	if repo == "." {
		exclusions += "/.harness/\n"
	}
	// A later negation can override an earlier exclusion.
	if text == exclusions || strings.HasSuffix(text, "\n"+exclusions) {
		return nil
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return e.atomicWrite(dir, path, "exclude", text+exclusions, mode, current)
}
