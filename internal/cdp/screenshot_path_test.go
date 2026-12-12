package cdp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

	t.Run("workspace_reject_dangling_nonprivate_symlink", func(t *testing.T) {
		target := filepath.Join(root, "nonprivate-bidi-target.png")
		link := filepath.Join(root, "dangling-nonprivate.png")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := client.callBiDi(ctx, "screenshot", "", map[string]any{"path": "dangling-nonprivate.png"}); err == nil || !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("callBiDi screenshot through dangling non-private symlink err = %v, want ELOOP", err)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("expected target %q not to be created, stat err=%v", target, err)
		}
	})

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

func TestWriteScreenshotFileAndDanglingSymlinkProtection(t *testing.T) {
	baseDir := t.TempDir()
	root := filepath.Join(baseDir, "workspace")
	outsideDir := filepath.Join(baseDir, "outside")
	for _, d := range []string{
		root,
		filepath.Join(root, ".harness", "private"),
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	client, err := New(root, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	defer client.Close()
	client.SetHostMode(func() bool { return false })

	// 1. Dangling symlink to outside workspace and .harness must be rejected by resolveScreenshotPath.
	outsideTarget := filepath.Join(outsideDir, "pwn.png")
	harnessTarget := filepath.Join(root, ".harness", "private", "pwn.png")
	if err := os.Symlink(outsideTarget, filepath.Join(root, "dangling-outside.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(harnessTarget, filepath.Join(root, "dangling-harness.png")); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"dangling-outside.png", "dangling-harness.png"} {
		if got, _, err := client.resolveScreenshotPath(raw); err == nil {
			t.Fatalf("resolveScreenshotPath(%q) = %q, want error", raw, got)
		}
	}

	// 2. Direct symlink at destination path is refused by writeScreenshotFile (TOCTOU defense).
	swappedLeaf := filepath.Join(root, "swapped.png")
	if err := os.Symlink(outsideTarget, swappedLeaf); err != nil {
		t.Fatal(err)
	}
	if err := client.writeScreenshotFile(swappedLeaf, []byte("png-data")); err == nil {
		t.Fatalf("writeScreenshotFile accepted symlink leaf %q", swappedLeaf)
	}
	if _, err := os.Stat(outsideTarget); !os.IsNotExist(err) {
		t.Fatalf("symlink target %q must not be created, stat err=%v", outsideTarget, err)
	}

	// 3. Symlinked intermediate directory inside workspace is refused via O_NOFOLLOW traversal.
	if err := os.Symlink(outsideDir, filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	dirEscape := filepath.Join(root, "dirlink", "shot.png")
	if err := client.writeScreenshotFile(dirEscape, []byte("png-data")); err == nil {
		t.Fatalf("writeScreenshotFile accepted symlinked parent dir %q", dirEscape)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "shot.png")); !os.IsNotExist(err) {
		t.Fatalf("outside shot.png must not be created, stat err=%v", err)
	}

	// 4. Legitimate regular workspace file write succeeds.
	okPath := filepath.Join(root, "shots", "ok.png")
	if err := client.writeScreenshotFile(okPath, []byte("png-ok")); err != nil {
		t.Fatalf("writeScreenshotFile(%q) failed: %v", okPath, err)
	}
	gotBytes, err := os.ReadFile(okPath)
	if err != nil || string(gotBytes) != "png-ok" {
		t.Fatalf("read %q = %q, err=%v; want png-ok", okPath, string(gotBytes), err)
	}

	// 5. Dangling symlink to non-private workspace path is rejected with ELOOP and target is NOT created (W4).
	nonPrivateTarget := filepath.Join(root, "nonprivate-target.png")
	danglingLocal := filepath.Join(root, "dangling-local.png")
	if err := os.Symlink(nonPrivateTarget, danglingLocal); err != nil {
		t.Fatal(err)
	}
	if got, _, err := client.resolveScreenshotPath("dangling-local.png"); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("resolveScreenshotPath(dangling-local.png) = (%q, %v), want ELOOP error", got, err)
	}
	if err := client.writeScreenshotFile(danglingLocal, []byte("png-data")); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("writeScreenshotFile(dangling-local.png) err = %v, want ELOOP error", err)
	}
	if _, err := os.Stat(nonPrivateTarget); !os.IsNotExist(err) {
		t.Fatalf("non-private dangling symlink target %q must not be created, stat err=%v", nonPrivateTarget, err)
	}

	// 6. Symlinked parent dir to non-private workspace dir is rejected with ELOOP and target is NOT created.
	realSubDir := filepath.Join(root, "real-shots")
	if err := os.MkdirAll(realSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSubDir, filepath.Join(root, "local-dirlink")); err != nil {
		t.Fatal(err)
	}
	if got, _, err := client.resolveScreenshotPath("local-dirlink/shot.png"); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("resolveScreenshotPath(local-dirlink/shot.png) = (%q, %v), want ELOOP error", got, err)
	}
	if _, err := os.Stat(filepath.Join(realSubDir, "shot.png")); !os.IsNotExist(err) {
		t.Fatalf("target under symlinked local dir must not be created, stat err=%v", err)
	}

	// 7. Host mode: dangling symlink to non-private path under temp dir is rejected; normal temp path succeeds.
	client.SetHostMode(func() bool { return true })
	hostTarget := filepath.Join(outsideDir, "host-nonprivate-target.png")
	hostDangling := filepath.Join(outsideDir, "host-dangling.png")
	if err := os.Symlink(hostTarget, hostDangling); err != nil {
		t.Fatal(err)
	}
	if got, _, err := client.resolveScreenshotPath(hostDangling); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("resolveScreenshotPath(%q) in host mode = (%q, %v), want ELOOP error", hostDangling, got, err)
	}
	if err := client.writeScreenshotFile(hostDangling, []byte("png-data")); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("writeScreenshotFile(%q) in host mode err = %v, want ELOOP error", hostDangling, err)
	}
	if _, err := os.Stat(hostTarget); !os.IsNotExist(err) {
		t.Fatalf("host dangling symlink target %q must not be created, stat err=%v", hostTarget, err)
	}
	hostRegular := filepath.Join(outsideDir, "host-regular.png")
	if got, _, err := client.resolveScreenshotPath(hostRegular); err != nil || got == "" {
		t.Fatalf("resolveScreenshotPath(%q) in host mode failed: got=%q err=%v", hostRegular, got, err)
	}
	if err := client.writeScreenshotFile(hostRegular, []byte("host-ok")); err != nil {
		t.Fatalf("writeScreenshotFile(%q) in host mode failed: %v", hostRegular, err)
	}
}

