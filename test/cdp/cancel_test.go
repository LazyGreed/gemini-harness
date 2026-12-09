package cdp_test

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
)

func acceptWebSocket(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter, bool) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return nil, nil, false
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, false
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
	_ = rw.Flush()
	return conn, rw, true
}

func TestCDPContextCancellationAndReattach(t *testing.T) {
	var dials atomic.Int32
	var connMu sync.Mutex
	var activeConn net.Conn
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-cancel"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "T1", Type: "page", Title: "Cancel", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			connMu.Lock()
			activeConn = conn
			connMu.Unlock()
			defer conn.Close()
			dials.Add(1)
			handleMockWS(rw.Reader, conn)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{"action": "eval", "expression": "1 + 1"}); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("initial dial count = %d, want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "expression": "1 + 1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call error = %v, want context.Canceled", err)
	}
	// The healthy session must survive a canceled turn and be reused.
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{"action": "eval", "expression": "2 + 2"}); err != nil {
		t.Fatalf("call after cancellation failed: %v", err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("canceled turn re-dialed the target: dial count = %d", got)
	}

	// Simulate an abrupt server-side drop of the persistent WebSocket session.
	connMu.Lock()
	if activeConn != nil {
		_ = activeConn.Close()
	}
	connMu.Unlock()

	// A closed/stale target session is transparently re-established on the next call.
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{"action": "eval", "expression": "3 + 3"}); err != nil {
		t.Fatalf("reattach after stale session failed: %v", err)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("reattach dial count = %d, want 2", got)
	}
}

func TestCDPHandshakeHonorsContextDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-slow"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "T1", Type: "page", Title: "Slow", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			// Hold the connection open without completing the WebSocket
			// handshake: the client must stop at its context deadline.
			<-release
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = client.Call(ctx, "browser_cdp", map[string]any{"action": "console", "target_id": "T1"})
	if err == nil {
		t.Fatal("expected handshake to fail after context deadline")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("handshake ignored context deadline for %v", elapsed)
	}
}
