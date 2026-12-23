package safefs_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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

func TestWriteFileAtomicCASConcurrentSerialization(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.txt")
	if err := os.WriteFile(target, []byte("base"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp, err := safefs.StampFile(target, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	start := make(chan struct{})
	var okCount atomic.Int32
	var conflictCount atomic.Int32
	var otherErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			<-start
			payload := []byte(fmt.Sprintf("writer-%d", id))
			err := safefs.WriteFileAtomicCAS(target, payload, 0o600, &stamp)
			switch {
			case err == nil:
				okCount.Add(1)
			case errors.Is(err, safefs.ErrConcurrentModification):
				conflictCount.Add(1)
			default:
				otherErr.Store(err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if err := otherErr.Load(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if okCount.Load() != 1 || conflictCount.Load() != workers-1 {
		t.Fatalf("got ok=%d conflict=%d, want ok=1 conflict=%d", okCount.Load(), conflictCount.Load(), workers-1)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "shared.txt" {
		t.Fatalf("unexpected leftover files (no .lock or .tmp-* allowed): %v", entries)
	}
}

func TestWriteFileAtomicNoSync(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "cache.bin")
	if err := safefs.WriteFileAtomicNoSync(target, []byte("v1"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomicNoSync create: %v", err)
	}
	if err := safefs.WriteFileAtomicNoSync(target, []byte("v2-updated"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomicNoSync replace: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "v2-updated" {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, "v2-updated")
	}
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "cache.bin" {
		t.Fatalf("unexpected leftover files: %v", entries)
	}
}