func TestBiDiLaunchTimeout(t *testing.T) {
	t.Run("default_30s", func(t *testing.T) {
		t.Setenv(bidiLaunchTimeoutEnv, "")
		if got := bidiLaunchTimeout(); got != 30*time.Second {
			t.Fatalf("bidiLaunchTimeout() = %v, want 30s", got)
		}
	})
	t.Run("env_override", func(t *testing.T) {
		t.Setenv(bidiLaunchTimeoutEnv, "45")
		if got := bidiLaunchTimeout(); got != 45*time.Second {
			t.Fatalf("bidiLaunchTimeout() = %v, want 45s", got)
		}
	})
	t.Run("env_override_trimmed", func(t *testing.T) {
		t.Setenv(bidiLaunchTimeoutEnv, " 60 ")
		if got := bidiLaunchTimeout(); got != 60*time.Second {
			t.Fatalf("bidiLaunchTimeout() = %v, want 60s", got)
		}
	})
	t.Run("invalid_falls_back_to_default", func(t *testing.T) {
		for _, bad := range []string{"0", "-10", "not-a-number"} {
			t.Setenv(bidiLaunchTimeoutEnv, bad)
			if got := bidiLaunchTimeout(); got != defaultBiDiLaunchTimeout {
				t.Fatalf("bidiLaunchTimeout(%q) = %v, want %v", bad, got, defaultBiDiLaunchTimeout)
			}
		}
	})
	t.Run("clamped_to_max", func(t *testing.T) {
		t.Setenv(bidiLaunchTimeoutEnv, "999")
		if got := bidiLaunchTimeout(); got != maxBiDiLaunchTimeout {
			t.Fatalf("bidiLaunchTimeout(999) = %v, want %v", got, maxBiDiLaunchTimeout)
		}
	})
}

