//go:build linux

package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// StoreRelPath is the workspace-relative directory where job state and logs live.
	StoreRelPath = ".harness/private/jobs-go"
	maxRecord    = 256 << 10
	openPath     = 0x200000 // Linux O_PATH
)

// Store manages durable, symlink-safe job records and files under .harness/private/jobs-go.
type Store struct {
	workspace *os.File
	dir       *os.File
	lock      *os.File
	baseSync  func() error
	syncDir   func() error
}

func childDir(parent *os.File, name string, mode uint32) (*os.File, error) {
	err := syscall.Mkdirat(int(parent.Fd()), name, mode)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	file, err := safefs.OpenAtNoFollow(parent, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	var stat syscall.Stat_t
	err = syscall.Fstat(int(file.Fd()), &stat)
	if err == nil && (stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o022 != 0 || (name == "jobs-go" && stat.Mode&0o077 != 0)) {
		err = fmt.Errorf("unsafe ownership or permissions on job storage directory %q", name)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// OpenStore opens and locks the job storage directory under workspace root.
func OpenStore(root string) (_ *Store, err error) {
	fd, err := syscall.Open(root, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open job workspace: %w", err)
	}
	workspace := os.NewFile(uintptr(fd), root)
	s := &Store{workspace: workspace}
	defer func() {
		if err != nil {
			_ = s.Close()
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
	s.baseSync = s.dir.Sync
	s.syncDir = s.baseSync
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

// Close releases the store lock and open directory descriptors.
func (s *Store) Close() error {
	var err error
	for _, file := range []*os.File{s.lock, s.dir, s.workspace} {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
	}
	return err
}

func (s *Store) file(name string, flags int) (*os.File, error) {
	file, err := safefs.OpenAtNoFollow(s.dir, name, flags|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	var stat syscall.Stat_t
	err = syscall.Fstat(int(file.Fd()), &stat)
	if err == nil && (stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o077 != 0) {
		err = fmt.Errorf("unsafe job storage file %q", name)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// Save atomically persists rec to <id>.json inside the confined job store.
func (s *Store) Save(rec *Record) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if len(data) > maxRecord {
		return errors.New("job metadata exceeds size limit")
	}
	tmp, err := NewID()
	if err != nil {
		return err
	}
	tmp += ".tmp"
	file, err := s.file(tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL)
	if err != nil {
		return err
	}
	defer syscall.Unlinkat(int(s.dir.Fd()), tmp)
	n, err := file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := syscall.Renameat(int(s.dir.Fd()), tmp, int(s.dir.Fd()), rec.ID+".json"); err != nil {
		return err
	}
	return s.syncDir()
}

func (s *Store) read(name string, limit int64) ([]byte, error) {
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

func (s *Store) hostExitCode(id string) (*int, error) {
	data, err := s.read(id+".exit", 32)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil, nil
	}
	code, err := strconv.Atoi(text)
	if err != nil || code < 0 || code > 255 {
		return nil, fmt.Errorf("invalid host exit code %q", text)
	}
	return &code, nil
}

func (s *Store) load() ([]*Record, error) {
	entries, err := s.dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var records []*Record
	for _, filename := range entries {
		id, ok := strings.CutSuffix(filename, ".json")
		if !ok || !ValidID(id) {
			continue
		}
		data, err := s.read(filename, maxRecord)
		if err != nil {
			return nil, err
		}
		var rec Record
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("decode %s: %w", filename, err)
		}
		if rec.ID != id || rec.Version != 1 || !rec.validStatus() || !validOwner(rec.Owner) || rec.Priority < 0 || !validProjectID(rec.ProjectID) || !validDedupeKey(rec.DedupeKey) {
			return nil, fmt.Errorf("invalid job record %q", filename)
		}
		records = append(records, &rec)
	}
	return records, nil
}

func workspacePath(path string) (string, error) {
	if path == "" || len(path) > 1024 || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("invalid workspace-relative job path %q", path)
	}
	if slices.Contains(strings.Split(path, "/"), "..") {
		return "", fmt.Errorf("disallowed component in job path %q", path)
	}
	cleaned, err := safefs.ValidateRelativePath(path)
	if err != nil {
		return "", fmt.Errorf("invalid workspace-relative job path %q: %w", path, err)
	}
	return cleaned, nil
}

func (s *Store) artifact(path string) (bool, error) {
	index, err := s.indexPath(path)
	return index.Available, err
}
