package devtools

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestMonitorHTTP(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("starting"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	defer srv.Close()

	res, err := Monitor(context.Background(), t.TempDir(), MonitorOptions{
		Kind:       "http",
		Target:     srv.URL,
		Pattern:    `"status":"ready"`,
		StatusCode: 200,
		TimeoutSec: 5,
		IntervalMs: 50,
	})
	if err != nil {
		t.Fatalf("Monitor http error: %v", err)
	}
	if !res.OK || !res.Matched || res.TimedOut || res.StatusCode != 200 || res.Checks < 3 {
		t.Fatalf("unexpected http result: %+v", res)
	}
}

func TestMonitorTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	defer ln.Close()

	res, err := Monitor(context.Background(), t.TempDir(), MonitorOptions{
		Kind:       "tcp",
		Target:     addr,
		TimeoutSec: 3,
		IntervalMs: 50,
	})
	if err != nil {
		t.Fatalf("Monitor tcp error: %v", err)
	}
	if !res.OK || !res.Matched {
		t.Fatalf("expected tcp match: %+v", res)
	}
}

func TestMonitorFileAndLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	if err := os.WriteFile(logPath, []byte("booting...\n"), 0o644); err != nil {
		t.Fatalf("write initial log: %v", err)
	}

	go func() {
		time.Sleep(120 * time.Millisecond)
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = f.WriteString("server listening on :8765\n")
			_ = f.Close()
		}
	}()

	res, err := Monitor(context.Background(), dir, MonitorOptions{
		Kind:       "log",
		Target:     "app.log",
		Pattern:    `listening on :\d+`,
		TimeoutSec: 3,
		IntervalMs: 50,
	})
	if err != nil {
		t.Fatalf("Monitor log error: %v", err)
	}
	if !res.OK || !res.Matched || res.Match == "" {
		t.Fatalf("expected log match: %+v", res)
	}

	// Host-mode file outside workspace root
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "done.flag")
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.WriteFile(outsideFile, []byte("DONE\n"), 0o644)
	}()

	fres, err := Monitor(context.Background(), dir, MonitorOptions{
		Kind:       "file",
		Target:     outsideFile,
		Pattern:    `DONE`,
		TimeoutSec: 3,
		IntervalMs: 50,
		HostMode:   true,
	})
	if err != nil {
		t.Fatalf("Monitor file host mode error: %v", err)
	}
	if !fres.OK || !fres.Matched {
		t.Fatalf("expected host file match: %+v", fres)
	}
}

func TestMonitorPIDAndTimeout(t *testing.T) {
	// Non-existent high PID should immediately report exited (matched).
	res, err := Monitor(context.Background(), t.TempDir(), MonitorOptions{
		Kind:       "pid",
		Target:     "99999999",
		TimeoutSec: 2,
		IntervalMs: 50,
	})
	if err != nil {
		t.Fatalf("Monitor pid error: %v", err)
	}
	if !res.OK || !res.Matched {
		t.Fatalf("expected exited pid match: %+v", res)
	}

	// Own PID should time out waiting to exit.
	tres, err := Monitor(context.Background(), t.TempDir(), MonitorOptions{
		Kind:       "pid",
		Target:     fmt.Sprintf("%d", os.Getpid()),
		TimeoutSec: 1,
		IntervalMs: 100,
	})
	if err != nil {
		t.Fatalf("Monitor timeout error: %v", err)
	}
	if tres.OK || tres.Matched || !tres.TimedOut {
		t.Fatalf("expected timed_out=true, got: %+v", tres)
	}
}
