package dashboard_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/dashboard"
)

type stubController struct{}

func (stubController) EmergencyStop()              {}
func (stubController) IsStopped() bool             { return false }
func (stubController) StoppedChan() <-chan struct{} { return make(chan struct{}) }

func TestWebSocketMultiplexAndPingPong(t *testing.T) {
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	host = srv.Listener.Addr().String()
	dash, err := dashboard.NewWithActions(host, stubController{}, func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test"}
	}, &dashboard.Actions{
		LightState: func() map[string]any { return map[string]any{"ok": true, "mode": "sandbox"} },
	})
	if err != nil {
		t.Fatalf("dashboard.NewWithActions: %v", err)
	}
	srv.Config.Handler = dash
	defer srv.Close()

	conn, err := net.DialTimeout("tcp", host, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)
	req := "GET /api/ui/ws HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Origin: http://" + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + wsKey + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols, got %q (err=%v)", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}

	// Read initial state frame pushed on connect.
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	n := int(hdr[1] & 0x7F)
	if n == 126 {
		var ext [2]byte
		_, _ = io.ReadFull(br, ext[:])
		n = int(binary.BigEndian.Uint16(ext[:]))
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatalf("read frame payload: %v", err)
	}
	if !strings.Contains(string(payload), `"type":"state"`) {
		t.Fatalf("expected state frame, got %s", string(payload))
	}
}

func TestWebSocketRejectsMissingAndCrossOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	host := srv.Listener.Addr().String()
	dash, err := dashboard.NewWithActions(host, stubController{}, func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test"}
	}, &dashboard.Actions{
		LightState: func() map[string]any { return map[string]any{"ok": true} },
	})
	if err != nil {
		t.Fatalf("dashboard.NewWithActions: %v", err)
	}
	srv.Config.Handler = dash
	defer srv.Close()

	for _, tc := range []struct {
		name   string
		origin string
	}{
		{name: "missing-origin", origin: ""},
		{name: "cross-origin", origin: "http://evil.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", host, 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			var b strings.Builder
			b.WriteString("GET /api/ui/ws HTTP/1.1\r\n")
			b.WriteString("Host: " + host + "\r\n")
			if tc.origin != "" {
				b.WriteString("Origin: " + tc.origin + "\r\n")
			}
			b.WriteString("Upgrade: websocket\r\n")
			b.WriteString("Connection: Upgrade\r\n")
			b.WriteString("Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n")
			b.WriteString("Sec-WebSocket-Version: 13\r\n\r\n")
			if _, err := conn.Write([]byte(b.String())); err != nil {
				t.Fatalf("write: %v", err)
			}
			br := bufio.NewReader(conn)
			statusLine, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read status: %v", err)
			}
			if !strings.Contains(statusLine, "403 Forbidden") {
				t.Fatalf("expected 403 Forbidden for %s, got %q", tc.name, statusLine)
			}
		})
	}
}

func TestWebSocketConcurrentPingPongFraming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	host := srv.Listener.Addr().String()
	dash, err := dashboard.NewWithActions(host, stubController{}, func(context.Context) dashboard.Data {
		return dashboard.Data{Version: "test"}
	}, &dashboard.Actions{
		LightState: func() map[string]any { return map[string]any{"ok": true, "mode": "sandbox"} },
	})
	if err != nil {
		t.Fatalf("dashboard.NewWithActions: %v", err)
	}
	srv.Config.Handler = dash
	defer srv.Close()

	conn, err := net.DialTimeout("tcp", host, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := "GET /api/ui/ws HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Origin: http://" + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("expected 101, got %q (err=%v)", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}

	writeClientFrame := func(opcode byte, payload []byte) {
		t.Helper()
		mask := [4]byte{0x12, 0x34, 0x56, 0x78}
		frame := make([]byte, 2+4+len(payload))
		frame[0] = 0x80 | (opcode & 0x0F)
		frame[1] = 0x80 | byte(len(payload))
		copy(frame[2:6], mask[:])
		for i, b := range payload {
			frame[6+i] = b ^ mask[i%4]
		}
		if _, err := conn.Write(frame); err != nil {
			t.Fatalf("write client frame: %v", err)
		}
	}

	// Send interleaved RFC 6455 ping (0x9) and JSON ping text (0x1) frames to exercise
	// concurrent writes from the reader goroutine (pong) and main loop (JSON pong/state).
	const rounds = 10
	for i := 0; i < rounds; i++ {
		writeClientFrame(0x9, []byte("hb"))
		writeClientFrame(0x1, []byte(`{"type":"ping"}`))
	}

	gotPongFrames := 0
	gotJSONPongs := 0
	for gotPongFrames < rounds || gotJSONPongs < 1 {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			t.Fatalf("read frame header (pongs=%d jsonPongs=%d): %v", gotPongFrames, gotJSONPongs, err)
		}
		if (hdr[0] & 0x80) == 0 {
			t.Fatalf("expected FIN bit set, got header %x", hdr)
		}
		op := hdr[0] & 0x0F
		n := int(hdr[1] & 0x7F)
		if n == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				t.Fatalf("read ext len: %v", err)
			}
			n = int(binary.BigEndian.Uint16(ext[:]))
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			t.Fatalf("read payload: %v", err)
		}
		switch op {
		case 0xA:
			if string(payload) != "hb" {
				t.Fatalf("corrupted pong payload: %q", string(payload))
			}
			gotPongFrames++
		case 0x1:
			if strings.Contains(string(payload), `"type":"pong"`) {
				gotJSONPongs++
			}
		default:
			t.Fatalf("unexpected opcode 0x%x", op)
		}
	}
}

func TestServeRangePreviewHTTP206(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefghij"), 10)
	req := httptest.NewRequest(http.MethodGet, "/preview", nil)
	req.Header.Set("Range", "bytes=10-19")
	rec := httptest.NewRecorder()
	dashboard.ServeRangePreview(rec, req, "sample.log", time.Unix(1700000000, 0), bytes.NewReader(data))
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rec.Code)
	}
	if rec.Body.String() != "abcdefghij" {
		t.Fatalf("unexpected range body: %q", rec.Body.String())
	}
}
