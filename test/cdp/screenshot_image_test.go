package cdp_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestScreenshotResultMCPToolResponse(t *testing.T) {
	rawPNG := []byte("PNGDATA-TEST")
	b64PNG := base64.StdEncoding.EncodeToString(rawPNG)
	res := cdp.ScreenshotResult{
		OK:       true,
		TargetID: "T1",
		Path:     "shots/page.png",
		Bytes:    len(rawPNG),
		MIMEType: "image/png",
		Data:     b64PNG,
	}

	mcpResp := res.MCPToolResponse()
	if mcpResp.IsError {
		t.Fatal("expected IsError=false for OK ScreenshotResult")
	}

	raw, err := json.Marshal(mcpResp)
	if err != nil {
		t.Fatalf("marshal ToolResponse: %v", err)
	}
	var decoded struct {
		Content []map[string]any `json:"content"`
		IsError bool             `json:"isError"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ToolResponse: %v", err)
	}
	if len(decoded.Content) != 2 {
		t.Fatalf("expected 2 MCP content blocks (text + image), got %d: %s", len(decoded.Content), string(raw))
	}

	// Block 0: JSON metadata text block.
	if decoded.Content[0]["type"] != "text" {
		t.Fatalf("expected first block type=text, got %v", decoded.Content[0])
	}
	metaText, _ := decoded.Content[0]["text"].(string)
	var meta map[string]any
	if err := json.Unmarshal([]byte(metaText), &meta); err != nil {
		t.Fatalf("first block text is not valid JSON: %v (%q)", err, metaText)
	}
	if meta["ok"] != true || meta["path"] != "shots/page.png" || meta["mime_type"] != "image/png" || int(meta["bytes"].(float64)) != len(rawPNG) {
		t.Fatalf("unexpected screenshot metadata JSON: %v", meta)
	}

	// Block 1: Native MCP image content block.
	if decoded.Content[1]["type"] != "image" || decoded.Content[1]["mimeType"] != "image/png" || decoded.Content[1]["data"] != b64PNG {
		t.Fatalf("unexpected MCP image block: %v", decoded.Content[1])
	}
}

func TestCDPScreenshotInlineAndGatewayIntegration(t *testing.T) {
	root := t.TempDir()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-img"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "T1", Type: "page", Title: "Image Test", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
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

	wantB64 := base64.StdEncoding.EncodeToString([]byte("PNGDATA"))

	// 1. No path -> returns ScreenshotResult with native MCP image block.
	noPathRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{"action": "screenshot"})
	if err != nil {
		t.Fatal(err)
	}
	shot, ok := noPathRes.(cdp.ScreenshotResult)
	if !ok {
		t.Fatalf("expected cdp.ScreenshotResult when path is empty, got %T: %#v", noPathRes, noPathRes)
	}
	if shot.Data != wantB64 || shot.Bytes != len("PNGDATA") || shot.MIMEType != "image/png" {
		t.Fatalf("unexpected ScreenshotResult: %+v", shot)
	}

	// 2. Explicit path + inline_image=true -> writes file AND returns ScreenshotResult.
	inlineRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "screenshot", "path": "inline.png", "inline_image": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	inlineShot, ok := inlineRes.(cdp.ScreenshotResult)
	if !ok || inlineShot.Path != "inline.png" || inlineShot.Data != wantB64 {
		t.Fatalf("expected ScreenshotResult with path=inline.png, got %T: %+v", inlineRes, inlineRes)
	}
	if _, err := os.Stat(filepath.Join(root, "inline.png")); err != nil {
		t.Fatalf("expected inline.png on disk: %v", err)
	}

	// 3. Explicit path + inline_image=false -> preserves compact JSON map.
	compactRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "screenshot", "path": "compact.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := compactRes.(map[string]any); !ok || m["path"] != "compact.png" {
		t.Fatalf("expected compact map for path without inline_image, got %T: %#v", compactRes, compactRes)
	}

	// 4. End-to-end through gateway.Server tools/call emits native MCP image block.
	gw, err := gateway.New(gateway.Config{
		Root:      t.TempDir(),
		PublicURL: "http://127.0.0.1:8765",
		Hosts:     []string{"localhost:*"},
		Tools: []gateway.Tool{
			{
				Name:       "browser_cdp",
				Properties: map[string]string{"action": "string", "path": "string", "inline_image": "boolean"},
				Required:   []string{"action"},
			},
		},
		Call: client.Call,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	creds, _ := gw.Credentials()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"browser_cdp","arguments":{"action":"screenshot"}}}`))
	req.Host = "localhost:8765"
	req.RemoteAddr = "127.0.0.1:49439"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+creds["operator_bearer_token"])
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected gateway status %d: %s", rec.Code, rec.Body.String())
	}
	var rpc struct {
		Result struct {
			Content []map[string]any `json:"content"`
			IsError bool             `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		t.Fatalf("decode gateway response: %v (%s)", err, rec.Body.String())
	}
	if rpc.Result.IsError || len(rpc.Result.Content) != 2 ||
		rpc.Result.Content[0]["type"] != "text" ||
		rpc.Result.Content[1]["type"] != "image" ||
		rpc.Result.Content[1]["mimeType"] != "image/png" ||
		rpc.Result.Content[1]["data"] != wantB64 {
		t.Fatalf("unexpected gateway MCP image response: %s", rec.Body.String())
	}
}
