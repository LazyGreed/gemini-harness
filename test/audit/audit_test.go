package audit_test

import (
	"fmt"
	"hash/crc32"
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

func makeFramedRawLine(payload string, insertAfterTrailer bool) string {
	sum := crc32.Checksum([]byte(payload), crc32.MakeTable(crc32.Castagnoli))
	inner := strings.TrimSuffix(strings.TrimPrefix(payload, "{"), "}")
	trailer := fmt.Sprintf(`"frame_len":%d,"crc32c":"%08x"`, len(payload), sum)
	if insertAfterTrailer {
		// Split last field after frame trailer to verify arbitrary key position.
		idx := strings.LastIndex(inner, `,"future_field":`)
		if idx >= 0 {
			return "{" + inner[:idx] + "," + trailer + inner[idx:] + "}"
		}
	}
	return "{" + inner + "," + trailer + "}"
}

func TestAuditVerifyLineAndRecoverForwardCompatibleUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 1<<20)

	// Unknown future field before frame trailer, including nested keys named frame_len/crc32c.
	payload1 := `{"at":"2026-12-23T00:00:00Z","event":"future_one","tool":"shell_exec","ok":true,"future_obj":{"frame_len":999,"crc32c":"deadbeef"},"future_field":"abc"}`
	line1 := makeFramedRawLine(payload1, false)
	if entry, ok := audit.VerifyLine([]byte(line1)); !ok || entry.Event != "future_one" {
		t.Fatalf("VerifyLine rejected valid forward-compatible line1: ok=%v entry=%+v", ok, entry)
	}

	// Unknown future field after frame trailer.
	payload2 := `{"at":"2026-12-23T00:00:01Z","event":"future_two","tool":"file_read","ok":true,"future_field":"xyz"}`
	line2 := makeFramedRawLine(payload2, true)
	if entry, ok := audit.VerifyLine([]byte(line2)); !ok || entry.Event != "future_two" {
		t.Fatalf("VerifyLine rejected valid forward-compatible line2: ok=%v entry=%+v", ok, entry)
	}

	// Tampered future field must fail verification.
	tampered := strings.Replace(line1, `"future_field":"abc"`, `"future_field":"abd"`, 1)
	if _, ok := audit.VerifyLine([]byte(tampered)); ok {
		t.Fatalf("VerifyLine accepted tampered future_field: %s", tampered)
	}

	// Duplicate frame_len and non-object JSON must be rejected.
	dup := strings.Replace(line1, `"frame_len":`, `"frame_len":1,"frame_len":`, 1)
	if _, ok := audit.VerifyLine([]byte(dup)); ok {
		t.Fatalf("VerifyLine accepted duplicate frame_len: %s", dup)
	}
	if _, ok := audit.VerifyLine([]byte("null")); ok {
		t.Fatal("VerifyLine accepted JSON null")
	}

	if err := os.WriteFile(path, []byte(line1+"\n"+line2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	truncated, err := log.Recover()
	if err != nil || truncated != 0 {
		t.Fatalf("Recover truncated forward-compatible entries: truncated=%d err=%v", truncated, err)
	}
	entries, err := log.Recent(10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(entries) != 2 || entries[0].Event != "future_two" || entries[1].Event != "future_one" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
}

func TestAuditRecoverStreamingHandlesLargeValidAndOversizedCorruptLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 16<<20)

	// Valid line > 64 KiB scanner buffer must survive streaming Recover().
	bigTool := strings.Repeat("t", 80<<10)
	bigPayload := fmt.Sprintf(`{"at":"2026-12-23T00:00:00Z","event":"big_valid","tool":%q,"ok":true}`, bigTool)
	bigLine := makeFramedRawLine(bigPayload, false) + "\n"

	// Oversized corrupt tail > 1 MiB must be truncated cleanly back to validEnd.
	oversized := strings.Repeat("x", (1<<20)+128) + "\n"
	if err := os.WriteFile(path, []byte(bigLine+oversized), 0o600); err != nil {
		t.Fatal(err)
	}

	truncated, err := log.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if truncated != int64(len(oversized)) {
		t.Fatalf("Recover truncated %d bytes, want %d", truncated, len(oversized))
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != bigLine {
		t.Fatalf("recovered file mismatch: len=%d want=%d", len(got), len(bigLine))
	}
}
