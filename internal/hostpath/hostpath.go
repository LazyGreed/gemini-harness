package hostpath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Resolve resolves raw relative to workspaceRoot (or across the host when allowHost is true).
// It walks up to the deepest existing ancestor to evaluate symlinks, then re-appends the
// non-existent tail, and ALWAYS blocks access to canonical <workspaceRoot>/.harness.
func Resolve(workspaceRoot, raw string, allowHost bool) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	root := filepath.Clean(workspaceRoot)
	if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = resolvedRoot
	}
	harnessDir := filepath.Join(root, ".harness")

	p := strings.TrimSpace(raw)
	if p == "" {
		p = "."
	}
	if allowHost && (p == "~" || strings.HasPrefix(p, "~/")) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("cannot resolve home directory")
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}

	if !allowHost {
		if filepath.IsAbs(p) {
			return "", errors.New("path must be relative to the workspace root")
		}
		cleaned := filepath.Clean(p)
		if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return "", errors.New("path escapes workspace root")
		}
		p = filepath.Join(root, cleaned)
	} else if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	p = filepath.Clean(p)

	// Walk up to the deepest existing ancestor to resolve symlinks safely even for new files.
	canonical, err := evalDeepestAncestor(p)
	if err != nil {
		return "", err
	}
	if canonical == harnessDir || strings.HasPrefix(canonical, harnessDir+string(filepath.Separator)) {
		return "", errors.New("path cannot access protected .harness directory")
	}
	if !allowHost {
		rel, err := filepath.Rel(root, canonical)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", errors.New("path symlink escapes workspace root")
		}
	}
	return canonical, nil
}

func evalDeepestAncestor(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
