//go:build linux

package compute_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func TestAtomicWriteStagesInParentWithoutHarnessDir(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	eng, err := compute.New(compute.Config{Root: root, ExecutionMode: "sandbox"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// Move .harness aside so any attempt to stage inside .harness fails with ENOENT
	// (works even when tests run as root where chmod 0500 would be bypassed).
	harnessDir := filepath.Join(root, ".harness")
	harnessAside := filepath.Join(parent, "harness-aside")
	if err := os.Rename(harnessDir, harnessAside); err != nil {
		t.Fatalf("move .harness aside: %v", err)
	}
	defer func() {
		_ = os.Rename(harnessAside, harnessDir)
	}()

	ctx := context.Background()
	subDir := filepath.Join(root, "sub")
	if _, err := eng.Call(ctx, "file_write", map[string]any{
		"path":    "sub/doc.txt",
		"content": "alpha\nbeta\n",
	}); err != nil {
		t.Fatalf("file_write create without .harness failed: %v", err)
	}
	if _, err := eng.Call(ctx, "file_edit", map[string]any{
		"path":     "sub/doc.txt",
		"old_text": "beta",
		"new_text": "gamma",
	}); err != nil {
		t.Fatalf("file_edit replace without .harness failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(subDir, "doc.txt"))
	if err != nil || string(got) != "alpha\ngamma\n" {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, "alpha\ngamma\n")
	}

	entries, err := os.ReadDir(subDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "doc.txt" {
		t.Fatalf("unexpected stray files in target dir: %v", entries)
	}
}

func TestAtomicWriteConcurrentEnginesSerializeCleanly(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	engA, err := compute.New(compute.Config{Root: root, ExecutionMode: "sandbox"})
	if err != nil {
		t.Fatalf("New A: %v", err)
	}
	defer engA.Close()
	engB, err := compute.New(compute.Config{Root: root, ExecutionMode: "sandbox"})
	if err != nil {
		t.Fatalf("New B: %v", err)
	}
	defer engB.Close()

	ctx := context.Background()
	if _, err := engA.Call(ctx, "file_write", map[string]any{
		"path":    "shared.txt",
		"content": "initial\n",
	}); err != nil {
		t.Fatal(err)
	}

	const writers = 8
	start := make(chan struct{})
	var succeeded atomic.Int32
	var wg sync.WaitGroup
	wg.Add(writers)
	for i := range writers {
		eng := engA
		if i%2 == 1 {
			eng = engB
		}
		go func(e *compute.Engine, idx int) {
			defer wg.Done()
			<-start
			_, err := e.Call(ctx, "file_edit", map[string]any{
				"path":     "shared.txt",
				"old_text": "initial",
				"new_text": strings.Repeat("x", idx+1),
			})
			if err == nil {
				succeeded.Add(1)
			}
		}(eng, i)
	}
	close(start)
	wg.Wait()

	if succeeded.Load() != 1 {
		t.Fatalf("expected exactly 1 winning concurrent edit, got %d", succeeded.Load())
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".compute-write-") || strings.HasSuffix(entry.Name(), ".lock") {
			t.Fatalf("unexpected stray temp/lock file: %s", entry.Name())
		}
	}
}
