package safefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type backupEntry struct {
	path    string
	existed bool
	mode    os.FileMode
	data    []byte
}

// BackupSet captures pre-edit file snapshots and restores them in reverse order on rollback.
type BackupSet struct {
	seen    map[string]struct{}
	entries []backupEntry
}

// NewBackupSet creates an empty BackupSet for tracking multi-file edits.
func NewBackupSet() *BackupSet {
	return &BackupSet{
		seen: make(map[string]struct{}),
	}
}

// Snapshot records the current state (existence, permissions, content) of each path
// that has not yet been snapshotted in this set.
func (b *BackupSet) Snapshot(paths ...string) error {
	for _, raw := range paths {
		cleaned := filepath.Clean(raw)
		if _, ok := b.seen[cleaned]; ok {
			continue
		}
		info, err := os.Lstat(cleaned)
		if errors.Is(err, os.ErrNotExist) {
			b.seen[cleaned] = struct{}{}
			b.entries = append(b.entries, backupEntry{path: cleaned, existed: false})
			continue
		}
		if err != nil {
			return fmt.Errorf("safefs: snapshot %s: %w", cleaned, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, cleaned)
		}
		data, err := ReadFileNoFollow(cleaned, 0)
		if err != nil {
			return fmt.Errorf("safefs: snapshot %s: %w", cleaned, err)
		}
		b.seen[cleaned] = struct{}{}
		b.entries = append(b.entries, backupEntry{
			path:    cleaned,
			existed: true,
			mode:    info.Mode().Perm(),
			data:    data,
		})
	}
	return nil
}

// WriteAtomic snapshots path if not already recorded, then writes data atomically with mode.
func (b *BackupSet) WriteAtomic(path string, data []byte, mode os.FileMode) error {
	if err := b.Snapshot(path); err != nil {
		return err
	}
	return WriteFileAtomic(path, data, mode)
}

// Restore reverts all snapshotted files in reverse order, joining any restore errors.
func (b *BackupSet) Restore() error {
	var errs []error
	for i := len(b.entries) - 1; i >= 0; i-- {
		entry := b.entries[i]
		if !entry.existed {
			if err := os.Remove(entry.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", entry.path, err))
			}
			continue
		}
		if err := WriteFileAtomic(entry.path, entry.data, entry.mode); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", entry.path, err))
		}
	}
	return errors.Join(errs...)
}

// Paths returns a copy of the snapshotted paths in capture order.
func (b *BackupSet) Paths() []string {
	out := make([]string, len(b.entries))
	for i, e := range b.entries {
		out[i] = e.path
	}
	return out
}

// WriteFileWithBackup snapshots path, writes data atomically with mode, and returns
// a restore function that reverts path to its prior state (or removes it if newly created).
func WriteFileWithBackup(path string, data []byte, mode os.FileMode) (func() error, error) {
	bs := NewBackupSet()
	if err := bs.WriteAtomic(path, data, mode); err != nil {
		return nil, err
	}
	return bs.Restore, nil
}
