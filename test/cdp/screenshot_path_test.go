package cdp_test

import (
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

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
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

	client, err := cdp.New(root, "")
	if err != nil {
		t.Fatalf("New bridge client: %v", err)
	}
	defer client.Close()

	srv := httptest.NewServer(client.BridgeHandler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rawTok, err := os.ReadFile(client.BridgeStatus().TokenPath)
	if err != nil {
		t.Fatalf("read bridge token: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?token=" + strings.TrimSpace(string(rawTok))
	extConn, extBR, code := testDialWS(t, wsURL, "moz-extension://test-ext")
	if code != 101 {
		t.Fatalf("dial mock bridge extension status = %d, want 101", code)
	}
	defer extConn.Close()

	hello, _ := json.Marshal(map[string]any{"type": "hello", "browser": "LibreWolf", "version": "130", "extension_version": "0.3.1"})
	if err := testWriteWSFrame(extConn, true, hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	pngB64 := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nmock-bridge"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msg, err := testReadWSFrame(extBR)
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
			if err := testWriteWSFrame(extConn, true, respBytes); err != nil {
				return
			}
		}
	}()

	testutil.WaitUntil(t, 2*time.Second, "bridge connection", func() bool {
		return client.BridgeStatus().Connected
	})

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
			if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bridge", "path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in workspace mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("workspace_allow_relative", func(t *testing.T) {
		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bridge", "path": "shots/ok.png"})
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
		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bridge"})
		if err != nil {
			t.Fatalf("expected default empty path to succeed: %v", err)
		}
		sr, ok := resp.(cdp.ScreenshotResult)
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
			if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bridge", "path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in host mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("host_allow_abs_path", func(t *testing.T) {
		hostOK := filepath.Join(outsideDir, "host-ok.png")
		if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bridge", "path": hostOK}); err != nil {
			t.Fatalf("expected absolute path to succeed in host mode: %v", err)
		}
		if _, err := os.Stat(hostOK); err != nil {
			t.Fatalf("expected host screenshot file to exist: %v", err)
		}
	})

	_ = extConn.Close()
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
		conn, br, err := testAcceptWS(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			msg, err := testReadWSFrame(br)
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
			if err := testWriteWSFrame(conn, false, respBytes); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	client, err := cdp.New(root, srv.URL+"/session")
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
			if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bidi", "path": tc.rawPath}); err == nil {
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
		if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bidi", "path": "dangling-nonprivate.png"}); err == nil || !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("bidi screenshot through dangling non-private symlink err = %v, want ELOOP", err)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("expected target %q not to be created, stat err=%v", target, err)
		}
	})

	t.Run("workspace_allow_relative", func(t *testing.T) {
		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bidi", "path": "shots/ok.png"})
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
		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bidi"})
		if err != nil {
			t.Fatalf("expected default empty path to succeed: %v", err)
		}
		sr, ok := resp.(cdp.ScreenshotResult)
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
			if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bidi", "path": tc.rawPath}); err == nil {
				t.Fatalf("expected error for path %q in host mode, got nil", tc.rawPath)
			}
			if _, err := os.Stat(tc.checkPath); !os.IsNotExist(err) {
				t.Fatalf("expected %q not to be created, stat err=%v", tc.checkPath, err)
			}
		})
	}

	t.Run("host_allow_abs_path", func(t *testing.T) {
		hostOK := filepath.Join(outsideDir, "host-ok.png")
		if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "screenshot", "backend": "bidi", "path": hostOK}); err != nil {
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

	client, err := cdp.New(root, "")
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	defer client.Close()
	client.SetHostMode(func() bool { return false })

	// 1. Dangling symlink to outside workspace and .harness must be rejected by ResolveScreenshotPath.
	outsideTarget := filepath.Join(outsideDir, "pwn.png")
	harnessTarget := filepath.Join(root, ".harness", "private", "pwn.png")
	if err := os.Symlink(outsideTarget, filepath.Join(root, "dangling-outside.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(harnessTarget, filepath.Join(root, "dangling-harness.png")); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"dangling-outside.png", "dangling-harness.png"} {
		if got, _, err := client.ResolveScreenshotPath(raw); err == nil {
			t.Fatalf("ResolveScreenshotPath(%q) = %q, want error", raw, got)
		}
	}

	// 2. Direct symlink at destination path is refused by WriteScreenshotFile (TOCTOU defense).
	swappedLeaf := filepath.Join(root, "swapped.png")
	if err := os.Symlink(outsideTarget, swappedLeaf); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteScreenshotFile(swappedLeaf, []byte("png-data")); err == nil {
		t.Fatalf("WriteScreenshotFile accepted symlink leaf %q", swappedLeaf)
	}
	if _, err := os.Stat(outsideTarget); !os.IsNotExist(err) {
		t.Fatalf("symlink target %q must not be created, stat err=%v", outsideTarget, err)
	}

	// 3. Symlinked intermediate directory inside workspace is refused via O_NOFOLLOW traversal.
	if err := os.Symlink(outsideDir, filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	dirEscape := filepath.Join(root, "dirlink", "shot.png")
	if err := client.WriteScreenshotFile(dirEscape, []byte("png-data")); err == nil {
		t.Fatalf("WriteScreenshotFile accepted symlinked parent dir %q", dirEscape)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "shot.png")); !os.IsNotExist(err) {
		t.Fatalf("outside shot.png must not be created, stat err=%v", err)
	}

	// 4. Legitimate regular workspace file write succeeds.
	okPath := filepath.Join(root, "shots", "ok.png")
	if err := client.WriteScreenshotFile(okPath, []byte("png-ok")); err != nil {
		t.Fatalf("WriteScreenshotFile(%q) failed: %v", okPath, err)
	}
	gotBytes, err := os.ReadFile(okPath)
	if err != nil || string(gotBytes) != "png-ok" {
		t.Fatalf("read %q = %q, err=%v; want png-ok", okPath, string(gotBytes), err)
	}

	// 5. Dangling symlink to non-private workspace path is rejected with ELOOP and target is NOT created.
	nonPrivateTarget := filepath.Join(root, "nonprivate-target.png")
	danglingLocal := filepath.Join(root, "dangling-local.png")
	if err := os.Symlink(nonPrivateTarget, danglingLocal); err != nil {
		t.Fatal(err)
	}
	if got, _, err := client.ResolveScreenshotPath("dangling-local.png"); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("ResolveScreenshotPath(dangling-local.png) = (%q, %v), want ELOOP error", got, err)
	}
	if err := client.WriteScreenshotFile(danglingLocal, []byte("png-data")); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("WriteScreenshotFile(dangling-local.png) err = %v, want ELOOP error", err)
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
	if got, _, err := client.ResolveScreenshotPath("local-dirlink/shot.png"); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("ResolveScreenshotPath(local-dirlink/shot.png) = (%q, %v), want ELOOP error", got, err)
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
	if got, _, err := client.ResolveScreenshotPath(hostDangling); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("ResolveScreenshotPath(%q) in host mode = (%q, %v), want ELOOP error", hostDangling, got, err)
	}
	if err := client.WriteScreenshotFile(hostDangling, []byte("png-data")); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("WriteScreenshotFile(%q) in host mode err = %v, want ELOOP error", hostDangling, err)
	}
	if _, err := os.Stat(hostTarget); !os.IsNotExist(err) {
		t.Fatalf("host dangling symlink target %q must not be created, stat err=%v", hostTarget, err)
	}
	hostRegular := filepath.Join(outsideDir, "host-regular.png")
	if got, _, err := client.ResolveScreenshotPath(hostRegular); err != nil || got == "" {
		t.Fatalf("ResolveScreenshotPath(%q) in host mode failed: got=%q err=%v", hostRegular, got, err)
	}
	if err := client.WriteScreenshotFile(hostRegular, []byte("host-ok")); err != nil {
		t.Fatalf("WriteScreenshotFile(%q) in host mode failed: %v", hostRegular, err)
	}
}

