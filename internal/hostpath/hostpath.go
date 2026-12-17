package hostpath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Resolve resolves raw relative to workspaceRoot (or across the host when allowHost is true).
// It walks up to the deepest existing ancestor to evaluate symlinks, then re-appends the
// non-existent tail, and ALWAYS blocks access to canonical <workspaceRoot>/.harness, .git,
// and (for paths resolving inside workspaceRoot) .wt.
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
	if seg := hasProtectedSegment(canonical, false); seg == ".git" {
		return "", errors.New("path cannot access protected .git directory")
	}
	rel, relErr := filepath.Rel(root, canonical)
	insideRoot := relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	if !allowHost && !insideRoot {
		return "", errors.New("path symlink escapes workspace root")
	}
	if insideRoot {
		if seg := hasProtectedSegment(rel, true); seg != "" {
			return "", fmt.Errorf("path cannot access protected %s directory", seg)
		}
	}
	return canonical, nil
}

func hasProtectedSegment(p string, includeWT bool) string {
	if strings.Contains(p, "..") {
		p = filepath.Clean(p)
	}
	for start := 0; start < len(p); {
		end := start
		for end < len(p) && p[end] != filepath.Separator {
			end++
		}
		part := p[start:end]
		if len(part) >= 3 && part[0] == '.' {
			if part == ".harness" || part == ".git" {
				return part
			}
			if includeWT && part == ".wt" {
				return part
			}
		}
		start = end + 1
	}
	return ""
}

const maxSymlinkHops = 40

func evalDeepestAncestor(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string
	hops := 0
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
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", errors.New("too many levels of symbolic links")
			}
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			cur = filepath.Clean(target)
			continue
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			resolved := cur
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
