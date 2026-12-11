package devtools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestMultiEditCRLFAdaptationAndHint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "win.txt")
	testutil.WriteFile(t, target, "first\r\nsecond\r\nthird\r\n")

	res, err := devtools.ApplyMultiEdit(dir, []devtools.EditSpec{{
		Path:    "win.txt",
		OldText: "first\nsecond",
		NewText: "FIRST\nSECOND",
	}}, false, false)
	if err != nil || !res.OK || res.Count != 1 {
		t.Fatalf("expected CRLF-adapted multi_edit to succeed, got res=%+v err=%v", res, err)
	}
	if got := testutil.ReadFile(t, target); got != "FIRST\r\nSECOND\r\nthird\r\n" {
		t.Fatalf("expected CRLF preserved, got %q", got)
	}

	_, err = devtools.ApplyMultiEdit(dir, []devtools.EditSpec{{
		Path:    "win.txt",
		OldText: "nope1\nnope2",
		NewText: "x",
	}}, false, false)
	if err == nil || !strings.Contains(err.Error(), "CRLF") {
		t.Fatalf("expected CRLF hint on mismatch, got %v", err)
	}
}

func TestMultiEditMaxFileSizeAndBinaryGuard(t *testing.T) {
	dir := t.TempDir()

	// 1. Binary file with NUL byte must be rejected.
	binPath := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(binPath, []byte("hello\x00world"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := devtools.ApplyMultiEdit(dir, []devtools.EditSpec{{
		Path:    "data.bin",
		OldText: "hello",
		NewText: "hi",
	}}, false, false); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected binary file rejection, got %v", err)
	}

	// 2. Oversized file (> 8 MiB) must be rejected.
	bigPath := filepath.Join(dir, "huge.txt")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(compute.MaxFileSize) + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, err := devtools.ApplyMultiEdit(dir, []devtools.EditSpec{{
		Path:    "huge.txt",
		OldText: "a",
		NewText: "b",
	}}, false, false); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized file rejection, got %v", err)
	}
}
