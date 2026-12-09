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
	log := audit.New(path, 350)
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
