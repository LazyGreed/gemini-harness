//go:build linux

package harness_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestServeGracefulShutdownClearsAdmissionGuard(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.Host = "127.0.0.1"
	cfg.Port = freeLoopbackPort(t)
	cfg.DashboardPort = 0
	cfg.DisableDesktop = true

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		defer writer.Close()
		done <- harness.Serve(ctx, cfg, "", "test", true, false, "error", &out, writer)
	}()

	readyCh := make(chan error, 1)
	go func() {
		if err := reader.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			readyCh <- err
			return
		}
		var ready [6]byte
		if _, err := io.ReadFull(reader, ready[:]); err != nil {
			readyCh <- err
			return
		}
		if string(ready[:]) != "ready\n" {
			readyCh <- os.ErrInvalid
			return
		}
		readyCh <- nil
	}()

	select {
	case err := <-done:
		t.Fatalf("Serve exited before signaling readiness: %v", err)
	case err := <-readyCh:
		if err != nil {
			t.Fatalf("server did not signal readiness: %v", err)
		}
	}

	guardPath := filepath.Join(root, jobs.StoreRelPath, jobs.AdmissionGuardFile)
	if _, err := os.Stat(guardPath); err != nil {
		t.Fatalf("expected %s to exist while server is running: %v", guardPath, err)
	}

	// Simulate SIGTERM cancellation of the serve context.
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error on graceful shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not exit within 10s after context cancellation")
	}

	if _, err := os.Stat(guardPath); !os.IsNotExist(err) {
		t.Fatalf("expected graceful shutdown to clear %s, stat err: %v", guardPath, err)
	}

	// Reopening the job manager must see clean admission and idle state.
	reopened, err := jobs.New(root, func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args["command"].(string))
		cmd.Dir = root
		return cmd, nil
	})
	if err != nil {
		t.Fatalf("reopen jobs manager after clean shutdown: %v", err)
	}
	defer reopened.Close()

	if err := reopened.CheckIdle(); err != nil {
		t.Fatalf("expected CheckIdle() == nil after graceful shutdown, got: %v", err)
	}
	raw, err := reopened.Call(context.Background(), "job_inspect", map[string]any{"tail_lines": 0})
	if err != nil {
		t.Fatalf("job_inspect after reopen failed: %v", err)
	}
	adm := raw.(map[string]any)["admission"].(map[string]any)
	if adm["accepting"] != true || adm["unclean_shutdown"] != false {
		t.Fatalf("expected clean admission after graceful shutdown, got: %+v", adm)
	}
}
