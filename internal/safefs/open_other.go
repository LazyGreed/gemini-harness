//go:build !unix

package safefs

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// OpenAtNoFollow is unsupported on non-Unix platforms without openat/O_NOFOLLOW.
func OpenAtNoFollow(_ *os.File, _ string, _ int, _ os.FileMode) (*os.File, error) {
	return nil, fmt.Errorf("%w: openat O_NOFOLLOW unsupported on this platform", ErrInvalidPath)
}

// OpenDirUnder is unsupported on non-Unix platforms without openat/O_NOFOLLOW.
func OpenDirUnder(_ *os.File, _ string, _ bool, _ os.FileMode) (*os.File, error) {
	return nil, fmt.Errorf("%w: openat O_NOFOLLOW unsupported on this platform", ErrInvalidPath)
}

// ReadFileNoFollow checks Lstat to reject symlinks and reads up to maxBytes.
func ReadFileNoFollow(path string, maxBytes int64) ([]byte, error) {
	if strings.ContainsRune(path, 0) || strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	cleaned := filepath.Clean(path)
	info, err := os.Lstat(cleaned)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidPath, path)
	}
	f, err := os.Open(cleaned)
	if err != nil {
		return nil, err
	}
	defer f.Close()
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

func fileDevIno(_ os.FileInfo) (dev, ino, nlink uint64, ok bool) {
	return 0, 0, 1, false
}

func openNoFollowRO(path string) (*os.File, error) {
	cleaned := filepath.Clean(path)
	info, err := os.Lstat(cleaned)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidPath, path)
	}
	return os.Open(cleaned)
}
