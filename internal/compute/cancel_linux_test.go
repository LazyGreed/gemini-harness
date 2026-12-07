//go:build linux

package compute

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func waitForPath(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(name); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("command never created %s", name)
}

func assertNoOrphan(t *testing.T, name string) {
	t.Helper()
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descendant survived cancellation: %v", err)
	}
}

func TestSandboxCommandContextCancelKillsProcessGroup(t *testing.T) {
	e := engine(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd, err := e.Command(ctx, Request{Command: "touch ready; (sleep 2; touch orphaned) & wait"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ReleaseCommandFiles(cmd)
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	})
	waitForPath(t, filepath.Join(e.cfg.Root, "ready"))
	cancel()
	_ = cmd.Wait()
	waited = true
	assertNoOrphan(t, filepath.Join(e.cfg.Root, "orphaned"))
}

func TestHostCommandContextCancelKillsProcessGroup(t *testing.T) {
	e := engine(t, func(c *Config) { c.ExecutionMode = "host" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd, err := e.Command(ctx, Request{Command: "touch ready; (sleep 2; touch orphaned) & wait"})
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
	waitForPath(t, filepath.Join(e.cfg.Root, "ready"))
	cancel()
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("expected canceled host command exit, got %v", err)
	}
	waited = true
	assertNoOrphan(t, filepath.Join(e.cfg.Root, "orphaned"))
}
