package desktop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	driverName    = "cua-driver"
	maxDriverSize = 128 << 20
	// DriverName is the expected cua-driver executable basename.
	DriverName = driverName
	// MaxDriverSize is the maximum accepted cua-driver binary size in bytes.
	MaxDriverSize = maxDriverSize
)

// ErrDriverUnavailable indicates that neither the local override nor PATH supplies a driver.
var ErrDriverUnavailable = errors.New("cua-driver is unavailable (install it on the operator PATH or copy it to .harness/bin/cua-driver)")

// DriverPath reports the validated driver path without running the executable.
func (m *Manager) DriverPath() (string, error) {
	file, err := m.openDriver()
	if err != nil {
		return "", err
	}
	defer file.Close()
	return file.Name(), nil
}

// OpenDriver locates, validates, and opens the cua-driver executable file descriptor.
func (m *Manager) OpenDriver() (*os.File, error) {
	return m.openDriver()
}

func (m *Manager) openDriver() (*os.File, error) {
	file, err := m.openDriverOverride()
	if !errors.Is(err, ErrDriverUnavailable) {
		return file, err
	}
	path, err := exec.LookPath(driverName)
	if errors.Is(err, exec.ErrNotFound) {
		return nil, ErrDriverUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("find cua-driver on operator PATH: %w", err)
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("cua-driver on operator PATH must have an absolute path: %q", path)
	}
	resolved, err := trustedDriverPath(path, m.cfg.Root, true)
	if err != nil {
		return nil, fmt.Errorf("invalid cua-driver on operator PATH %q: %w", path, err)
	}
	return openDriverFile(resolved)
}

func (m *Manager) openDriverOverride() (*os.File, error) {
	harness := filepath.Join(m.cfg.Root, ".harness")
	bin := filepath.Join(harness, "bin")
	if _, err := trustedDriverPath(bin, "", false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrDriverUnavailable
		}
		return nil, fmt.Errorf("invalid cua-driver override directory: %w", err)
	}
	dir, err := openDir(bin, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	file, err := openDriverAt(dir, driverName)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, ErrDriverUnavailable
	case errors.Is(err, syscall.ELOOP):
		tree := filepath.Join(harness, driverName)
		resolved, err := trustedDriverPath(filepath.Join(bin, driverName), "", true)
		if err != nil {
			return nil, fmt.Errorf("invalid cua-driver override link: %w", err)
		}
		if !within(tree, resolved) {
			return nil, fmt.Errorf("cua-driver override link must resolve inside %s", tree)
		}
		return openDriverFile(resolved)
	default:
		return file, err
	}
}

// Check each directory and link along the path. Looking at only the final
// canonical name would miss a link controlled by a workspace or shared directory.
func trustedDriverPath(path, workspace string, followLinks bool) (string, error) {
	resolved, remaining := "/", path
	var links int
	for remaining != "" {
		var part string
		part, remaining, _ = strings.Cut(remaining, "/")
		switch part {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		if workspace != "" && (next == workspace || within(workspace, next)) {
			return "", fmt.Errorf("cua-driver PATH entry crosses the workspace at %q", next)
		}
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if !trustedDriverOwner(info) {
			return "", fmt.Errorf("%q must be owned by root or the operator", next)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if !followLinks || links >= 40 {
				return "", fmt.Errorf("unexpected symlink at %q", next)
			}
			links++
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				resolved = "/"
			}
			if remaining == "" {
				remaining = target
			} else {
				remaining = target + "/" + remaining
			}
			continue
		}
		if info.IsDir() {
			// Sticky ancestors such as /tmp protect entries owned by root or
			// the operator. The executable's immediate parent must be private to writers.
			if info.Mode().Perm()&0022 != 0 && (info.Mode()&os.ModeSticky == 0 || !strings.Contains(remaining, "/")) {
				return "", fmt.Errorf("cua-driver directory %q must be protected from group and world writes", next)
			}
		} else if remaining != "" || !followLinks {
			return "", fmt.Errorf("cua-driver path component %q must be a directory", next)
		}
		resolved = next
	}
	return resolved, nil
}

func trustedDriverOwner(info os.FileInfo) bool {
	uid := info.Sys().(*syscall.Stat_t).Uid
	return uid == 0 || uid == uint32(os.Geteuid())
}

func openDriverFile(path string) (*os.File, error) {
	dir, err := openDir(filepath.Dir(path), false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return openDriverAt(dir, filepath.Base(path))
}

func openDriverAt(dir *os.File, name string) (*os.File, error) {
	path := filepath.Join(dir.Name(), name)
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open cua-driver %q: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	if _, err := driverSize(file); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func driverSize(file *os.File) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if mode := info.Mode(); !mode.IsRegular() || mode.Perm()&0111 == 0 || mode.Perm()&0022 != 0 || !trustedDriverOwner(info) {
		return 0, fmt.Errorf("cua-driver %q must be a regular executable owned by root or the operator and protected from group and world writes", file.Name())
	}
	if info.Size() <= 0 || info.Size() > maxDriverSize {
		return 0, fmt.Errorf("cua-driver %q must be nonempty and at most 128 MiB", file.Name())
	}
	return info.Size(), nil
}
