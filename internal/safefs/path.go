package safefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrInvalidPath indicates a malformed or empty path (e.g., NUL byte, empty input).
	ErrInvalidPath = errors.New("safefs: invalid path")
	// ErrPathEscape indicates a path or symlink resolves outside the confined root.
	ErrPathEscape = errors.New("safefs: path escapes root")
	// ErrProtectedPath indicates access to a protected control directory such as .git or .harness.
	ErrProtectedPath = errors.New("safefs: protected path")
)

// HasProtectedSegment checks whether p contains ".git", ".harness", or any extra protected segment.
func HasProtectedSegment(p string, extra ...string) (string, bool) {
	if strings.Contains(p, "..") {
		p = filepath.Clean(p)
	}
	for start := 0; start < len(p); {
		end := start
		for end < len(p) && p[end] != filepath.Separator {
			end++
		}
		part := p[start:end]
		if len(part) > 0 && part[0] == '.' {
			if part == ".git" || part == ".harness" {
				return part, true
			}
		}
		for _, item := range extra {
			if item != "" && part == item {
				return part, true
			}
		}
		start = end + 1
	}
	return "", false
}

// ValidateRelativePath verifies raw is a non-empty local relative path without protected segments.
func ValidateRelativePath(raw string, extraProtected ...string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: NUL byte", ErrInvalidPath)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("%w: path must be relative", ErrPathEscape)
	}
	cleaned := filepath.Clean(trimmed)
	if !filepath.IsLocal(cleaned) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, raw)
	}
	if seg, ok := HasProtectedSegment(cleaned, extraProtected...); ok {
		return "", fmt.Errorf("%w: %s", ErrProtectedPath, seg)
	}
	return cleaned, nil
}

// ResolveConfined resolves raw (relative or absolute inside root) against canonical root,
// rejecting symlink escapes and protected directories (.git, .harness, and extraProtected).
func ResolveConfined(root, raw string, extraProtected ...string) (string, error) {
	return resolveConfined(root, raw, true, extraProtected...)
}

// ResolveRelative resolves a strictly relative path raw against canonical root,
// rejecting absolute paths, symlink escapes, and protected directories.
func ResolveRelative(root, raw string, extraProtected ...string) (string, error) {
	return resolveConfined(root, raw, false, extraProtected...)
}

// OpenRoot opens an *os.Root for confined filesystem operations under root.
func OpenRoot(root string) (*os.Root, error) {
	if strings.ContainsRune(root, 0) || strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("%w: root directory is required", ErrInvalidPath)
	}
	return os.OpenRoot(filepath.Clean(root))
}

func resolveConfined(root, raw string, allowAbsInRoot bool, extraProtected ...string) (string, error) {
	if strings.ContainsRune(root, 0) || strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("%w: root directory is required", ErrInvalidPath)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: NUL byte", ErrInvalidPath)
	}
	cleanRoot := filepath.Clean(root)
	canonicalRoot, err := evalDeepestAncestor(cleanRoot)
	if err != nil {
		return "", err
	}

	p := strings.TrimSpace(raw)
	if p == "" {
		p = "."
	}

	if filepath.IsAbs(p) {
		if !allowAbsInRoot {
			return "", fmt.Errorf("%w: path must be relative to root", ErrPathEscape)
		}
		rel, ok := relUnder(cleanRoot, p)
		if !ok {
			rel, ok = relUnder(canonicalRoot, p)
		}
		if !ok {
			return "", fmt.Errorf("%w: %q", ErrPathEscape, raw)
		}
		p = rel
	} else {
		p = filepath.Clean(p)
		if p != "." && !filepath.IsLocal(p) {
			return "", fmt.Errorf("%w: %q", ErrPathEscape, raw)
		}
	}

	if seg, ok := HasProtectedSegment(p, extraProtected...); ok {
		return "", fmt.Errorf("%w: %s", ErrProtectedPath, seg)
	}

	joined := filepath.Join(canonicalRoot, p)
	canonical, err := evalDeepestAncestor(joined)
	if err != nil {
		return "", err
	}
	rel, ok := relUnder(canonicalRoot, canonical)
	if !ok {
		return "", fmt.Errorf("%w: symlink escapes root", ErrPathEscape)
	}
	if seg, ok := HasProtectedSegment(rel, extraProtected...); ok {
		return "", fmt.Errorf("%w: %s", ErrProtectedPath, seg)
	}
	return canonical, nil
}

func relUnder(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, filepath.Clean(target))
	if err != nil {
		return "", false
	}
	if rel != "." && !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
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
				return "", fmt.Errorf("%w: too many levels of symbolic links", ErrPathEscape)
			}
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", fmt.Errorf("safefs: readlink %q: %w", cur, rerr)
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
