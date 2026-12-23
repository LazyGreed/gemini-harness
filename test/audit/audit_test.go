package audit_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
)

func TestAuditWriteRotateAndRecent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 500)
	for i := 0; i < 6; i++ {
		if err := log.Write("tool_request", "file_read", true, time.Now(), 42); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("audit file perm = %o, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("expected rotated audit file .1: %v", err)
	}
	entries, err := log.Recent(5)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(entries) != 5 {
		t.Fatalf("expected 5 recent entries across rotated logs, got %d", len(entries))
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := log.Write("tool_request", "file_read", true, time.Now(), 1); err == nil || !strings.Contains(err.Error(), "private regular file") {
		t.Fatalf("expected private regular file error for 0644 audit file, got %v", err)
	}
}

func TestAuditFramingVerifyAndWriteDurable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 1<<20)
	if err := log.WriteDurable("jobs_unclean_auto_recovered", "job_manager", true, time.Now(), 12); err != nil {
		t.Fatalf("WriteDurable: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(raw))
	entry, ok := audit.VerifyLine([]byte(line))
	if !ok {
		t.Fatalf("VerifyLine failed on intact framed line: %s", line)
	}
	if entry.FrameLen <= 0 || len(entry.CRC32C) != 8 {
		t.Fatalf("expected populated frame_len and 8-hex crc32c, got %+v", entry)
	}

	// Tampering with payload must fail CRC32C verification.
	tampered := strings.Replace(line, `"ok":true`, `"ok":false`, 1)
	if _, ok := audit.VerifyLine([]byte(tampered)); ok {
		t.Fatalf("VerifyLine accepted tampered payload: %s", tampered)
	}

	// Legacy unframed JSONL remains readable.
	legacy := `{"at":"2026-12-21T00:00:00Z","event":"tool_request","tool":"file_read","ok":true}`
	if _, ok := audit.VerifyLine([]byte(legacy)); !ok {
		t.Fatal("VerifyLine rejected valid legacy unframed JSONL")
	}
}

func TestAuditRecoverTruncatesTornTailIdempotently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 1<<20)
	if err := log.WriteDurable("event_one", "tool_a", true, time.Now(), 10); err != nil {
		t.Fatal(err)
	}
	if err := log.WriteDurable("event_two", "tool_b", true, time.Now(), 20); err != nil {
		t.Fatal(err)
	}
	// Append a torn partial write (no trailing newline / broken JSON).
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	torn := `{"at":"2026-12-21T00:00:00Z","event":"torn_crash`
	if _, err := f.WriteString(torn); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	truncated, err := log.Recover()
	if err != nil {
		t.Fatalf("Recover first call: %v", err)
	}
	if truncated != int64(len(torn)) {
		t.Fatalf("Recover truncated %d bytes, want %d", truncated, len(torn))
	}

	// Second Recover() must be a no-op (idempotent).
	truncated2, err := log.Recover()
	if err != nil || truncated2 != 0 {
		t.Fatalf("Recover second call: truncated=%d err=%v, want 0, nil", truncated2, err)
	}

	entries, err := log.Recent(10)
	if err != nil {
		t.Fatalf("Recent after Recover: %v", err)
	}
	if len(entries) != 2 || entries[0].Event != "event_two" || entries[1].Event != "event_one" {
		t.Fatalf("unexpected entries after Recover: %+v", entries)
	}
}

func TestAuditRecoverSkipsBlankLinesWithoutTruncating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 1<<20)
	if err := log.WriteDurable("event_one", "tool_a", true, time.Now(), 10); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n   \t\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := log.WriteDurable("event_two", "tool_b", true, time.Now(), 20); err != nil {
		t.Fatal(err)
	}

	truncated, err := log.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if truncated != 0 {
		t.Fatalf("Recover truncated %d bytes on stray blank lines, want 0", truncated)
	}
	entries, err := log.Recent(10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(entries) != 2 || entries[0].Event != "event_two" || entries[1].Event != "event_one" {
		t.Fatalf("blank line caused Recover to drop valid entries: %+v", entries)
	}
}
