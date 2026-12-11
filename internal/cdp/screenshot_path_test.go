package cdp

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
	"time"
)

func TestCallBridgeScreenshotPathConfinement(t *testing.T) {
	baseDir := t.TempDir()
	root := filepath.Join(baseDir, "workspace")
	outsideDir := filepath.Join(baseDir, "outside")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	client, err := New(root, "")
	if err != nil {
		t.Fatalf("New bridge client: %v", err)
	}
	defer client.Close()

	srv := httptest.NewServer(client.BridgeHandler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?token=" + client.bridge.Token()
	extWS, err := dialWS(ctx, wsURL)
	if err != nil {
		t.Fatalf("dial mock bridge extension: %v", err)
	}
	defer extWS.close()

	hello, _ := json.Marshal(map[string]any{"type": "hello", "browser": "LibreWolf", "version": "130", "extension_version": "0.3.1"})
	if err := extWS.writeText(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	pngB64 := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nmock-bridge"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msg, err := extWS.readText()
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(msg, &req); err != nil {
				return
			}
			if req.Method != "screenshot" {
				continue
			}
			respBytes, _ := json.Marshal(map[string]any{
				"id": req.ID,
				"ok": true,
				"result": map[string]any{
					"target_id": "42",
					"data_url":  "data:image/png;base64," + pngB64,
				},
			})
			if err := extWS.writeText(respBytes); err != nil {
				return
			}
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !client.bridge.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !client.bridge.Connected() {
		t.Fatalf("bridge did not connect")
	}

	// Non-host mode checks
	client.SetHostMode(func() bool { return false })

	absOutside := filepath.Join(outsideDir, "abs.png")
	workspaceRejects := []struct {
		name      string
		rawPath   string
		checkPath string
	}{
		{name: "reject_harness", rawPath: ".harness/leak.png", checkPath: filepath.Join(root, ".harness", "leak.png")},
		{name: "reject_git", rawPath: ".git/hooks/evil.png", checkPath: filepath.Join(root, ".git", "hooks", "evil.png")},
		{name: "reject_parent_escape", rawPath: "../escape.png", checkPath: filepath.Join(baseDir, "escape.png")},
		{name: "reject_abs_path", rawPath: absOutside, checkPath: absOutside},
	}
	for _, tc := range workspaceRejects {
		t.Run("workspace_"+tc.name, func(t *testing.T) {
			if _, err := client.callBridge(ctx, "screenshot", "", map[string]any{"path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in workspace mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("workspace_allow_relative", func(t *testing.T) {
		resp, err := client.callBridge(ctx, "screenshot", "", map[string]any{"path": "shots/ok.png"})
		if err != nil {
			t.Fatalf("expected relative path to succeed: %v", err)
		}
		m, ok := resp.(map[string]any)
		if !ok {
			t.Fatalf("expected map response, got %T", resp)
		}
		if got, _ := m["path"].(string); got != filepath.Clean("shots/ok.png") {
			t.Fatalf("expected display path %q, got %q", filepath.Clean("shots/ok.png"), got)
		}
		if _, err := os.Stat(filepath.Join(root, "shots", "ok.png")); err != nil {
			t.Fatalf("expected screenshot file in workspace: %v", err)
		}
	})

	t.Run("workspace_allow_default_empty_path", func(t *testing.T) {
		resp, err := client.callBridge(ctx, "screenshot", "", map[string]any{})
		if err != nil {
			t.Fatalf("expected default empty path to succeed: %v", err)
		}
		sr, ok := resp.(ScreenshotResult)
		if !ok || !sr.OK || sr.Path == "" {
			t.Fatalf("expected OK ScreenshotResult with default path, got %#v", resp)
		}
		if _, err := os.Stat(sr.Path); err != nil {
			t.Fatalf("expected default screenshot file to exist: %v", err)
		}
	})

	// Host mode checks: .harness and .git must still be rejected; absolute paths allowed
	client.SetHostMode(func() bool { return true })

	hostRejects := []struct {
		name      string
		rawPath   string
		checkPath string
	}{
		{name: "reject_harness", rawPath: ".harness/host-leak.png", checkPath: filepath.Join(root, ".harness", "host-leak.png")},
		{name: "reject_git", rawPath: ".git/host-evil.png", checkPath: filepath.Join(root, ".git", "host-evil.png")},
	}
	for _, tc := range hostRejects {
		t.Run("host_"+tc.name, func(t *testing.T) {
			if _, err := client.callBridge(ctx, "screenshot", "", map[string]any{"path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in host mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("host_allow_abs_path", func(t *testing.T) {
		hostOK := filepath.Join(outsideDir, "host-ok.png")
		if _, err := client.callBridge(ctx, "screenshot", "", map[string]any{"path": hostOK}); err != nil {
			t.Fatalf("expected absolute path to succeed in host mode: %v", err)
		}
		if _, err := os.Stat(hostOK); err != nil {
			t.Fatalf("expected host screenshot file to exist: %v", err)
		}
	})

	extWS.close()
	<-done
}

func TestCallBiDiScreenshotPathConfinement(t *testing.T) {
	baseDir := t.TempDir()
	root := filepath.Join(baseDir, "workspace")
	outsideDir := filepath.Join(baseDir, "outside")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	pngB64 := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nmock-bidi"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := acceptWS(w, r)
		if err != nil {
			return
		}
		defer ws.close()
		for {
			msg, err := ws.readText()
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(msg, &req); err != nil {
				return
			}
			var result any = map[string]any{}
			switch req.Method {
			case "session.new":
				result = map[string]any{"sessionId": "bidi-sess-1"}
			case "browsingContext.getTree":
				result = map[string]any{"contexts": []any{map[string]any{"context": "ctx-1", "url": "https://example.test/bidi"}}}
			case "browsingContext.captureScreenshot":
				result = map[string]any{"data": pngB64}
			}
			respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "type": "success", "result": result})
			if err := ws.writeText(respBytes); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	client, err := New(root, srv.URL+"/session")
	if err != nil {
		t.Fatalf("New bidi client: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Non-host mode checks
	client.SetHostMode(func() bool { return false })

	absOutside := filepath.Join(outsideDir, "abs.png")
	workspaceRejects := []struct {
		name      string
		rawPath   string
		checkPath string
	}{
		{name: "reject_harness", rawPath: ".harness/leak.png", checkPath: filepath.Join(root, ".harness", "leak.png")},
		{name: "reject_git", rawPath: ".git/hooks/evil.png", checkPath: filepath.Join(root, ".git", "hooks", "evil.png")},
		{name: "reject_parent_escape", rawPath: "../escape.png", checkPath: filepath.Join(baseDir, "escape.png")},
		{name: "reject_abs_path", rawPath: absOutside, checkPath: absOutside},
	}
	for _, tc := range workspaceRejects {
		t.Run("workspace_"+tc.name, func(t *testing.T) {
			if _, err := client.callBiDi(ctx, "screenshot", "", map[string]any{"path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in workspace mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("workspace_allow_relative", func(t *testing.T) {
		resp, err := client.callBiDi(ctx, "screenshot", "", map[string]any{"path": "shots/ok.png"})
		if err != nil {
			t.Fatalf("expected relative path to succeed: %v", err)
		}
		m, ok := resp.(map[string]any)
		if !ok {
			t.Fatalf("expected map response, got %T", resp)
		}
		if got, _ := m["path"].(string); got != filepath.Clean("shots/ok.png") {
			t.Fatalf("expected display path %q, got %q", filepath.Clean("shots/ok.png"), got)
		}
		if _, err := os.Stat(filepath.Join(root, "shots", "ok.png")); err != nil {
			t.Fatalf("expected screenshot file in workspace: %v", err)
		}
	})

	t.Run("workspace_allow_default_empty_path", func(t *testing.T) {
		resp, err := client.callBiDi(ctx, "screenshot", "", map[string]any{})
		if err != nil {
			t.Fatalf("expected default empty path to succeed: %v", err)
		}
		sr, ok := resp.(ScreenshotResult)
		if !ok || !sr.OK || sr.Path == "" {
			t.Fatalf("expected OK ScreenshotResult with default path, got %#v", resp)
		}
		if _, err := os.Stat(sr.Path); err != nil {
			t.Fatalf("expected default screenshot file to exist: %v", err)
		}
	})

	// Host mode checks: .harness and .git must still be rejected; absolute paths allowed
	client.SetHostMode(func() bool { return true })

	hostRejects := []struct {
		name      string
		rawPath   string
		checkPath string
	}{
		{name: "reject_harness", rawPath: ".harness/host-leak.png", checkPath: filepath.Join(root, ".harness", "host-leak.png")},
		{name: "reject_git", rawPath: ".git/host-evil.png", checkPath: filepath.Join(root, ".git", "host-evil.png")},
	}
	for _, tc := range hostRejects {
		t.Run("host_"+tc.name, func(t *testing.T) {
			if _, err := client.callBiDi(ctx, "screenshot", "", map[string]any{"path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in host mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("host_allow_abs_path", func(t *testing.T) {
		hostOK := filepath.Join(outsideDir, "host-ok.png")
		if _, err := client.callBiDi(ctx, "screenshot", "", map[string]any{"path": hostOK}); err != nil {
			t.Fatalf("expected absolute path to succeed in host mode: %v", err)
		}
		if _, err := os.Stat(hostOK); err != nil {
			t.Fatalf("expected host screenshot file to exist: %v", err)
		}
	})
}