func TestIsAllowedBridgeOrigin(t *testing.T) {
	allowed := []string{
		"",
		"http://localhost",
		"http://localhost:8766",
		"HTTP://LOCALHOST:8766",
		"http://127.0.0.1",
		"http://127.0.0.1:8766",
		"http://[::1]",
		"http://[::1]:8766",
		"moz-extension://1234-abcd-5678",
		"chrome-extension://abcdefghijklmnop",
	}
	for _, origin := range allowed {
		if !isAllowedBridgeOrigin(origin) {
			t.Errorf("isAllowedBridgeOrigin(%q) = false, want true", origin)
		}
	}

	rejected := []string{
		"http://localhost.evil.com",
		"http://localhost.example:8766",
		"http://127.0.0.1.evil.com",
		"http://127.0.0.1.example:8766",
		"http://localhost@evil.com",
		"http://127.0.0.1:8766/path",
		"http://127.0.0.1:8766?x=1",
		"http://127.0.0.1:8766#frag",
		"http://127.0.0.1:0",
		"http://127.0.0.1:",
		"https://localhost:8766",
		"https://evil.com",
		"moz-extension://",
		"chrome-extension://",
		"moz-extension://ext/page.html",
		"chrome-extension://ext:1234",
		"null",
	}
	for _, origin := range rejected {
		if isAllowedBridgeOrigin(origin) {
			t.Errorf("isAllowedBridgeOrigin(%q) = true, want false", origin)
		}
	}

	// Verify ServeHTTP rejects spoofed origin with 403 Forbidden.
	hub := newBridgeHub(t.TempDir())
	req := httptest.NewRequest(http.MethodGet, "/ws/browser-bridge?token="+hub.Token(), nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Origin", "http://localhost.evil.com")
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("BridgeHub.ServeHTTP spoofed origin status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func writeRawWSFrame(conn net.Conn, fin bool, opcode byte, payload []byte) error {
	b0 := opcode & 0x0F
	if fin {
		b0 |= 0x80
	}
	n := len(payload)
	var hdr []byte
	hdr = append(hdr, b0)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 65536:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	if _, err := conn.Write(hdr); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func TestWSReadTextContinuationFrameLimits(t *testing.T) {
	t.Run("reject_oversized_continuation_frames", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		ws := &wsConn{conn: c2, br: bufio.NewReader(c2), serverMode: true}
		chunk := make([]byte, 17<<20) // 17 MiB each -> 34 MiB total > 32 MiB cap
		go func() {
			_ = writeRawWSFrame(c1, false, 0x1, chunk)
			_ = writeRawWSFrame(c1, true, 0x0, chunk)
			_ = c1.Close()
		}()

		if _, err := ws.readText(); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("readText() err = %v, want message too large error", err)
		}
	})

	t.Run("reject_oversized_control_frame", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		ws := &wsConn{conn: c2, br: bufio.NewReader(c2), serverMode: true}
		go func() {
			_ = writeRawWSFrame(c1, true, 0x9, make([]byte, 126))
			_ = c1.Close()
		}()

		if _, err := ws.readText(); err == nil || !strings.Contains(err.Error(), "control frame") {
			t.Fatalf("readText() err = %v, want invalid control frame error", err)
		}
	})

	t.Run("reject_fragmented_control_frame", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		ws := &wsConn{conn: c2, br: bufio.NewReader(c2), serverMode: true}
		go func() {
			_ = writeRawWSFrame(c1, false, 0x9, []byte("ping"))
			_ = c1.Close()
		}()

		if _, err := ws.readText(); err == nil || !strings.Contains(err.Error(), "control frame") {
			t.Fatalf("readText() err = %v, want invalid control frame error", err)
		}
	})

	t.Run("allow_valid_fragmented_message_with_interleaved_pong", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		ws := &wsConn{conn: c2, br: bufio.NewReader(c2), serverMode: true}
		go func() {
			_ = writeRawWSFrame(c1, false, 0x1, []byte("hello "))
			_ = writeRawWSFrame(c1, true, 0xA, []byte("pong"))
			_ = writeRawWSFrame(c1, true, 0x0, []byte("world"))
		}()

		got, err := ws.readText()
		if err != nil {
			t.Fatalf("readText() unexpected error: %v", err)
		}
		if string(got) != "hello world" {
			t.Fatalf("readText() = %q, want %q", string(got), "hello world")
		}
	})
}
