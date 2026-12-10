package cdp_test

import (
	"bufio"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
)

func TestBridgeServerRFC6455GUID(t *testing.T) {
	client, err := cdp.New(t.TempDir(), "")
	if err != nil {
		t.Fatalf("cdp.New: %v", err)
	}
	defer client.Close()

	handler := client.BridgeHandler()
	token := ""
	if hub, ok := handler.(*cdp.BridgeHub); ok {
		token = hub.Token()
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// RFC 6455 Section 1.3 official test vector:
	// Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==
	// Expected Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=
	hostPort := strings.TrimPrefix(ts.URL, "http://")
	netConn, err := net.Dial("tcp", hostPort)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer netConn.Close()

	req := "GET /?token=" + token + " HTTP/1.1\r\n" +
		"Host: " + hostPort + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := netConn.Write([]byte(req)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(netConn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("expected 101 Switching Protocols, got %q", status)
	}
	var accept string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-accept:") {
			accept = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
		}
	}
	const want = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if accept != want {
		t.Fatalf("Sec-WebSocket-Accept = %q, want %q (RFC 6455 47DA GUID)", accept, want)
	}
}
