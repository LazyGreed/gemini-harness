package devtools_test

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

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/test/testutil"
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

	res, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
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

	res, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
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
	testutil.WriteFile(t, logPath, "booting...\n")

	readyLog := make(chan struct{})
	errLogCh := make(chan error, 1)
	go func() {
		<-readyLog
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			errLogCh <- err
			return
		}
		_, wErr := f.WriteString("server listening on :8765\n")
		cErr := f.Close()
		if wErr != nil {
			errLogCh <- wErr
		} else {
			errLogCh <- cErr
		}
	}()

	res, err := devtools.Monitor(context.Background(), dir, devtools.MonitorOptions{
		Kind:       "log",
		Target:     "app.log",
		Pattern:    `listening on :\d+`,
		TimeoutSec: 3,
		IntervalMs: 50,
		OnReady:    func() { close(readyLog) },
	})
	if err != nil {
		t.Fatalf("Monitor log error: %v", err)
	}
	if wErr := <-errLogCh; wErr != nil {
		t.Fatalf("log writer error: %v", wErr)
	}
	if !res.OK || !res.Matched || res.Match == "" {
		t.Fatalf("expected log match: %+v", res)
	}

	// Host-mode file outside workspace root
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "done.flag")
	readyFile := make(chan struct{})
	errFileCh := make(chan error, 1)
	go func() {
		<-readyFile
		errFileCh <- os.WriteFile(outsideFile, []byte("DONE\n"), 0o644)
	}()

	fres, err := devtools.Monitor(context.Background(), dir, devtools.MonitorOptions{
		Kind:       "file",
		Target:     outsideFile,
		Pattern:    `DONE`,
		TimeoutSec: 3,
		IntervalMs: 50,
		HostMode:   true,
		OnReady:    func() { close(readyFile) },
	})
	if err != nil {
		t.Fatalf("Monitor file host mode error: %v", err)
	}
	if wErr := <-errFileCh; wErr != nil {
		t.Fatalf("file writer error: %v", wErr)
	}
	if !fres.OK || !fres.Matched {
		t.Fatalf("expected host file match: %+v", fres)
	}
}

func TestMonitorPIDAndTimeout(t *testing.T) {
	// Non-existent high PID should immediately report exited (matched).
	res, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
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
	tres, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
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
