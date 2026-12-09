package main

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
)

type auditEntry struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	Tool       string    `json:"tool,omitempty"`
	OK         bool      `json:"ok"`
	DurationMS int64     `json:"duration_ms,omitempty"`
	RespBytes  int       `json:"resp_bytes,omitempty"`
}

type auditLog struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
}

func (a *auditLog) write(event, tool string, ok bool, started time.Time, respBytes int) error {
	entry := auditEntry{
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

func (a *auditLog) recent(limit int) ([]auditEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entries := make([]auditEntry, 0, limit)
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
			var entry auditEntry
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

func newAuditLog(cfg config) *auditLog {
	return &auditLog{path: filepath.Join(cfg.appStateDir(), "tool-audit.jsonl"), maxBytes: int64(cfg.AuditMaxBytes)}
}
