//go:build linux

package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	storePath = ".harness/private/jobs-go"
	maxRecord = 256 << 10
	openPath  = 0x200000 // Linux O_PATH
)

type store struct {
	workspace *os.File
	dir       *os.File
	lock      *os.File
	syncDir   func() error
}

func openChild(parent *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := syscall.Openat(int(parent.Fd()), name, flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func childDir(parent *os.File, name string, mode uint32) (*os.File, error) {
	err := syscall.Mkdirat(int(parent.Fd()), name, mode)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	file, err := openChild(parent, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	var stat syscall.Stat_t
	err = syscall.Fstat(int(file.Fd()), &stat)
	if err == nil && (stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o022 != 0 || (name == "jobs-go" && stat.Mode&0o077 != 0)) {
		err = fmt.Errorf("unsafe ownership or permissions on job storage directory %q", name)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func openStore(root string) (_ *store, err error) {
	fd, err := syscall.Open(root, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open job workspace: %w", err)
	}
	workspace := os.NewFile(uintptr(fd), root)
	s := &store{workspace: workspace}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	harness, err := childDir(workspace, ".harness", 0o700)
	if err != nil {
		return nil, err
	}
	defer harness.Close()
	private, err := childDir(harness, "private", 0o700)
	if err != nil {
		return nil, err
	}
	defer private.Close()
	s.dir, err = childDir(private, "jobs-go", 0o700)
	if err != nil {
		return nil, err
	}
	s.syncDir = s.dir.Sync
	s.lock, err = s.file("manager.lock", syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock job storage: %w", err)
	}
	for _, dir := range []*os.File{s.dir, private, harness, workspace} {
		if err = dir.Sync(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *store) close() error {
	var err error
	for _, file := range []*os.File{s.lock, s.dir, s.workspace} {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
	}
	return err
}

func (s *store) file(name string, flags int) (*os.File, error) {
	file, err := openChild(s.dir, name, flags|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	var stat syscall.Stat_t
	err = syscall.Fstat(int(file.Fd()), &stat)
	if err == nil && (stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o077 != 0) {
		err = fmt.Errorf("unsafe job storage file %q", name)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (s *store) save(record *record) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data) > maxRecord {
		return errors.New("job metadata exceeds size limit")
	}
	tmp, err := newID()
	if err != nil {
		return err
	}
	tmp += ".tmp"
	file, err := s.file(tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL)
	if err != nil {
		return err
	}
	defer syscall.Unlinkat(int(s.dir.Fd()), tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := syscall.Renameat(int(s.dir.Fd()), tmp, int(s.dir.Fd()), record.ID+".json"); err != nil {
		return err
	}
	return s.dir.Sync()
}

func (s *store) read(name string, limit int64) ([]byte, error) {
	file, err := s.file(name, syscall.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("job file %q exceeds its size limit", name)
	}
	return data, err
}

func (s *store) load() ([]*record, error) {
	entries, err := s.dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var records []*record
	for _, filename := range entries {
		id, ok := strings.CutSuffix(filename, ".json")
		if !ok || !validID(id) {
			continue
		}
		data, err := s.read(filename, maxRecord)
		if err != nil {
			return nil, err
		}
		var record record
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, fmt.Errorf("decode %s: %w", filename, err)
		}
		if record.ID != id || record.Version != 1 || !record.validStatus() || !validOwner(record.Owner) {
			return nil, fmt.Errorf("invalid job record %q", filename)
		}
		records = append(records, &record)
	}
	return records, nil
}

func workspacePath(path string) (string, error) {
	if path == "" || len(path) > 1024 || filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("invalid workspace-relative job path %q", path)
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." || part == ".git" || part == ".harness" {
			return "", fmt.Errorf("disallowed component in job path %q", path)
		}
	}
	return filepath.Clean(path), nil
}

func (s *store) artifact(path string) (bool, error) {
	path, err := workspacePath(path)
	if err != nil {
		return false, err
	}
	parts := strings.Split(path, "/")
	parent := s.workspace
	defer func() {
		if parent != s.workspace {
			parent.Close()
		}
	}()
	for index, part := range parts {
		file, err := openChild(parent, part, openPath, 0)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if parent != s.workspace {
			parent.Close()
		}
		parent = file
		info, err := file.Stat()
		if err != nil {
			return false, err
		}
		if !info.IsDir() && (index < len(parts)-1 || !info.Mode().IsRegular()) {
			return false, fmt.Errorf("unsafe artifact path %q", path)
		}
	}
	return true, nil
}
