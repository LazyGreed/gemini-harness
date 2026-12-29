package audit_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
)

type readStep struct {
	data []byte
	err  error
}

type scriptedReader struct {
	steps []readStep
	calls int
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if r.calls >= len(r.steps) {
		return 0, io.EOF
	}
	step := r.steps[r.calls]
	r.calls++
	n := copy(p, step.data)
	return n, step.err
}

func makeFullLineChunks(char byte, count int) []readStep {
	chunk := bytes.Repeat([]byte{char}, 64<<10)
	steps := make([]readStep, count)
	for i := range steps {
		steps[i] = readStep{data: chunk}
	}
	return steps
}

func TestScanVerifiedFile(t *testing.T) {
	dir := t.TempDir()

	missing := filepath.Join(dir, "absent", "tool-audit.jsonl")
	called := 0
	skipped, err := audit.ScanVerifiedFile(missing, func(_ audit.Entry, _ []byte) { called++ })
	if err != nil || skipped != 0 || called != 0 {
		t.Fatalf("missing file = (skipped=%d, called=%d, err=%v), want (0, 0, nil)", skipped, called, err)
	}
	if _, statErr := os.Stat(filepath.Dir(missing)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ScanVerifiedFile created missing dir (statErr=%v)", statErr)
	}

	path := filepath.Join(dir, "tool-audit.jsonl")
	log := audit.New(path, 16<<20)
	if err := log.WriteEntry(audit.Entry{
		At:        time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC),
		Event:     "call",
		Tool:      "file_read",
		OK:        true,
		RespBytes: 128,
	}); err != nil {
		t.Fatal(err)
	}

	oversizedExactFrag := `{"at":"2026-12-28T01:00:01Z","event":"huge_frag","tool":"` + strings.Repeat("a", (1<<20)+32) + `","ok":true}` + "\n"
	legacyWithTokens := `{"at":"2026-12-28T01:00:02Z","event":"legacy","tool":"file_search","ok":true,"tokens":42}` + "\n"
	oversizedMultiBuf := `{"at":"2026-12-28T01:00:03Z","event":"huge_multi","tool":"` + strings.Repeat("b", (1<<20)+(128<<10)) + `","ok":true}` + "\n"
	corruptLine := `{"at":"2026-12-28T01:00:04Z","event":"bad","ok":true,"frame_len":1,"crc32c":"deadbeef"}` + "\n"
	validFramedAfterMulti := makeFramedRawLine(`{"at":"2026-12-28T01:00:05Z","event":"framed_ok","tool":"shell_exec","ok":true,"future_field":"keep"}`, false) + "\n"
	oversizedEOF := `{"at":"2026-12-28T01:00:06Z","event":"huge_eof","tool":"` + strings.Repeat("c", (1<<20)+16) + `","ok":true}`

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(oversizedExactFrag + legacyWithTokens + oversizedMultiBuf + corruptLine + validFramedAfterMulti + oversizedEOF); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	type seenRecord struct {
		entry  audit.Entry
		tokens int64
	}
	var seen []seenRecord
	skipped, err = audit.ScanVerifiedFile(path, func(entry audit.Entry, raw []byte) {
		var extra struct {
			Tokens int64 `json:"tokens"`
		}
		if err := json.Unmarshal(raw, &extra); err != nil {
			t.Errorf("unmarshal raw callback bytes: %v", err)
		}
		seen = append(seen, seenRecord{entry: entry, tokens: extra.Tokens})
	})
	if err != nil {
		t.Fatalf("ScanVerifiedFile: %v", err)
	}
	if skipped != 4 {
		t.Fatalf("skipped = %d, want 4", skipped)
	}
	if len(seen) != 3 {
		t.Fatalf("len(seen) = %d, want 3: %+v", len(seen), seen)
	}
	if seen[0].entry.Tool != "file_read" || seen[1].entry.Tool != "file_search" || seen[1].tokens != 42 || seen[2].entry.Event != "framed_ok" {
		t.Fatalf("unexpected records from ScanVerifiedFile: %+v", seen)
	}

	// nil callback still counts skipped lines without panicking.
	skippedNil, err := audit.ScanVerifiedFile(path, nil)
	if err != nil || skippedNil != 4 {
		t.Fatalf("ScanVerifiedFile(nil) = (%d, %v), want (4, nil)", skippedNil, err)
	}

	badPerm := filepath.Join(dir, "public.jsonl")
	if err := os.WriteFile(badPerm, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.ScanVerifiedFile(badPerm, nil); err == nil || !strings.Contains(err.Error(), "private regular file") {
		t.Fatalf("expected private regular file error for 0644 file, got %v", err)
	}

	linkPath := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(path, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.ScanVerifiedFile(linkPath, nil); err == nil {
		t.Fatal("expected symlink rejection error")
	}
}

func TestScanVerifiedReaderErrorAndDrainSemantics(t *testing.T) {
	t.Run("nil reader rejected", func(t *testing.T) {
		if _, err := audit.ScanVerifiedReader(nil, nil); err == nil {
			t.Fatal("expected error for nil reader")
		}
	})

	t.Run("non-EOF error on oversized final fragment returns immediately without draining", func(t *testing.T) {
		sentinel := errors.New("injected disk read failure")
		validAfter := `{"at":"2026-12-28T02:00:00Z","event":"after","tool":"file_read","ok":true}` + "\n"
		steps := makeFullLineChunks('x', 16)
		steps = append(steps,
			readStep{data: []byte("z"), err: sentinel},
			readStep{data: []byte(validAfter)},
		)
		r := &scriptedReader{steps: steps}

		called := 0
		_, err := audit.ScanVerifiedReader(r, func(_ audit.Entry, _ []byte) { called++ })
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want wrapped %v", err, sentinel)
		}
		if r.calls != 17 {
			t.Fatalf("Read calls = %d, want 17 (0 extra reads after non-EOF error)", r.calls)
		}
		if called != 0 {
			t.Fatalf("callback invoked %d times, want 0", called)
		}
	})

	t.Run("EOF during drain breaks immediately without extra reads", func(t *testing.T) {
		validAfter := `{"at":"2026-12-28T02:00:00Z","event":"unreachable","tool":"file_read","ok":true}` + "\n"
		// 17 full 64 KiB chunks push the line past 1 MiB via ErrBufferFull and trigger drain.
		steps := makeFullLineChunks('y', 17)
		steps = append(steps,
			readStep{data: []byte("tail"), err: io.EOF},
			readStep{data: []byte(validAfter)},
		)
		r := &scriptedReader{steps: steps}

		called := 0
		skipped, err := audit.ScanVerifiedReader(r, func(_ audit.Entry, _ []byte) { called++ })
		if err != nil {
			t.Fatalf("ScanVerifiedReader: %v", err)
		}
		if skipped != 1 {
			t.Fatalf("skipped = %d, want 1", skipped)
		}
		if r.calls != 18 {
			t.Fatalf("Read calls = %d, want 18 (0 extra reads after EOF during drain)", r.calls)
		}
		if called != 0 {
			t.Fatalf("callback invoked %d times, want 0", called)
		}
	})

	t.Run("newline-terminated oversized line preserves following valid line", func(t *testing.T) {
		validAfter := `{"at":"2026-12-28T02:00:01Z","event":"survived","tool":"shell_exec","ok":true,"tokens":7}` + "\n"
		steps := makeFullLineChunks('w', 16)
		steps = append(steps, readStep{data: []byte("oversized-end\n" + validAfter), err: io.EOF})
		r := &scriptedReader{steps: steps}

		var got []audit.Entry
		skipped, err := audit.ScanVerifiedReader(r, func(entry audit.Entry, _ []byte) {
			got = append(got, entry)
		})
		if err != nil {
			t.Fatalf("ScanVerifiedReader: %v", err)
		}
		if skipped != 1 {
			t.Fatalf("skipped = %d, want 1", skipped)
		}
		if len(got) != 1 || got[0].Event != "survived" || got[0].Tool != "shell_exec" {
			t.Fatalf("got = %+v, want single survived shell_exec entry", got)
		}
	})
}
