package cdp

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCDPValidationAndMockSession(t *testing.T) {
	root := t.TempDir()
	if _, err := New(root, "http://example.com:9222"); err == nil {
		t.Fatal("expected non-loopback cdp_url to fail")
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-test"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]Target{
				{ID: "T1", Type: "page", Title: "Local App", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			key := r.Header.Get("Sec-WebSocket-Key")
			sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			accept := base64.StdEncoding.EncodeToString(sum[:])
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
			_ = rw.Flush()
			handleMockWS(rw.Reader, conn)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(root, srv.URL)
	if err != nil {
		t.Fatal(err)
	}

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
