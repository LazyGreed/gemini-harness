package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestCreateXauthorityPermissionsAndFormat(t *testing.T) {
	base := t.TempDir()
	runtimeDir := filepath.Join(base, "desktop")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	xauthPath, cookie, err := createXauthority(runtimeDir, ":99")
	if err != nil {
		t.Fatalf("createXauthority failed: %v", err)
	}
	if want := filepath.Join(runtimeDir, xauthFileName); xauthPath != want {
		t.Fatalf("xauth path = %q, want %q", xauthPath, want)
	}
	if len(cookie) != xauthCookieLen {
		t.Fatalf("cookie len = %d, want %d", len(cookie), xauthCookieLen)
	}
	if bytes.Equal(cookie, make([]byte, xauthCookieLen)) {
		t.Fatal("cookie must not be all zeros")
	}

	info, err := os.Lstat(xauthPath)
	if err != nil {
		t.Fatalf("lstat Xauthority: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("Xauthority mode = %v, want regular file 0600", info.Mode())
	}

	raw, err := os.ReadFile(xauthPath)
	if err != nil {
		t.Fatalf("read Xauthority: %v", err)
	}
	records, err := parseXauthority(raw)
	if err != nil {
		t.Fatalf("parseXauthority: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("expected at least one Xauthority record")
	}
	var sawWild bool
	for _, rec := range records {
		if rec.Display != "99" {
			t.Fatalf("record display = %q, want 99", rec.Display)
		}
		if rec.Name != xauthProtoName {
			t.Fatalf("record name = %q, want %q", rec.Name, xauthProtoName)
		}
		if !bytes.Equal(rec.Data, cookie) {
			t.Fatalf("record cookie mismatch")
		}
		if rec.Family == xauthFamilyWild {
			if rec.Address != "" {
				t.Fatalf("FamilyWild address = %q, want empty", rec.Address)
			}
			sawWild = true
		} else if rec.Family != xauthFamilyLocal {
			t.Fatalf("unexpected Xauthority family 0x%04x", rec.Family)
		}
	}
	if !sawWild {
		t.Fatal("missing FamilyWild record in Xauthority file")
	}

	// Re-creating Xauthority in the same runtimeDir rotates the cookie cleanly.
	_, cookie2, err := createXauthority(runtimeDir, ":99")
	if err != nil {
		t.Fatalf("second createXauthority failed: %v", err)
	}
	if bytes.Equal(cookie, cookie2) {
		t.Fatal("expected rotated per-session cookie")
	}

	// Non-0700 directory must be rejected.
	insecureDir := filepath.Join(base, "insecure")
	if err := os.Mkdir(insecureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := createXauthority(insecureDir, ":99"); err == nil {
		t.Fatal("createXauthority accepted non-0700 directory")
	}
}

func TestXvfbArgsAndEnvHardening(t *testing.T) {
	s := &supervisor{
		display:    ":99",
		width:      1280,
		height:     800,
		runtimeDir: "/tmp/private-desktop",
	}

	args := s.xvfbArgs("/usr/bin/Xvfb")
	if slices.Contains(args, "-ac") {
		t.Fatalf("Xvfb args must not contain -ac: %v", args)
	}
	authIdx := slices.Index(args, "-auth")
	if authIdx < 0 || authIdx+1 >= len(args) || args[authIdx+1] != s.xauthPath() {
		t.Fatalf("Xvfb args missing -auth %s: %v", s.xauthPath(), args)
	}
	nolistenIdx := slices.Index(args, "-nolisten")
	if nolistenIdx < 0 || nolistenIdx+1 >= len(args) || args[nolistenIdx+1] != "tcp" {
		t.Fatalf("Xvfb args missing -nolisten tcp: %v", args)
	}

	env := s.env()
	if !slices.Contains(env, "DISPLAY=:99") {
		t.Fatalf("env missing DISPLAY=:99: %v", env)
	}
	wantXauth := "XAUTHORITY=" + s.xauthPath()
	if !slices.Contains(env, wantXauth) {
		t.Fatalf("env missing %s: %v", wantXauth, env)
	}
}

func TestX11ClientSetupAuthPacket(t *testing.T) {
	cookie := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	pkt := buildX11ClientSetup(xauthProtoName, cookie)
	if len(pkt) != 48 {
		t.Fatalf("setup packet len = %d, want 48", len(pkt))
	}
	if pkt[0] != 'l' || binary.LittleEndian.Uint16(pkt[2:]) != 11 || binary.LittleEndian.Uint16(pkt[4:]) != 0 {
		t.Fatalf("invalid X11 setup header: %x", pkt[:12])
	}
	if got := binary.LittleEndian.Uint16(pkt[6:]); got != uint16(len(xauthProtoName)) {
		t.Fatalf("auth name len = %d, want %d", got, len(xauthProtoName))
	}
	if got := binary.LittleEndian.Uint16(pkt[8:]); got != uint16(len(cookie)) {
		t.Fatalf("auth data len = %d, want %d", got, len(cookie))
	}
	if got := string(pkt[12 : 12+len(xauthProtoName)]); got != xauthProtoName {
		t.Fatalf("auth name = %q, want %q", got, xauthProtoName)
	}
	if !bytes.Equal(pkt[30:32], []byte{0, 0}) {
		t.Fatalf("auth name padding = %x, want 0000", pkt[30:32])
	}
	if !bytes.Equal(pkt[32:48], cookie) {
		t.Fatalf("auth cookie mismatch: got %x, want %x", pkt[32:48], cookie)
	}

	unauth := buildX11ClientSetup("", nil)
	if len(unauth) != 12 {
		t.Fatalf("unauth setup packet len = %d, want 12", len(unauth))
	}
}

func TestBrowserArgsHardening(t *testing.T) {
	s := &supervisor{
		display:    ":99",
		width:      1280,
		height:     800,
		runtimeDir: "/tmp/private-desktop",
	}

	port, err := pickEphemeralLoopbackPort()
	if err != nil {
		t.Fatalf("pickEphemeralLoopbackPort: %v", err)
	}
	if port <= 0 || port == 9222 {
		t.Fatalf("unexpected ephemeral port %d", port)
	}

	args := s.browserArgs("/usr/bin/chromium", "https://example.com", port)
	if slices.Contains(args, "--remote-debugging-port=9222") {
		t.Fatalf("browser args must not hardcode port 9222: %v", args)
	}
	if !slices.Contains(args, "--remote-debugging-address=127.0.0.1") {
		t.Fatalf("browser args missing --remote-debugging-address=127.0.0.1: %v", args)
	}
	wantPortFlag := fmt.Sprintf("--remote-debugging-port=%d", port)
	if !slices.Contains(args, wantPortFlag) {
		t.Fatalf("browser args missing %s: %v", wantPortFlag, args)
	}
	if slices.Contains(args, "--remote-allow-origins=*") {
		t.Fatalf("browser args must not allow wildcard origins: %v", args)
	}
	if len(args) < 2 || args[len(args)-2] != "--" || args[len(args)-1] != "https://example.com" {
		t.Fatalf("browser args missing trailing -- target: %v", args)
	}

	noCDP := s.browserArgs("/usr/bin/chromium", "about:blank", 0)
	for _, flag := range noCDP {
		if flag == "--remote-debugging-address=127.0.0.1" || flag == "--remote-debugging-port=0" {
			t.Fatalf("unexpected remote debugging flag when cdpPort=0: %v", noCDP)
		}
	}
}

func TestManagerRegistersAndClearsCDPPortWithNetguard(t *testing.T) {
	ws, err := os.MkdirTemp("", "dt-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ws) })
	m, err := New(Config{Root: ws})
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	token, err := m.EnsureControlToken()
	if err != nil {
		t.Fatalf("EnsureControlToken: %v", err)
	}

	ipcDir := filepath.Dir(m.SocketPath())
	if err := os.MkdirAll(ipcDir, 0o700); err != nil {
		t.Fatalf("mkdir ipcDir: %v", err)
	}
	ctlPath := m.ControlPath()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: ctlPath, Net: "unix"})
	if err != nil {
		t.Fatalf("listen control socket: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(ctlPath)
	}()

	const testPort = 49321
	defer netguard.UnregisterBlockedLoopbackPort(testPort)

	var browserRunning atomic.Bool
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			line, err := readLine(conn, maxRequest)
			if err != nil {
				_ = conn.Close()
				continue
			}
			var req controlRequest
			_ = json.Unmarshal(line, &req)
			var resp map[string]any
			if req.Token != token {
				resp = map[string]any{"ok": false, "error": "unauthorized"}
			} else {
				switch req.Op {
				case "browser":
					browserRunning.Store(true)
					resp = map[string]any{"ok": true, "cdp_port": testPort, "url": req.URL}
				case "ping":
					if browserRunning.Load() {
						resp = map[string]any{"ok": true, "browser": map[string]any{"running": true, "cdp_port": testPort}}
					} else {
						resp = map[string]any{"ok": true, "browser": map[string]any{"running": false}}
					}
				case "stop":
					browserRunning.Store(false)
					resp = map[string]any{"ok": true}
				}
			}
			if encoded, err := marshalLine(resp, maxResponse); err == nil {
				_, _ = conn.Write(encoded)
			}
			_ = conn.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cdpURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d/json/version", testPort))
	if err != nil {
		t.Fatal(err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); err != nil {
		t.Fatalf("expected port %d to be unblocked initially, got: %v", testPort, err)
	}

	// Launching browser via control registers the CDP port with netguard.
	if _, err := m.control(ctx, controlRequest{Op: "browser", URL: "about:blank"}); err != nil {
		t.Fatalf("control browser: %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected ErrBlockedPort after browser launch, got: %v", err)
	}
	if err := netguard.SafeDialControl("tcp", fmt.Sprintf("127.0.0.1:%d", testPort), nil); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected SafeDialControl ErrBlockedPort, got: %v", err)
	}

	// Stopping clears the blocked CDP port.
	if _, err := m.control(ctx, controlRequest{Op: "stop"}); err != nil {
		t.Fatalf("control stop: %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); err != nil {
		t.Fatalf("expected port %d to be unblocked after stop, got: %v", testPort, err)
	}

	// Ping discovers a running browser's CDP port and registers it; supervisor shutdown clears its own.
	browserRunning.Store(true)
	if _, err := m.control(ctx, controlRequest{Op: "ping"}); err != nil {
		t.Fatalf("control ping: %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected ErrBlockedPort after ping with running browser, got: %v", err)
	}
	browserRunning.Store(false)
	if _, err := m.control(ctx, controlRequest{Op: "ping"}); err != nil {
		t.Fatalf("control ping after browser exit: %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); err != nil {
		t.Fatalf("expected port %d unblocked after ping shows browser stopped, got: %v", testPort, err)
	}

	// Supervisor shutdown unregisters its own tracked browserCDPPort.
	s := &supervisor{browserCDPPort: testPort}
	netguard.RegisterBlockedLoopbackPort(testPort)
	s.shutdown()
	if err := netguard.ValidateFetchURL(ctx, cdpURL); err != nil {
		t.Fatalf("expected supervisor.shutdown to unregister port %d, got: %v", testPort, err)
	}

	_ = ln.Close()
	<-serverDone
}
