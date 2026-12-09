package cdp_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestCDPValidationAndMockSession(t *testing.T) {
	root := t.TempDir()
	if _, err := cdp.New(root, "http://example.com:9222"); err == nil {
		t.Fatal("expected non-loopback cdp_url to fail")
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-test"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "T1", Type: "page", Title: "Local App", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			handleMockWS(rw.Reader, conn)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := cdp.New(root, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap := client.Snapshot(context.Background())
	if !snap.Connected || snap.Browser != "Chrome/130.0-test" || len(snap.Targets) != 1 {
		t.Fatalf("unexpected cdp snapshot: %+v", snap)
	}

	evalRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "eval", "expression": "1 + 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if evalRes.(map[string]any)["ok"] != true {
		t.Fatalf("unexpected eval result: %v", evalRes)
	}

	shotRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "screenshot", "path": "shot.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if shotRes.(map[string]any)["path"] != "shot.png" {
		t.Fatalf("unexpected screenshot result: %v", shotRes)
	}
	if _, err := os.Stat(filepath.Join(root, "shot.png")); err != nil {
		t.Fatalf("expected shot.png saved: %v", err)
	}
}

func handleMockWS(br *bufio.Reader, conn io.Writer) {
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		masked := hdr[1]&0x80 != 0
		n := uint64(hdr[1] & 0x7F)
		if n == 126 {
			var ext [2]byte
			_, _ = io.ReadFull(br, ext[:])
			n = uint64(binary.BigEndian.Uint16(ext[:]))
		}
		var mask [4]byte
		if masked {
			_, _ = io.ReadFull(br, mask[:])
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i%4]
			}
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(buf, &req) != nil {
			continue
		}
		var result map[string]any
		switch req.Method {
		case "Page.captureScreenshot":
			result = map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("PNGDATA"))}
		default:
			result = map[string]any{"result": map[string]any{"value": 2}}
		}
		resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		var frame []byte
		frame = append(frame, 0x81)
		if len(resp) < 126 {
			frame = append(frame, byte(len(resp)))
		} else {
			frame = append(frame, 126, byte(len(resp)>>8), byte(len(resp)))
		}
		frame = append(frame, resp...)
		_, _ = conn.Write(frame)
	}
}

func TestCDPHardeningFixes(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()

	var dialCount atomic.Int32
	var pongReceived atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-hardening"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "T1", Type: "page", Title: "Hardening", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			n := dialCount.Add(1)
			handleHardeningWS(rw.Reader, conn, n == 1, &pongReceived)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := cdp.New(root, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// 1. Stale session drop on dial #1 triggers evict + single retry on dial #2 (which also tests Ping->Pong).
	evalRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "eval", "expression": "40 + 2",
	})
	if err != nil {
		t.Fatalf("expected stale session retry to succeed, got: %v", err)
	}
	if evalRes.(map[string]any)["ok"] != true {
		t.Fatalf("unexpected eval result: %v", evalRes)
	}
	if dialCount.Load() < 2 {
		t.Fatalf("expected at least 2 WS dials for retry, got %d", dialCount.Load())
	}
	testutil.WaitUntil(t, 2*time.Second, "client Pong (0x8A) reply to server Ping (0x9)", func() bool {
		return pongReceived.Load()
	})

	// 2. Screenshot path validation: block traversal & .harness in workspace mode, allow external in host mode.
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "screenshot", "path": "../escape.png",
	}); err == nil {
		t.Fatal("expected traversal screenshot path to fail")
	}
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "screenshot", "path": ".harness/secret.png",
	}); err == nil {
		t.Fatal("expected .harness screenshot path to fail")
	}
	client.SetHostMode(func() bool { return true })
	extShot := filepath.Join(outsideDir, "host-shot.png")
	shotRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "screenshot", "path": extShot,
	})
	if err != nil {
		t.Fatalf("expected host mode screenshot to succeed, got: %v", err)
	}
	if shotRes.(map[string]any)["ok"] != true {
		t.Fatalf("unexpected host screenshot result: %v", shotRes)
	}
	if _, err := os.Stat(extShot); err != nil {
		t.Fatalf("expected host screenshot file to exist: %v", err)
	}
}

func handleHardeningWS(br *bufio.Reader, conn io.Writer, dropOnEval bool, pongReceived *atomic.Bool) {
	pingSent := false
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		n := uint64(hdr[1] & 0x7F)
		if n == 126 {
			var ext [2]byte
			_, _ = io.ReadFull(br, ext[:])
			n = uint64(binary.BigEndian.Uint16(ext[:]))
		}
		var mask [4]byte
		if masked {
			_, _ = io.ReadFull(br, mask[:])
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i%4]
			}
		}
		if opcode == 0xA {
			if string(buf) == "hi" {
				pongReceived.Store(true)
			}
			continue
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(buf, &req) != nil {
			continue
		}
		if dropOnEval && req.Method == "Runtime.evaluate" {
			// Simulate abrupt stale connection drop.
			return
		}
		if !dropOnEval && !pingSent && req.Method == "Runtime.evaluate" {
			pingSent = true
			// Send unmasked server Ping frame (0x89) with payload "hi".
			_, _ = conn.Write([]byte{0x89, 2, 'h', 'i'})
		}
		var result map[string]any
		switch req.Method {
		case "Page.captureScreenshot":
			result = map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("PNGDATA"))}
		default:
			result = map[string]any{"result": map[string]any{"value": 42}}
		}
		resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		var frame []byte
		frame = append(frame, 0x81)
		if len(resp) < 126 {
			frame = append(frame, byte(len(resp)))
		} else {
			frame = append(frame, 126, byte(len(resp)>>8), byte(len(resp)))
		}
		frame = append(frame, resp...)
		_, _ = conn.Write(frame)
	}
}

func TestCDPClosedGuardAndDialWSLoopback(t *testing.T) {
	client, err := cdp.New(t.TempDir(), "http://127.0.0.1:9222")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{"action": "launch"}); !errors.Is(err, cdp.ErrSessionClosed) {
		t.Fatalf("launch after Close = %v, want %v", err, cdp.ErrSessionClosed)
	}

	if err := cdp.ValidateLoopbackWSURL("ws://example.com:9222/devtools/page/1"); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected non-loopback ws rejection, got %v", err)
	}
	if err := cdp.ValidateLoopbackWSURL("http://127.0.0.1:9222/devtools/page/1"); err == nil {
		t.Fatal("expected non-ws scheme rejection")
	}
	if err := cdp.ValidateLoopbackWSURL("ws://127.0.0.1:9222/devtools/page/1"); err != nil {
		t.Fatalf("expected loopback ws URL accepted, got %v", err)
	}
}

func TestCloseProjectEmptyProjectIDFallsBackToCloseBrowser(t *testing.T) {
	client, err := cdp.New(t.TempDir(), "http://127.0.0.1:9222")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	res, err := client.Call(context.Background(), "browser_cdp", map[string]any{"action": "close_project"})
	if err != nil {
		t.Fatalf("close_project with empty project_id failed: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T: %#v", res, res)
	}
	if m["ok"] != true {
		t.Fatalf("expected ok=true, got %#v", m)
	}
	if m["closed"] != true {
		t.Fatalf("expected closed=true, got %#v", m)
	}
}