func TestBiDiLaunchTimeout(t *testing.T) {
	t.Run("default_30s", func(t *testing.T) {
		t.Setenv(cdp.BiDiLaunchTimeoutEnv, "")
		if got := cdp.BiDiLaunchTimeout(); got != 30*time.Second {
			t.Fatalf("BiDiLaunchTimeout() = %v, want 30s", got)
		}
	})
	t.Run("env_override", func(t *testing.T) {
		t.Setenv(cdp.BiDiLaunchTimeoutEnv, "45")
		if got := cdp.BiDiLaunchTimeout(); got != 45*time.Second {
			t.Fatalf("BiDiLaunchTimeout() = %v, want 45s", got)
		}
	})
	t.Run("env_override_trimmed", func(t *testing.T) {
		t.Setenv(cdp.BiDiLaunchTimeoutEnv, " 60 ")
		if got := cdp.BiDiLaunchTimeout(); got != 60*time.Second {
			t.Fatalf("BiDiLaunchTimeout() = %v, want 60s", got)
		}
	})
	t.Run("invalid_falls_back_to_default", func(t *testing.T) {
		for _, bad := range []string{"0", "-10", "not-a-number"} {
			t.Setenv(cdp.BiDiLaunchTimeoutEnv, bad)
			if got := cdp.BiDiLaunchTimeout(); got != cdp.DefaultBiDiLaunchTimeout {
				t.Fatalf("BiDiLaunchTimeout(%q) = %v, want %v", bad, got, cdp.DefaultBiDiLaunchTimeout)
			}
		}
	})
	t.Run("clamped_to_max", func(t *testing.T) {
		t.Setenv(cdp.BiDiLaunchTimeoutEnv, "999")
		if got := cdp.BiDiLaunchTimeout(); got != cdp.MaxBiDiLaunchTimeout {
			t.Fatalf("BiDiLaunchTimeout(999) = %v, want %v", got, cdp.MaxBiDiLaunchTimeout)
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
		if !cdp.IsAllowedBridgeOrigin(origin) {
			t.Errorf("IsAllowedBridgeOrigin(%q) = false, want true", origin)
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
		if cdp.IsAllowedBridgeOrigin(origin) {
			t.Errorf("IsAllowedBridgeOrigin(%q) = true, want false", origin)
		}
	}

	// Verify BridgeHandler rejects spoofed origin with 403 Forbidden.
	client, err := cdp.New(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	rawTok, err := os.ReadFile(client.BridgeStatus().TokenPath)
	if err != nil {
		t.Fatalf("read bridge token: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/ws/browser-bridge?token="+strings.TrimSpace(string(rawTok)), nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Origin", "http://localhost.evil.com")
	rec := httptest.NewRecorder()
	client.BridgeHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("BridgeHandler spoofed origin status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func writeRawServerWSFrame(conn net.Conn, fin bool, opcode byte, payload []byte) error {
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
	newMockCDPServer := func(t *testing.T, respond func(conn net.Conn, reqID int64)) *httptest.Server {
		t.Helper()
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/json/version":
				_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "MockChrome/1.0"})
			case "/json/list":
				wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/target-1"
				_ = json.NewEncoder(w).Encode([]cdp.Target{{
					ID:                   "target-1",
					Type:                 "page",
					Title:                "WS Frame Test",
					URL:                  "https://example.test/ws",
					WebSocketDebuggerURL: wsURL,
				}})
			case "/devtools/page/target-1":
				conn, br, err := testAcceptWS(w, r)
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					msg, err := testReadWSFrame(br)
					if err != nil {
						return
					}
					var req struct {
						ID     int64  `json:"id"`
						Method string `json:"method"`
					}
					if err := json.Unmarshal(msg, &req); err != nil {
						return
					}
					if req.Method == "Runtime.evaluate" {
						respond(conn, req.ID)
						return
					}
					ack, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
					if err := testWriteWSFrame(conn, false, ack); err != nil {
						return
					}
				}
			default:
				http.NotFound(w, r)
			}
		}))
		return srv
	}

	t.Run("reject_oversized_continuation_frames", func(t *testing.T) {
		srv := newMockCDPServer(t, func(conn net.Conn, reqID int64) {
			chunk := make([]byte, 17<<20) // 17 MiB each -> 34 MiB total > 32 MiB cap
			_ = writeRawServerWSFrame(conn, false, 0x1, chunk)
			_ = writeRawServerWSFrame(conn, true, 0x0, chunk)
		})
		defer srv.Close()

		client, err := cdp.New(t.TempDir(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "backend": "cdp", "expression": "1+1"}); err == nil {
			t.Fatal("expected error for oversized continuation frames, got nil")
		}
	})

	t.Run("reject_oversized_control_frame", func(t *testing.T) {
		srv := newMockCDPServer(t, func(conn net.Conn, reqID int64) {
			_ = writeRawServerWSFrame(conn, true, 0x9, make([]byte, 126))
		})
		defer srv.Close()

		client, err := cdp.New(t.TempDir(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "backend": "cdp", "expression": "1+1"}); err == nil {
			t.Fatal("expected error for oversized control frame, got nil")
		}
	})

	t.Run("reject_fragmented_control_frame", func(t *testing.T) {
		srv := newMockCDPServer(t, func(conn net.Conn, reqID int64) {
			_ = writeRawServerWSFrame(conn, false, 0x9, []byte("ping"))
		})
		defer srv.Close()

		client, err := cdp.New(t.TempDir(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "backend": "cdp", "expression": "1+1"}); err == nil {
			t.Fatal("expected error for fragmented control frame, got nil")
		}
	})

	t.Run("allow_valid_fragmented_message_with_interleaved_pong", func(t *testing.T) {
		srv := newMockCDPServer(t, func(conn net.Conn, reqID int64) {
			full, _ := json.Marshal(map[string]any{
				"id": reqID,
				"result": map[string]any{
					"result": map[string]any{"value": "hello world"},
				},
			})
			mid := len(full) / 2
			_ = writeRawServerWSFrame(conn, false, 0x1, full[:mid])
			_ = writeRawServerWSFrame(conn, true, 0xA, []byte("pong"))
			_ = writeRawServerWSFrame(conn, true, 0x0, full[mid:])
		})
		defer srv.Close()

		client, err := cdp.New(t.TempDir(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "eval", "backend": "cdp", "expression": "'hello world'"})
		if err != nil {
			t.Fatalf("fragmented eval unexpected error: %v", err)
		}
		m, ok := res.(map[string]any)
		inner, _ := m["result"].(map[string]any)
		valObj, _ := inner["result"].(map[string]any)
		if !ok || m["ok"] != true || valObj["value"] != "hello world" {
			t.Fatalf("unexpected fragmented eval result: %#v", res)
		}
	})
}
