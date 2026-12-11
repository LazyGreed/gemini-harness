package cdp_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func writeWSTextFrame(w io.Writer, payload []byte) error {
	var frame []byte
	frame = append(frame, 0x81)
	switch {
	case len(payload) < 126:
		frame = append(frame, byte(len(payload)))
	case len(payload) <= 65535:
		frame = append(frame, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(len(payload)))
		frame = append(frame, 127)
		frame = append(frame, ext[:]...)
	}
	frame = append(frame, payload...)
	_, err := w.Write(frame)
	return err
}

func readNetWSFrame(br *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, err
	}
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, n)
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

func TestCDPNetworkCorrelationAndResponseBody(t *testing.T) {
	largeBody := strings.Repeat("A", 80*1024)
	b64Body := base64.StdEncoding.EncodeToString([]byte("binary-payload"))

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/132.0-net"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/NET"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "NET", Type: "page", Title: "Network Test", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/NET":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			for {
				buf, err := readNetWSFrame(rw.Reader)
				if err != nil {
					return
				}
				var req struct {
					ID     int64          `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if json.Unmarshal(buf, &req) != nil {
					continue
				}
				var result map[string]any
				switch req.Method {
				case "Network.enable":
					result = map[string]any{}
					resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
					_ = writeWSTextFrame(conn, resp)

					// Emit >512 requestWillBeSent events to verify bounded map eviction
					// plus correlated responseReceived and loadingFailed events.
					for i := 0; i < 520; i++ {
						ev, _ := json.Marshal(map[string]any{
							"method": "Network.requestWillBeSent",
							"params": map[string]any{
								"requestId": fmt.Sprintf("bulk-%d", i),
								"request": map[string]any{
									"url":    fmt.Sprintf("https://example.test/bulk/%d", i),
									"method": "GET",
								},
							},
						})
						_ = writeWSTextFrame(conn, ev)
					}

					// First bulk entry should have been evicted from the bounded map.
					evEvicted, _ := json.Marshal(map[string]any{
						"method": "Network.loadingFailed",
						"params": map[string]any{
							"requestId": "bulk-0",
							"type":      "Fetch",
							"errorText": "net::ERR_ABORTED",
						},
					})
					_ = writeWSTextFrame(conn, evEvicted)

					// Correlated POST responseReceived and DELETE loadingFailed.
					for _, msg := range []map[string]any{
						{
							"method": "Network.requestWillBeSent",
							"params": map[string]any{
								"requestId": "req-post",
								"request": map[string]any{
									"url":    "https://api.example.test/items",
									"method": "POST",
								},
							},
						},
						{
							"method": "Network.responseReceived",
							"params": map[string]any{
								"requestId": "req-post",
								"type":      "Fetch",
								"response": map[string]any{
									"url":    "https://api.example.test/items",
									"status": 201,
								},
							},
						},
						{
							"method": "Network.requestWillBeSent",
							"params": map[string]any{
								"requestId": "req-fail",
								"request": map[string]any{
									"url":    "https://api.example.test/fail",
									"method": "DELETE",
								},
							},
						},
						{
							"method": "Network.loadingFailed",
							"params": map[string]any{
								"requestId": "req-fail",
								"type":      "XHR",
								"errorText": "net::ERR_CONNECTION_RESET",
							},
						},
					} {
						ev, _ := json.Marshal(msg)
						_ = writeWSTextFrame(conn, ev)
					}
					continue
				case "Network.getResponseBody":
					rid, _ := req.Params["requestId"].(string)
					switch rid {
					case "req-post":
						result = map[string]any{"body": `{"created":true}`, "base64Encoded": false}
					case "req-large":
						result = map[string]any{"body": largeBody, "base64Encoded": false}
					case "req-bin":
						result = map[string]any{"body": b64Body, "base64Encoded": true}
					default:
						errResp, _ := json.Marshal(map[string]any{
							"id": req.ID,
							"error": map[string]any{
								"code":    -32000,
								"message": "No resource with given identifier found",
							},
						})
						_ = writeWSTextFrame(conn, errResp)
						continue
					}
				default:
					result = map[string]any{}
				}
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				_ = writeWSTextFrame(conn, resp)
			}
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

	var events []cdp.NetworkEvent
	testutil.WaitUntil(t, 2*time.Second, "network events received", func() bool {
		res, callErr := client.Call(context.Background(), "browser_cdp", map[string]any{
			"action": "network",
		})
		if callErr != nil {
			return false
		}
		m, ok := res.(map[string]any)
		if !ok {
			return false
		}
		evList, ok := m["events"].([]cdp.NetworkEvent)
		if !ok || len(evList) < 3 {
			return false
		}
		events = evList
		return true
	})

	byID := make(map[string]cdp.NetworkEvent, len(events))
	for _, ev := range events {
		byID[ev.RequestID] = ev
	}

	postEv, ok := byID["req-post"]
	if !ok || postEv.Method != "POST" || postEv.URL != "https://api.example.test/items" || postEv.Status != 201 {
		t.Fatalf("unexpected correlated responseReceived event: %+v", postEv)
	}
	failEv, ok := byID["req-fail"]
	if !ok || failEv.Method != "DELETE" || failEv.URL != "https://api.example.test/fail" || failEv.Error != "net::ERR_CONNECTION_RESET" {
		t.Fatalf("unexpected correlated loadingFailed event: %+v", failEv)
	}
	evictedEv, ok := byID["bulk-0"]
	if !ok || evictedEv.Method != "" || evictedEv.URL != "" {
		t.Fatalf("expected evicted bulk-0 to have empty method/url, got %+v", evictedEv)
	}

	// network_body: missing request_id fails.
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "network_body",
	}); err == nil {
		t.Fatal("expected error when request_id is omitted")
	}

	// network_body: text response.
	bodyRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "network_body",
		"request_id": "req-post",
	})
	if err != nil {
		t.Fatalf("network_body req-post: %v", err)
	}
	bm := bodyRes.(map[string]any)
	if bm["body"] != `{"created":true}` || bm["base64Encoded"] != false || bm["truncated"] != false {
		t.Fatalf("unexpected text network_body result: %+v", bm)
	}

	// network_body: base64 response.
	binRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "network_body",
		"request_id": "req-bin",
	})
	if err != nil {
		t.Fatalf("network_body req-bin: %v", err)
	}
	binMap := binRes.(map[string]any)
	if binMap["body"] != b64Body || binMap["base64Encoded"] != true || binMap["truncated"] != false {
		t.Fatalf("unexpected base64 network_body result: %+v", binMap)
	}

	// network_body: oversized response truncated to 64 KiB.
	largeRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "network_body",
		"request_id": "req-large",
	})
	if err != nil {
		t.Fatalf("network_body req-large: %v", err)
	}
	lm := largeRes.(map[string]any)
	if lm["truncated"] != true || lm["bytes"] != 64<<10 || lm["total_bytes"] != len(largeBody) {
		t.Fatalf("expected 64 KiB truncation, got bytes=%v total_bytes=%v truncated=%v", lm["bytes"], lm["total_bytes"], lm["truncated"])
	}
}

func TestDevToolsActivePortParsingAndDiscovery(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	paths := cdp.DefaultDevToolsActivePortPaths()
	if len(paths) < 4 {
		t.Fatalf("expected standard DevToolsActivePort paths, got %v", paths)
	}

	// Test ParseDevToolsActivePort valid & invalid cases.
	validFile := filepath.Join(tmpHome, "valid_port")
	if err := os.WriteFile(validFile, []byte("39123\n/devtools/browser/abc-def\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	httpURL, wsURL, err := cdp.ParseDevToolsActivePort(validFile)
	if err != nil {
		t.Fatalf("ParseDevToolsActivePort valid: %v", err)
	}
	if httpURL != "http://127.0.0.1:39123" || wsURL != "ws://127.0.0.1:39123/devtools/browser/abc-def" {
		t.Fatalf("unexpected parsed URLs: http=%q ws=%q", httpURL, wsURL)
	}

	badFile := filepath.Join(tmpHome, "bad_port")
	if err := os.WriteFile(badFile, []byte("not-a-port\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cdp.ParseDevToolsActivePort(badFile); err == nil {
		t.Fatal("expected error for invalid port")
	}

	// If something is already listening on 127.0.0.1:9222 on the host, skip the live fallback probe.
	if conn, dialErr := net.DialTimeout("tcp", "127.0.0.1:9222", 100*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Skip("127.0.0.1:9222 already listening on host; skipping connection-refused discovery fallback test")
	}

	// Start a mock CDP server on an ephemeral loopback port.
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/132.0-discovered"})
		case "/json/list":
			ws := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/D1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "D1", Type: "page", Title: "Discovered", URL: "http://localhost:8080", WebSocketDebuggerURL: ws},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	// Write a stale/dead port to chromium path and live port to google-chrome path.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, deadPort, _ := net.SplitHostPort(deadLn.Addr().String())
	_ = deadLn.Close()

	stalePath := filepath.Join(tmpHome, ".config", "chromium", "Default", "DevToolsActivePort")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stalePath, []byte(deadPort+"\n/devtools/browser/stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	livePath := filepath.Join(tmpHome, ".config", "google-chrome", "Default", "DevToolsActivePort")
	if err := os.MkdirAll(filepath.Dir(livePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(livePath, []byte(u.Port()+"\n/devtools/browser/live\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Client configured with default endpoint ("") should discover the live port on ECONNREFUSED.
	client, err := cdp.New(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap := client.Snapshot(context.Background())
	if !snap.Connected || snap.Browser != "Chrome/132.0-discovered" || snap.URL != srv.URL {
		t.Fatalf("expected DevToolsActivePort discovery to connect to %s, got %+v", srv.URL, snap)
	}
	if len(snap.Targets) != 1 || snap.Targets[0].ID != "D1" {
		t.Fatalf("unexpected discovered targets: %+v", snap.Targets)
	}
}
