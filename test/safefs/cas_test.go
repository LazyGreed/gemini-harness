package safefs_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

func TestWriteFileAtomicCASMatchingStamp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp, err := safefs.StampFile(target, 1<<20)
	if err != nil {
		t.Fatalf("StampFile: %v", err)
	}
	if !stamp.Existed || stamp.SHA256 == ([32]byte{}) {
		t.Fatalf("expected populated stamp, got %+v", stamp)
	}
	if err := safefs.WriteFileAtomicCAS(target, []byte("updated"), 0o600, &stamp); err != nil {
		t.Fatalf("WriteFileAtomicCAS matching stamp failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "updated" {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, "updated")
	}
}

func TestWriteFileAtomicCASRejectsSameSizeSameMtimeModification(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	origInfo, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := safefs.StampFile(target, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	// Overwrite in place with same size and restore original mtime to defeat naive stat checks.
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("world"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	err = safefs.WriteFileAtomicCAS(target, []byte("stale"), 0o600, &stamp)
	if !errors.Is(err, safefs.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "world" {
		t.Fatalf("concurrent write was clobbered: got %q (err=%v)", string(got), err)
	}
}

func TestWriteFileAtomicCASRejectsReplacedInode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(target, []byte("same-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp, err := safefs.StampFile(target, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// Replace inode via rename with identical bytes.
	replacement := filepath.Join(dir, "replacement.txt")
	if err := os.WriteFile(replacement, []byte("same-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, target); err != nil {
		t.Fatal(err)
	}

	err = safefs.WriteFileAtomicCAS(target, []byte("stale"), 0o600, &stamp)
	if !errors.Is(err, safefs.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification on replaced inode, got %v", err)
	}
}

func TestWriteFileAtomicCASAbsentTargetExclusive(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "fresh.txt")
	absent := safefs.FileStamp{Existed: false}

	if err := safefs.WriteFileAtomicCAS(target, []byte("first"), 0o600, &absent); err != nil {
		t.Fatalf("first exclusive create failed: %v", err)
	}
	err := safefs.WriteFileAtomicCAS(target, []byte("second"), 0o600, &absent)
	if !errors.Is(err, safefs.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification on second exclusive create, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "first" {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, "first")
	}
}
