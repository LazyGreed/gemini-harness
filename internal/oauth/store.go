package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// DurabilityError indicates a state write was published via rename, but parent directory fsync could not be confirmed.
type DurabilityError struct{ Err error }

func (e DurabilityError) Error() string {
	return "OAuth directory durability unconfirmed: " + e.Err.Error()
}

func (e DurabilityError) Unwrap() error { return e.Err }

// IsUncertainDurability reports whether err is a DurabilityError.
func IsUncertainDurability(err error) bool {
	var target DurabilityError
	return errors.As(err, &target)
}

// ConfirmDirectory fsyncs dir up to three times before returning a DurabilityError.
func ConfirmDirectory(dir *os.File, syncDir func(*os.File) error) error {
	if syncDir == nil {
		syncDir = (*os.File).Sync
	}
	var err error
	for range 3 {
		if err = syncDir(dir); err == nil {
			return nil
		}
	}
	return DurabilityError{Err: err}
}

// LockRootFile acquires an exclusive non-blocking flock (with context polling) on lockName inside root.
func LockRootFile(ctx context.Context, root *os.Root, lockName string) (func(), error) {
	f, err := root.OpenFile(lockName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	}
	_ = f.Close()
	return nil, err
}

// LockFile opens the parent directory with os.OpenRoot and acquires an exclusive flock on lockPath.
func LockFile(ctx context.Context, lockPath string) (func(), error) {
	dir := filepath.Dir(lockPath)
	base := filepath.Base(lockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	unlock, err := LockRootFile(ctx, root, base)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return func() {
		unlock()
		_ = root.Close()
	}, nil
}

// ReadJSONRoot reads and unmarshals JSON from name inside root with O_NOFOLLOW, regular-file, mode, and size checks.
func ReadJSONRoot(root *os.Root, name string, dest any, secret bool, max int64) error {
	_, err := ReadJSONRootWithInfo(root, name, dest, secret, max)
	return err
}

// ReadJSONRootWithInfo reads JSON from name inside root and returns the verified os.FileInfo from the opened descriptor.
func ReadJSONRootWithInfo(root *os.Root, name string, dest any, secret bool, max int64) (os.FileInfo, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (secret && info.Mode().Perm()&0077 != 0) {
		return nil, fmt.Errorf("invalid permissions or file type for %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max || !json.Valid(data) {
		return nil, fmt.Errorf("invalid or oversized JSON in %s", name)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return nil, fmt.Errorf("invalid JSON structure in %s", name)
	}
	return info, nil
}

// WriteBytesRoot atomically writes raw bytes to name inside dirName of root using a unique temp file, fsync, rename, and dir fsync.
func WriteBytesRoot(root *os.Root, dirName, name string, raw []byte, mode os.FileMode, syncDir func(*os.File) error) error {
	dir, err := root.Open(dirName)
	if err != nil {
		return err
	}
	defer dir.Close()
	tmp := ".tmp-" + RandomToken(12)
	if dirName != "." && dirName != "" {
		tmp = dirName + "/" + tmp
	}
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, writeErr := f.Write(raw)
	syncErr := f.Sync()
	if err := errors.Join(writeErr, syncErr, f.Close()); err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	if err := ConfirmDirectory(dir, syncDir); err != nil {
		slog.Warn("OAuth state published with unconfirmed directory durability", "file", name, "error", err)
		return err
	}
	return nil
}

// EncodedJSONSize returns the serialized byte length of data using the same JSON encoder as WriteJSONRoot.
func EncodedJSONSize(data any) (int64, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(data); err != nil {
		return 0, err
	}
	return int64(encoded.Len()), nil
}

// WriteJSONRoot encodes data as JSON (bounded by max) and publishes it atomically inside root.
func WriteJSONRoot(root *os.Root, dirName, name string, data any, max int64, syncDir func(*os.File) error) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(data); err != nil {
		return err
	}
	if int64(encoded.Len()) > max {
		return errors.New("OAuth state store limit reached")
	}
	return WriteBytesRoot(root, dirName, name, encoded.Bytes(), 0600, syncDir)
}

// ReadJSONFile reads JSON from path via os.OpenRoot(filepath.Dir(path)).
func ReadJSONFile(path string, dest any, secret bool, max int64) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return ReadJSONRoot(root, base, dest, secret, max)
}

// WriteBytesAtomic creates the parent directory if needed and atomically writes raw bytes to path.
func WriteBytesAtomic(path string, raw []byte, dirMode, fileMode os.FileMode, syncDir func(*os.File) error) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return WriteBytesRoot(root, ".", base, raw, fileMode, syncDir)
}

// WriteJSONAtomic creates the parent directory if needed and atomically writes JSON to path.
func WriteJSONAtomic(path string, data any, max int64, syncDir func(*os.File) error) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return WriteJSONRoot(root, ".", base, data, max, syncDir)
}
