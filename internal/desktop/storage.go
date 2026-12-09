package desktop

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func randomID() string {
	var data [16]byte
	_, _ = rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

// openDir opens each component without following symlinks, including through a
// workspace path writable by a sandbox. Callers operate on the resulting fd.
func openDir(fullPath string, create bool) (*os.File, error) {
	if !filepath.IsAbs(fullPath) {
		return nil, errors.New("directory path is not absolute")
	}
	f, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(filepath.Clean(fullPath), "/"), "/") {
		if part == "" {
			continue
		}
		fd := int(f.Fd())
		if create {
			err = syscall.Mkdirat(fd, part, 0700)
			if err != nil && !errors.Is(err, syscall.EEXIST) {
				f.Close()
				return nil, fmt.Errorf("%s: %w", fullPath, err)
			}
		}
		next, err := syscall.Openat(fd, part, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fullPath, err)
		}
		f = os.NewFile(uintptr(next), fullPath)
	}
	return f, nil
}

// EnsurePrivateDir opens (and optionally creates) fullPath without following symlinks,
// verifying it is owned by the current user with mode 0700.
func EnsurePrivateDir(fullPath string, create bool) (*os.File, error) {
	return privateDir(fullPath, create)
}

func privateDir(fullPath string, create bool) (*os.File, error) {
	f, err := openDir(fullPath, create)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		f.Close()
		return nil, fmt.Errorf("desktop directory %s must be owned by the current user with mode 0700", fullPath)
	}
	return f, nil
}

func openAt(dir *os.File, name string, flags int) (*os.File, error) {
	if filepath.Base(name) != name || name == "." || name == ".." || name == "" {
		return nil, errors.New("invalid file name")
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("%s must be a regular file with mode 0600 and a single link", name)
	}
	return f, nil
}

// O_PATH lets Linux connect through the opened socket inode. Pinning the inode
// avoids following a path a sandbox process could replace with a host symlink.
func openSocket(name string) (*os.File, error) {
	const oPath = 0x200000
	dir, err := openDir(filepath.Dir(name), false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	fd, err := syscall.Openat(int(dir.Fd()), filepath.Base(name), oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		f.Close()
		return nil, fmt.Errorf("%s is not a Unix socket", name)
	}
	return f, nil
}

func writeNew(dir *os.File, name string, data []byte) error {
	f, err := openAt(dir, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Close())
	if err != nil {
		_ = syscall.Unlinkat(int(dir.Fd()), name)
	}
	return err
}
