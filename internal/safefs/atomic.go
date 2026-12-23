package safefs

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

type pathLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	pathLocksMu sync.Mutex
	pathLocks   = make(map[string]*pathLockEntry)
)

// LockPath serializes concurrent in-process writers targeting the same canonical
// path without creating stray .lock files inside user repositories or workspaces.
// Cross-process coordination remains the caller's responsibility (for example,
// dedicated advisory locks on harness-owned state stores).
func LockPath(path string) func() {
	key := canonicalLockKey(path)
	pathLocksMu.Lock()
	entry, ok := pathLocks[key]
	if !ok {
		entry = &pathLockEntry{}
		pathLocks[key] = entry
	}
	entry.refs++
	pathLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		pathLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(pathLocks, key)
		}
		pathLocksMu.Unlock()
	}
}

func canonicalLockKey(path string) string {
	cleaned := filepath.Clean(path)
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	dir := filepath.Dir(cleaned)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(cleaned))
	}
	return cleaned
}

// ErrConcurrentModification indicates the destination file changed (inode, link count,
// existence, or SHA-256 digest) between read and atomic replacement.
var ErrConcurrentModification = errors.New("destination changed before replacement")

// FileStamp captures a file's identity (device, inode) and SHA-256 digest for
// compare-and-swap (CAS) atomic replacements.
type FileStamp struct {
	Existed  bool
	HasInode bool
	Dev      uint64
	Ino      uint64
	SHA256   [32]byte
}

// StampFromData builds a FileStamp from already-loaded file metadata and bytes.
func StampFromData(info os.FileInfo, data []byte) FileStamp {
	if info == nil {
		return FileStamp{Existed: false}
	}
	dev, ino, _, hasInode := fileDevIno(info)
	return FileStamp{
		Existed:  true,
		HasInode: hasInode,
		Dev:      dev,
		Ino:      ino,
		SHA256:   sha256.Sum256(data),
	}
}

// StampFile inspects path without following symlinks and computes its FileStamp.
// A missing path returns FileStamp{Existed: false}, nil.
func StampFile(path string, maxBytes int64) (FileStamp, error) {
	if strings.ContainsRune(path, 0) || strings.TrimSpace(path) == "" {
		return FileStamp{}, fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	f, err := openNoFollowRO(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileStamp{Existed: false}, nil
		}
		return FileStamp{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return FileStamp{}, err
	}
	if !info.Mode().IsRegular() {
		return FileStamp{}, fmt.Errorf("%w: %q is not a regular file", ErrInvalidPath, path)
	}
	dev, ino, nlink, hasInode := fileDevIno(info)
	if hasInode && nlink != 1 {
		return FileStamp{}, fmt.Errorf("%w: %q is hardlinked", ErrConcurrentModification, path)
	}

	h := sha256.New()
	if maxBytes > 0 {
		n, copyErr := io.Copy(h, io.LimitReader(f, maxBytes+1))
		if copyErr != nil {
			return FileStamp{}, copyErr
		}
		if n > maxBytes {
			return FileStamp{}, fmt.Errorf("safefs: file %q exceeds %d bytes", path, maxBytes)
		}
	} else {
		if _, copyErr := io.Copy(h, f); copyErr != nil {
			return FileStamp{}, copyErr
		}
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return FileStamp{
		Existed:  true,
		HasInode: hasInode,
		Dev:      dev,
		Ino:      ino,
		SHA256:   sum,
	}, nil
}

// Matches reports whether current satisfies expected's identity and digest.
func (s FileStamp) Matches(current FileStamp) bool {
	if s.Existed != current.Existed {
		return false
	}
	if !s.Existed {
		return true
	}
	if s.HasInode && current.HasInode && (s.Dev != current.Dev || s.Ino != current.Ino) {
		return false
	}
	return s.SHA256 == current.SHA256
}

// WriteFileAtomic writes data to path atomically via a temporary file in the same
// directory, setting mode, syncing file contents, renaming, and syncing the parent directory.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	return WriteFileAtomicCAS(path, data, mode, nil)
}

// WriteFileAtomicNoSync writes data to path atomically via a temporary file in the same
// directory and atomic rename, skipping f.Sync() and SyncDir(dir). Use only for
// rebuildable local caches; credentials, config, and audit state must use WriteFileAtomic.
func WriteFileAtomicNoSync(path string, data []byte, mode os.FileMode) error {
	return writeFileAtomic(path, data, mode, nil, false)
}

// WriteFileAtomicCAS writes data to path atomically only if the current target matches
// expected (inode + SHA-256 for existing files, or exclusive link creation for absent files).
// When expected is nil, it performs an unconditional durable atomic write.
// Concurrent in-process CAS writes to the same canonical path are serialized via LockPath
// without creating stray .lock files inside user repositories.
func WriteFileAtomicCAS(path string, data []byte, mode os.FileMode, expected *FileStamp) error {
	return writeFileAtomic(path, data, mode, expected, true)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode, expected *FileStamp, sync bool) error {
	if strings.ContainsRune(path, 0) || strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	cleaned := filepath.Clean(path)
	dir := filepath.Dir(cleaned)

	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if n, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	} else if n != len(data) {
		_ = f.Close()
		return io.ErrShortWrite
	}
	if sync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}

	if sync || expected != nil {
		unlock := LockPath(cleaned)
		defer unlock()
	}

	if expected != nil {
		if !expected.Existed {
			if err := os.Link(tmpPath, cleaned); err != nil {
				if errors.Is(err, os.ErrExist) {
					return ErrConcurrentModification
				}
				return err
			}
			_ = os.Remove(tmpPath)
			cleanup = false
			if sync {
				return SyncDir(dir)
			}
			return nil
		}
		current, err := StampFile(cleaned, 0)
		if err != nil {
			if errors.Is(err, ErrConcurrentModification) {
				return err
			}
			return fmt.Errorf("%w: %v", ErrConcurrentModification, err)
		}
		if !expected.Matches(current) {
			return ErrConcurrentModification
		}
	}

	dirFD, dErr := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if dErr != nil {
		return dErr
	}
	defer unix.Close(dirFD)
	if err := unix.Renameat(dirFD, filepath.Base(tmpPath), dirFD, filepath.Base(cleaned)); err != nil {
		return err
	}
	cleanup = false
	if sync {
		return SyncDir(dir)
	}
	return nil
}

// SyncDir flushes directory metadata changes to disk.
func SyncDir(dirPath string) error {
	d, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	return errors.Join(syncErr, closeErr)
}

// RemoveFileNoFollow unlinks path via dirfd-anchored unlinkat without following
// symlinks on the parent directory or leaf name.
func RemoveFileNoFollow(path string) error {
	if strings.ContainsRune(path, 0) || strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	cleaned := filepath.Clean(path)
	dirFD, err := unix.Open(filepath.Dir(cleaned), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)
	return unix.Unlinkat(dirFD, filepath.Base(cleaned), 0)
}
