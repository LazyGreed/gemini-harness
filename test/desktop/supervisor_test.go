package desktop_test

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/desktop"
)

func listenTestUnix(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "control.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, sock
}

func TestServeControlConnections_FullSemaphoreCancel(t *testing.T) {
	l, sock := listenTestUnix(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const maxHandlers = 8
	entered := make(chan struct{}, maxHandlers)
	release := make(chan struct{})
	var calls atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32

	handle := func(_ context.Context, c *net.UnixConn) bool {
		defer c.Close()
		calls.Add(1)
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		active.Add(-1)
		return false
	}

	done := make(chan error, 1)
	go func() {
		done <- desktop.ServeControlConnections(ctx, l, maxHandlers, handle, cancel)
	}()

	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	for i := 0; i < maxHandlers; i++ {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		conns = append(conns, c)
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("handler %d did not start", i)
		}
	}

	ninth, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial 9th: %v", err)
	}
	conns = append(conns, ninth)
	time.Sleep(50 * time.Millisecond)
	cancel()

	_ = ninth.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := ninth.Read(buf); err == nil {
		t.Fatalf("expected 9th connection to be closed")
	}

	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeControlConnections returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeControlConnections hung waiting for handlers")
	}

	if got := calls.Load(); got != maxHandlers {
		t.Fatalf("expected %d handler calls, got %d", maxHandlers, got)
	}
	if got := maxActive.Load(); got > maxHandlers {
		t.Fatalf("semaphore over-subscribed: maxActive=%d > %d", got, maxHandlers)
	}
}

func TestServeControlConnections_EmptySemaphoreCancel(t *testing.T) {
	l, sock := listenTestUnix(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	handle := func(_ context.Context, c *net.UnixConn) bool {
		defer c.Close()
		calls.Add(1)
		return false
	}

	done := make(chan error, 1)
	go func() {
		done <- desktop.ServeControlConnections(ctx, l, 0, handle, cancel)
	}()

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeControlConnections returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeControlConnections deadlocked on empty semaphore cancel")
	}

	if got := calls.Load(); got != 0 {
		t.Fatalf("expected 0 handler calls on canceled empty semaphore, got %d", got)
	}
}
