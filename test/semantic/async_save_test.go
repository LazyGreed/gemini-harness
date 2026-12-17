package semantic_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/semantic"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestAsyncSaveErrorLoggedAndRetriedOnFlush(t *testing.T) {
	root := t.TempDir()
	writeRepoFile(t, root, "go.mod", "module example.com/asyncsave\n\ngo 1.25.0\n")
	writeRepoFile(t, root, "main.go", "package main\nfunc Alpha() {}\n")

	stateDir := t.TempDir()
	statePath := filepath.Join(stateDir, "semantic-index.json")

	logCh := make(chan string, 4)
	idx, err := semantic.NewIndex(semantic.IndexOptions{
		Root:         root,
		StatePath:    statePath,
		SaveDebounce: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	idx.WithLogger(func(format string, args ...any) {
		select {
		case logCh <- fmt.Sprintf(format, args...):
		default:
		}
	})
	defer idx.Close()

	if _, err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// Replace statePath with a non-empty directory so atomic rename fails.
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove statePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(statePath, "blocker"), 0o755); err != nil {
		t.Fatalf("create blocking dir: %v", err)
	}

	// Trigger debounced async save via RefreshPaths.
	writeRepoFile(t, root, "main.go", "package main\nfunc Alpha() {}\nfunc Beta() {}\n")
	if err := idx.RefreshPaths(context.Background(), []string{"main.go"}); err != nil {
		t.Fatalf("RefreshPaths: %v", err)
	}

	logged := testutil.WaitForChan(t, logCh, 2*time.Second, "async save error log")
	if !strings.Contains(logged, "semantic index async save failed") {
		t.Fatalf("unexpected async save log message: %q", logged)
	}

	// Because dirty was restored on failure, Flush must retry and surface the error.
	if err := idx.Flush(); err == nil {
		t.Fatal("expected Flush to fail while statePath is blocked by a directory")
	}

	// Removing the blocker allows Flush to succeed and persist the updated index.
	if err := os.RemoveAll(statePath); err != nil {
		t.Fatalf("remove blocking dir: %v", err)
	}
	if err := idx.Flush(); err != nil {
		t.Fatalf("Flush after unblocking statePath failed: %v", err)
	}
	info, err := os.Stat(statePath)
	if err != nil || info.IsDir() {
		t.Fatalf("expected persisted state file at %s, err=%v info=%v", statePath, err, info)
	}
}
