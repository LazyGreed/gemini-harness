// Package audit records private, bounded JSONL tool-execution audit events.
package audit

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

// Entry represents one tool or lifecycle event in the audit log.
type Entry struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	Tool       string    `json:"tool,omitempty"`
	OK         bool      `json:"ok"`
	DurationMS int64     `json:"duration_ms,omitempty"`
	RespBytes  int       `json:"resp_bytes,omitempty"`
}

// Log writes and rotates a 0600 JSONL audit log safely.
type Log struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
}

// New creates an audit log at path rotating when size exceeds maxBytes.
func New(path string, maxBytes int64) *Log {
	return &Log{path: path, maxBytes: maxBytes}
}

// NewForConfig creates an audit log inside cfg.AppStateDir().
func NewForConfig(cfg config.Config) *Log {
	return New(filepath.Join(cfg.AppStateDir(), "tool-audit.jsonl"), int64(cfg.AuditMaxBytes))
}

// Path returns the active audit log file path.
func (a *Log) Path() string {
	return a.path
}

// Write appends one audit entry, rotating to .1 if maxBytes would be exceeded.
func (a *Log) Write(event, tool string, ok bool, started time.Time, respBytes int) error {
	entry := Entry{
		At:         time.Now().UTC(),
		Event:      event,
		Tool:       tool,
		OK:         ok,
		DurationMS: time.Since(started).Milliseconds(),
		RespBytes:  respBytes,
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if info, err := os.Lstat(a.path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return errors.New("tool audit file must be a private regular file")
		}
		if info.Size() > 0 && info.Size()+int64(len(line)+1) > a.maxBytes {
			if err := os.Rename(a.path, a.path+".1"); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	return errors.Join(err, file.Close())
}

// Recent returns up to limit recent audit entries in reverse chronological order.
func (a *Log) Recent(limit int) ([]Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entries := make([]Entry, 0, limit)
	for _, path := range []string{a.path, a.path + ".1"} {
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return entries, err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			file.Close()
			return entries, errors.New("tool audit file must be a private regular file")
		}
		start := max(0, info.Size()-(64<<10))
		data, err := io.ReadAll(io.NewSectionReader(file, start, info.Size()-start))
		file.Close()
		if err != nil {
			return entries, err
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		for i := len(lines) - 1; i >= 0 && len(entries) < limit; i-- {
			var entry Entry
			if json.Unmarshal([]byte(lines[i]), &entry) == nil {
				entries = append(entries, entry)
			}
		}
		if len(entries) == limit {
			break
		}
	}
	return entries, nil
}
