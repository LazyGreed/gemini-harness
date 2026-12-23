// Package audit records private, bounded JSONL tool-execution audit events
// with length+CRC32C framing, commit-gated durability, and idempotent torn-tail recovery.
package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// Entry represents one tool or lifecycle event in the audit log.
type Entry struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	Tool       string    `json:"tool,omitempty"`
	OK         bool      `json:"ok"`
	DurationMS int64     `json:"duration_ms,omitempty"`
	RespBytes  int       `json:"resp_bytes,omitempty"`
	FrameLen   int       `json:"frame_len,omitempty"`
	CRC32C     string    `json:"crc32c,omitempty"`
}

func frameEntry(entry Entry) ([]byte, error) {
	base := entry
	base.FrameLen = 0
	base.CRC32C = ""
	payload, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	entry.FrameLen = len(payload)
	entry.CRC32C = fmt.Sprintf("%08x", crc32.Checksum(payload, crc32cTable))
	return json.Marshal(entry)
}

// VerifyLine parses and validates a single audit JSONL line.
// Framed lines (with frame_len or crc32c) must match both payload length and CRC32C;
// legacy unframed JSONL lines remain readable for backward compatibility.
func VerifyLine(raw []byte) (Entry, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Entry{}, false
	}
	var entry Entry
	if err := json.Unmarshal(trimmed, &entry); err != nil {
		return Entry{}, false
	}
	if entry.FrameLen == 0 && entry.CRC32C == "" {
		return entry, true
	}
	base := entry
	base.FrameLen = 0
	base.CRC32C = ""
	payload, err := json.Marshal(base)
	if err != nil {
		return Entry{}, false
	}
	if len(payload) != entry.FrameLen {
		return Entry{}, false
	}
	if fmt.Sprintf("%08x", crc32.Checksum(payload, crc32cTable)) != entry.CRC32C {
		return Entry{}, false
	}
	return entry, true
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

// Write appends one framed audit entry, rotating to .1 if maxBytes would be exceeded.
func (a *Log) Write(event, tool string, ok bool, started time.Time, respBytes int) error {
	return a.writeEntry(event, tool, ok, started, respBytes, false)
}

// WriteDurable appends one framed audit entry and fsyncs the file (and directory on rotation)
// for commit-gated lifecycle transitions.
func (a *Log) WriteDurable(event, tool string, ok bool, started time.Time, respBytes int) error {
	return a.writeEntry(event, tool, ok, started, respBytes, true)
}

func (a *Log) writeEntry(event, tool string, ok bool, started time.Time, respBytes int, durable bool) error {
	entry := Entry{
		At:         time.Now().UTC(),
		Event:      event,
		Tool:       tool,
		OK:         ok,
		DurationMS: time.Since(started).Milliseconds(),
		RespBytes:  respBytes,
	}
	line, err := frameEntry(entry)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rotated := false
	created := false
	if info, err := os.Lstat(a.path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return errors.New("tool audit file must be a private regular file")
		}
		if info.Size() > 0 && info.Size()+int64(len(line)+1) > a.maxBytes {
			if err := os.Rename(a.path, a.path+".1"); err != nil {
				return err
			}
			rotated = true
		}
	} else if errors.Is(err, os.ErrNotExist) {
		created = true
	} else {
		return err
	}
	file, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(line, '\n'))
	var syncErr error
	if durable && writeErr == nil {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if durable && (rotated || created) {
		return safefs.SyncDir(filepath.Dir(a.path))
	}
	return nil
}

// Recover scans the active audit log and truncates any torn or checksum-corrupted
// tail frames back to the last intact newline-terminated record. It is idempotent.
func (a *Log) Recover() (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	file, err := os.OpenFile(a.path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return 0, errors.New("tool audit file must be a private regular file")
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return 0, err
	}
	var validEnd int64
	offset := int64(0)
	for offset < int64(len(data)) {
		nl := bytes.IndexByte(data[offset:], '\n')
		if nl < 0 {
			break
		}
		line := data[offset : offset+int64(nl)]
		if len(bytes.TrimSpace(line)) == 0 {
			offset += int64(nl) + 1
			validEnd = offset
			continue
		}
		if _, ok := VerifyLine(line); !ok {
			break
		}
		offset += int64(nl) + 1
		validEnd = offset
	}
	truncated := int64(len(data)) - validEnd
	if truncated <= 0 {
		return 0, nil
	}
	if err := file.Truncate(validEnd); err != nil {
		return 0, err
	}
	if err := file.Sync(); err != nil {
		return 0, err
	}
	return truncated, nil
}

// Recent returns up to limit recent verified audit entries in reverse chronological order.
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
			if entry, ok := VerifyLine([]byte(lines[i])); ok {
				entries = append(entries, entry)
			}
		}
		if len(entries) == limit {
			break
		}
	}
	return entries, nil
}
