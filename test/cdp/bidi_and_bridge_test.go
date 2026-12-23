package cdp_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

// minimal test RFC 6455 server/client helpers for unit tests
func testAcceptWS(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.Reader, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	hj := w.(http.Hijacker)
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
	_ = rw.Flush()
	return conn, rw.Reader, nil
}

func testDialWS(t *testing.T, rawURL, origin string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	hostPort := strings.TrimPrefix(rawURL, "ws://")
	path := "/"
	if i := strings.Index(hostPort, "/"); i >= 0 {
		path = hostPort[i:]
		hostPort = hostPort[:i]
	}
	conn, err := net.DialTimeout("tcp", hostPort, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", hostPort, err)
	}
	var kb [16]byte
	_, _ = rand.Read(kb[:])
	key := base64.StdEncoding.EncodeToString(kb[:])
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, hostPort, key)
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	req += "\r\n"
	_, _ = io.WriteString(conn, req)
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read status: %v", err)
	}
	var code int
	_, _ = fmt.Sscanf(statusLine, "HTTP/1.1 %d", &code)
	for {
		line, err := br.ReadString('\n')
		if err != nil || strings.TrimSpace(line) == "" {
			break
		}
	}
	if code != 101 {
		_ = conn.Close()
		return nil, nil, code
	}
	return conn, br, code
}

func testWriteWSFrame(conn net.Conn, masked bool, payload []byte) error {
	n := len(payload)
	var frame []byte
	frame = append(frame, 0x81)
	mb := byte(0)
	if masked {
		mb = 0x80
	}
	if n < 126 {
		frame = append(frame, mb|byte(n))
	} else {
		frame = append(frame, mb|126, byte(n>>8), byte(n))
	}
	if masked {
		mask := [4]byte{1, 2, 3, 4}
		frame = append(frame, mask[:]...)
		for i := 0; i < n; i++ {
			frame = append(frame, payload[i]^mask[i%4])
		}
	} else {
		frame = append(frame, payload...)
	}
	_, err := conn.Write(frame)
	return err
}

func testReadWSFrame(br *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, err
	}
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7F)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	if masked {
		for i := range buf {
			buf[i] ^= mask[i%4]
		}
	}
	return buf, nil
}

func TestWebDriverBiDiEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/session" {
			http.NotFound(w, r)
			return
		}
		conn, br, err := testAcceptWS(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			raw, err := testReadWSFrame(br)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			var result any
			switch req.Method {
			case "session.new":
				result = map[string]any{
					"sessionId": "bidi-sess-1",
					"capabilities": map[string]any{
						"browserName":    "librewolf",
						"browserVersion": "133.0",
					},
				}
			case "session.subscribe":
				result = map[string]any{}
				// Push a synthetic console error event right after subscribe.
				ev, _ := json.Marshal(map[string]any{
					"type":   "event",
					"method": "log.entryAdded",
					"params": map[string]any{"level": "error", "text": "boom from librewolf"},
				})
				_ = testWriteWSFrame(conn, false, ev)
			case "browsingContext.getTree":
				result = map[string]any{
					"contexts": []map[string]any{
						{"context": "ctx-1", "url": "https://example.org"},
					},
				}
			case "script.evaluate":
				expr, _ := req.Params["expression"].(string)
				if strings.Contains(expr, "document.title") {
					result = map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": "Example Title"}}
				} else {
					result = map[string]any{"type": "success", "result": map[string]any{"type": "number", "value": 42}}
				}
			case "browsingContext.navigate":
				result = map[string]any{"navigation": "nav-1", "url": req.Params["url"]}
			default:
				result = map[string]any{}
			}
			resp, _ := json.Marshal(map[string]any{"type": "success", "id": req.ID, "result": result})
			_ = testWriteWSFrame(conn, false, resp)
		}
	}))
	defer srv.Close()

	cl, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	ctx := context.Background()
	targetsRes, err := cl.Call(ctx, "browser_cdp", map[string]any{"action": "targets"})
	if err != nil {
		t.Fatalf("BiDi auto-detect targets failed: %v", err)
	}
	tm := targetsRes.(map[string]any)
	if tm["protocol"] != "bidi" || tm["browser"] != "librewolf" {
		t.Fatalf("unexpected BiDi targets response: %#v", tm)
	}

	evalRes, err := cl.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "expression": "21 * 2"})
	if err != nil {
		t.Fatalf("BiDi eval failed: %v", err)
	}
	if evalRes.(map[string]any)["value"] != float64(42) {
		t.Fatalf("expected eval=42, got %#v", evalRes)
	}

	// Verify Snapshot reports connected BiDi session.
	snap := cl.Snapshot(ctx)
	if !snap.Connected || snap.Protocol != "bidi" {
		t.Fatalf("expected connected bidi snapshot, got %+v", snap)
	}

	// Verify console_errors captured pushed log.entryAdded event.
	conRes, err := cl.Call(ctx, "browser_cdp", map[string]any{"action": "console_errors"})
	if err != nil {
		t.Fatalf("BiDi console_errors failed: %v", err)
	}
	if conRes.(map[string]any)["count"].(int) < 1 {
		t.Fatalf("expected captured BiDi console error, got %#v", conRes)
	}
}

