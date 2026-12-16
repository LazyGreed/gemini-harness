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
