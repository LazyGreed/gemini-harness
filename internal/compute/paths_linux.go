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

const (
	oPath       = 0x200000 // Linux O_PATH
	maxFileSize = 8 << 20
	// MaxFileSize is the maximum single-file byte size accepted by compute file and patch tools.
	MaxFileSize = maxFileSize
)

func (e *Engine) relative(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", errors.New("invalid workspace path")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		return "", errors.New("home directory paths are forbidden in workspace-confined mode")
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return "", errors.New("parent traversal is forbidden")
		}
	}
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(e.cfg.Root, path)
		if err != nil {
			return "", err
		}
	}
	path = filepath.Clean(path)
	if !filepath.IsLocal(path) || protected(path) {
		return "", errors.New("path is outside the accessible workspace")
	}
	return path, nil
}

func protected(rel string) bool {
	for part := range strings.SplitSeq(rel, "/") {
		if part == ".harness" || part == ".git" || part == worktreeDir {
			return true
		}
	}
	return false
}

func openAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Resolve one component at a time so no checked name is later reopened through
// a symlink. Renames within the workspace leave opened directories pinned.
func (e *Engine) openDir(rel string, create bool) (*os.File, error) {
	flags := syscall.O_RDONLY | syscall.O_DIRECTORY
	dir, err := openAt(e.root, ".", flags, 0)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return dir, nil
	}
	for _, part := range strings.Split(rel, "/") {
		next, err := openAt(dir, part, flags, 0)
		if create && errors.Is(err, os.ErrNotExist) {
			mkdirErr := syscall.Mkdirat(int(dir.Fd()), part, 0755)
			if mkdirErr == nil || errors.Is(mkdirErr, os.ErrExist) {
				next, err = openAt(dir, part, flags, 0)
			} else {
				err = mkdirErr
			}
		}
		dir.Close()
		if err != nil {
			return nil, err
		}
		if err = e.checkMount(next); err != nil {
			next.Close()
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func mountID(file *os.File) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", file.Fd()))
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if id, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strings.TrimSpace(id), nil
		}
	}
	return "", errors.New("workspace mount ID unavailable")
}

func (e *Engine) checkMount(file *os.File) error {
	id, err := mountID(file)
	if err != nil {
		return err
	}
	if id != e.mount {
		return errors.New("workspace path crosses a mount boundary")
	}
	return nil
}

// Open the inode for inspection before opening it for I/O. This avoids opening
// devices or blocking on FIFOs, including when another process replaces a name.
func (e *Engine) openNode(dir *os.File, name string) (*os.File, os.FileInfo, error) {
	ref, err := openAt(dir, name, oPath, 0)
	if err != nil {
		return nil, nil, err
	}
	defer ref.Close()
	if err := e.checkMount(ref); err != nil {
		return nil, nil, err
	}
	info, err := ref.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
		return nil, nil, errors.New("workspace path must be a directory or singly linked regular file")
	}
	file, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", ref.Fd()))
	return file, info, err
}

func (e *Engine) openPath(rel string) (*os.File, os.FileInfo, error) {
	dir, err := e.openDir(filepath.Dir(rel), false)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	return e.openNode(dir, filepath.Base(rel))
}

func readBounded(file *os.File, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}

func checkLocation(file *os.File, expected string) error {
	location, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
	if err != nil || location != expected {
		return errors.New("workspace directory moved or is unavailable")
	}
	return nil
}

// Refuse workspaces containing nested host submounts so fd-confined workspace
// operations stay on a single filesystem mount.
func (e *Engine) checkSubmounts() error {
	if err := checkLocation(e.root, e.cfg.Root); err != nil {
		return err
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && strings.HasPrefix(decode.Replace(fields[4]), e.cfg.Root+"/") {
			return errors.New("workspace contains a host submount")
		}
	}
	return nil
}