func TestBrowserBridgeWebExtensionAuthAndRPC(t *testing.T) {
	wsRoot := t.TempDir()
	// Point CDP at an unused loopback port so auto-routing falls back to connected bridge.
	cl, err := cdp.New(wsRoot, "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	srv := httptest.NewServer(cl.BridgeHandler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Reject missing token (401)
	if _, _, code := testDialWS(t, wsURL, "moz-extension://test-uuid"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", code)
	}

	// Read persisted loopback token from .harness/private/browser-bridge.token
	st := cl.BridgeStatus()
	rawTok, err := os.ReadFile(st.TokenPath)
	if err != nil {
		t.Fatalf("read bridge token: %v", err)
	}
	tok := strings.TrimSpace(string(rawTok))

	// 2. Reject evil origin (403)
	if _, _, code := testDialWS(t, wsURL+"/?token="+tok, "https://evil.example.com"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for evil origin, got %d", code)
	}

	// 3. Accept moz-extension:// origin with valid token (101)
	conn, br, code := testDialWS(t, wsURL+"/?token="+tok, "moz-extension://abc-123")
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 upgrade, got %d", code)
	}
	defer conn.Close()

	hello, _ := json.Marshal(map[string]any{
		"type":              "hello",
		"browser":           "LibreWolf",
		"version":           "133.0",
		"extension_version": "0.3.1",
	})
	if err := testWriteWSFrame(conn, true, hello); err != nil {
		t.Fatal(err)
	}

	// Mock extension RPC responder loop
	go func() {
		for {
			raw, err := testReadWSFrame(br)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			var result any
			switch req.Method {
			case "targets":
				result = map[string]any{
					"targets": []map[string]any{{"id": "17", "title": "Live LibreWolf Tab", "url": "https://example.com"}},
					"count":   1,
				}
			case "eval":
				result = map[string]any{"target_id": "17", "value": "hello-from-live-librewolf"}
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			_ = testWriteWSFrame(conn, true, resp)
		}
	}()

	// Wait for hello to register
	testutil.WaitUntil(t, 2*time.Second, "LibreWolf bridge connection", func() bool {
		st := cl.BridgeStatus()
		return st.Connected && st.Browser == "LibreWolf"
	})

	// Auto-routing via browser_cdp should seamlessly hit the live bridge!
	ctx := context.Background()
	res, err := cl.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "expression": "document.title"})
	if err != nil {
		t.Fatalf("bridge auto-routed eval failed: %v", err)
	}
	rm := res.(map[string]any)
	if rm["protocol"] != "bridge" || rm["value"] != "hello-from-live-librewolf" {
		t.Fatalf("unexpected bridge eval result: %#v", rm)
	}
}

func TestLiveHeadlessLibreWolfBiDiSmoke(t *testing.T) {
	if os.Getenv("GEMINI_LIVE_BROWSER_TESTS") != "1" {
		t.Skip("skipping live headless LibreWolf BiDi smoke test (set GEMINI_LIVE_BROWSER_TESTS=1 to enable)")
	}
	if testing.Short() {
		t.Skip("skipping live LibreWolf launch in -short mode")
	}
	if _, err := exec.LookPath("librewolf"); err != nil {
		t.Skip("librewolf not installed")
	}
	cl, err := cdp.New(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	launchRes, err := cl.Call(ctx, "browser_cdp", map[string]any{
		"action":   "launch",
		"browser":  "librewolf",
		"headless": true,
	})
	if err != nil {
		t.Fatalf("launch librewolf BiDi failed: %v", err)
	}
	lm := launchRes.(map[string]any)
	if lm["protocol"] != "bidi" {
		t.Fatalf("expected protocol=bidi, got %#v", lm)
	}

	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><html><head><title>LibreWolf-BiDi-OK</title></head><body><h1 id='h'>Hi</h1></body></html>")
	}))
	defer pageSrv.Close()

	if _, err := cl.Call(ctx, "browser_cdp", map[string]any{
		"action": "navigate",
		"url":    pageSrv.URL,
	}); err != nil {
		t.Fatalf("navigate failed: %v", err)
	}

	evalRes, err := cl.Call(ctx, "browser_cdp", map[string]any{
		"action":     "eval",
		"expression": "document.title",
	})
	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	if evalRes.(map[string]any)["value"] != "LibreWolf-BiDi-OK" {
		t.Fatalf("unexpected document.title: %#v", evalRes)
	}

	if _, err := cl.Call(ctx, "browser_cdp", map[string]any{"action": "close_project"}); err != nil {
		t.Fatalf("close_project failed: %v", err)
	}
}
