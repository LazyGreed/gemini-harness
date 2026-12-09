//go:build linux

package compute_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func assertNoOrphan(t *testing.T, name string) {
	t.Helper()
	testutil.AssertNever(t, 500*time.Millisecond, "descendant survived cancellation", func() bool {
		_, err := os.Stat(name)
		return !errors.Is(err, os.ErrNotExist)
	})
}

func TestSandboxCommandContextCancelKillsProcessGroup(t *testing.T) {
	e := engine(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd, err := e.Command(ctx, compute.Request{Command: "touch ready; (sleep 0.35; touch orphaned) & wait"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	compute.ReleaseCommandFiles(cmd)
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	})
	testutil.WaitForFile(t, filepath.Join(e.Root(), "ready"), 3*time.Second)
	cancel()
	_ = cmd.Wait()
	waited = true
	assertNoOrphan(t, filepath.Join(e.Root(), "orphaned"))
}

func TestHostCommandContextCancelKillsProcessGroup(t *testing.T) {
	e := engine(t, func(c *compute.Config) { c.ExecutionMode = "host" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd, err := e.Command(ctx, compute.Request{Command: "touch ready; (sleep 0.35; touch orphaned) & wait"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	})
	testutil.WaitForFile(t, filepath.Join(e.Root(), "ready"), 3*time.Second)
	cancel()
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("expected canceled host command exit, got %v", err)
	}
	waited = true
	assertNoOrphan(t, filepath.Join(e.Root(), "orphaned"))
}
