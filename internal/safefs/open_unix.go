//go:build unix

package safefs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// OpenAtNoFollow opens a single entry inside dir without following symlinks.
func OpenAtNoFollow(dir *os.File, name string, flags int, mode os.FileMode) (*os.File, error) {
	if dir == nil {
		return nil, fmt.Errorf("%w: nil directory file", ErrInvalidPath)
	}
	if !isSingleComponent(name) {
		return nil, fmt.Errorf("%w: invalid entry name %q", ErrInvalidPath, name)
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, uint32(mode))
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// OpenDirUnder traverses rel component-by-component from root without following symlinks.
// If create is true, missing intermediate directories are created with dirMode.
func OpenDirUnder(root *os.File, rel string, create bool, dirMode os.FileMode) (*os.File, error) {
	if root == nil {
		return nil, fmt.Errorf("%w: nil root directory", ErrInvalidPath)
	}
	if strings.ContainsRune(rel, 0) {
		return nil, fmt.Errorf("%w: NUL byte", ErrInvalidPath)
	}
	cleaned := filepath.Clean(strings.TrimSpace(rel))
	if cleaned == "" {
		cleaned = "."
	}
	if cleaned != "." && (filepath.IsAbs(cleaned) || !filepath.IsLocal(cleaned)) {
		return nil, fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}

	flags := syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC
	fd, err := syscall.Openat(int(root.Fd()), ".", flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: ".", Err: err}
	}
	cur := os.NewFile(uintptr(fd), ".")
	if cleaned == "." {
		return cur, nil
	}

	for part := range strings.SplitSeq(cleaned, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		next, err := openChildDir(cur, part, create, dirMode)
		_ = cur.Close()
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

func openChildDir(parent *os.File, name string, create bool, dirMode os.FileMode) (*os.File, error) {
	flags := syscall.O_RDONLY | syscall.O_DIRECTORY
	next, err := OpenAtNoFollow(parent, name, flags, 0)
	if err == nil {
		return next, nil
	}
	if create && errors.Is(err, os.ErrNotExist) {
		mkErr := syscall.Mkdirat(int(parent.Fd()), name, uint32(dirMode))
		if mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, &os.PathError{Op: "mkdirat", Path: name, Err: mkErr}
		}
		return OpenAtNoFollow(parent, name, flags, 0)
	}
	return nil, err
}

// ReadFileNoFollow opens the target file with O_NOFOLLOW from its parent directory,
// verifies it is a regular file, and reads up to maxBytes (unlimited when maxBytes <= 0).
func ReadFileNoFollow(path string, maxBytes int64) ([]byte, error) {
	if strings.ContainsRune(path, 0) || strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	cleaned := filepath.Clean(path)
	base := filepath.Base(cleaned)
	if !isSingleComponent(base) {
		return nil, fmt.Errorf("%w: invalid file name %q", ErrInvalidPath, path)
	}
	dir, err := os.Open(filepath.Dir(cleaned))
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	// O_NONBLOCK prevents blocking if an attacker swapped a regular file for a FIFO.
	f, err := OpenAtNoFollow(dir, base, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidPath, path)
	}
	if maxBytes <= 0 {
		return io.ReadAll(f)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("safefs: file %q exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}

func fileDevIno(info os.FileInfo) (dev, ino, nlink uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), uint64(st.Nlink), true
}

func openNoFollowRO(path string) (*os.File, error) {
	cleaned := filepath.Clean(path)
	base := filepath.Base(cleaned)
	if !isSingleComponent(base) {
		return nil, fmt.Errorf("%w: invalid file name %q", ErrInvalidPath, path)
	}
	dir, err := os.Open(filepath.Dir(cleaned))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return OpenAtNoFollow(dir, base, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func isSingleComponent(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) {
		return false
	}
	return !strings.ContainsRune(name, '/') && !strings.ContainsRune(name, filepath.Separator)
}
