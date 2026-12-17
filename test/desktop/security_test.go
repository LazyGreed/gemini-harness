package desktop_test

import (
	"bufio"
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

	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestCreateXauthorityPermissionsAndFormat(t *testing.T) {
	base := t.TempDir()
	runtimeDir := filepath.Join(base, "desktop")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	xauthPath, cookie, err := desktop.CreateXauthority(runtimeDir, ":99")
	if err != nil {
		t.Fatalf("CreateXauthority failed: %v", err)
	}
	if want := filepath.Join(runtimeDir, desktop.XauthFileName); xauthPath != want {
		t.Fatalf("xauth path = %q, want %q", xauthPath, want)
	}
	if len(cookie) != desktop.XauthCookieLen {
		t.Fatalf("cookie len = %d, want %d", len(cookie), desktop.XauthCookieLen)
	}
	if bytes.Equal(cookie, make([]byte, desktop.XauthCookieLen)) {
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
	records, err := desktop.ParseXauthority(raw)
	if err != nil {
		t.Fatalf("ParseXauthority: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("expected at least one Xauthority record")
	}
	var sawWild bool
	for _, rec := range records {
		if rec.Display != "99" {
			t.Fatalf("record display = %q, want 99", rec.Display)
		}
		if rec.Name != desktop.XauthProtoName {
			t.Fatalf("record name = %q, want %q", rec.Name, desktop.XauthProtoName)
		}
		if !bytes.Equal(rec.Data, cookie) {
			t.Fatalf("record cookie mismatch")
		}
		if rec.Family == desktop.XauthFamilyWild {
			if rec.Address != "" {
				t.Fatalf("FamilyWild address = %q, want empty", rec.Address)
			}
			sawWild = true
		} else if rec.Family != desktop.XauthFamilyLocal {
			t.Fatalf("unexpected Xauthority family 0x%04x", rec.Family)
		}
	}
	if !sawWild {
		t.Fatal("missing FamilyWild record in Xauthority file")
	}

	// Re-creating Xauthority in the same runtimeDir rotates the cookie cleanly.
	_, cookie2, err := desktop.CreateXauthority(runtimeDir, ":99")
	if err != nil {
		t.Fatalf("second CreateXauthority failed: %v", err)
	}
	if bytes.Equal(cookie, cookie2) {
		t.Fatal("expected rotated per-session cookie")
	}

	// Non-0700 directory must be rejected.
	insecureDir := filepath.Join(base, "insecure")
	if err := os.Mkdir(insecureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := desktop.CreateXauthority(insecureDir, ":99"); err == nil {
		t.Fatal("CreateXauthority accepted non-0700 directory")
	}
}

func TestXvfbArgsAndEnvHardening(t *testing.T) {
	spec := desktop.SupervisorSpec{
		Display:    ":99",
		Width:      1280,
		Height:     800,
		RuntimeDir: "/tmp/private-desktop",
	}

	args := spec.XvfbArgs("/usr/bin/Xvfb")
	if slices.Contains(args, "-ac") {
		t.Fatalf("Xvfb args must not contain -ac: %v", args)
	}
	authIdx := slices.Index(args, "-auth")
	if authIdx < 0 || authIdx+1 >= len(args) || args[authIdx+1] != spec.XauthPath() {
		t.Fatalf("Xvfb args missing -auth %s: %v", spec.XauthPath(), args)
	}
	nolistenIdx := slices.Index(args, "-nolisten")
	if nolistenIdx < 0 || nolistenIdx+1 >= len(args) || args[nolistenIdx+1] != "tcp" {
		t.Fatalf("Xvfb args missing -nolisten tcp: %v", args)
	}

	env := spec.Env()
	if !slices.Contains(env, "DISPLAY=:99") {
		t.Fatalf("env missing DISPLAY=:99: %v", env)
	}
	wantXauth := "XAUTHORITY=" + spec.XauthPath()
	if !slices.Contains(env, wantXauth) {
		t.Fatalf("env missing %s: %v", wantXauth, env)
	}
}

func TestX11ClientSetupAuthPacket(t *testing.T) {
	cookie := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	pkt := desktop.BuildX11ClientSetup(desktop.XauthProtoName, cookie)
	if len(pkt) != 48 {
		t.Fatalf("setup packet len = %d, want 48", len(pkt))
	}
	if pkt[0] != 'l' || binary.LittleEndian.Uint16(pkt[2:]) != 11 || binary.LittleEndian.Uint16(pkt[4:]) != 0 {
		t.Fatalf("invalid X11 setup header: %x", pkt[:12])
	}
	if got := binary.LittleEndian.Uint16(pkt[6:]); got != uint16(len(desktop.XauthProtoName)) {
		t.Fatalf("auth name len = %d, want %d", got, len(desktop.XauthProtoName))
	}
	if got := binary.LittleEndian.Uint16(pkt[8:]); got != uint16(len(cookie)) {
		t.Fatalf("auth data len = %d, want %d", got, len(cookie))
	}
	if got := string(pkt[12 : 12+len(desktop.XauthProtoName)]); got != desktop.XauthProtoName {
		t.Fatalf("auth name = %q, want %q", got, desktop.XauthProtoName)
	}
	if !bytes.Equal(pkt[30:32], []byte{0, 0}) {
		t.Fatalf("auth name padding = %x, want 0000", pkt[30:32])
	}
	if !bytes.Equal(pkt[32:48], cookie) {
		t.Fatalf("auth cookie mismatch: got %x, want %x", pkt[32:48], cookie)
	}

	unauth := desktop.BuildX11ClientSetup("", nil)
	if len(unauth) != 12 {
		t.Fatalf("unauth setup packet len = %d, want 12", len(unauth))
	}
}

func TestBrowserArgsHardening(t *testing.T) {
	spec := desktop.SupervisorSpec{
		Display:    ":99",
		Width:      1280,
		Height:     800,
		RuntimeDir: "/tmp/private-desktop",
	}

	port, err := desktop.PickEphemeralLoopbackPort()
	if err != nil {
		t.Fatalf("PickEphemeralLoopbackPort: %v", err)
	}
	if port <= 0 || port == 9222 {
		t.Fatalf("unexpected ephemeral port %d", port)
	}

	args := spec.BrowserArgs("/usr/bin/chromium", "https://example.com", port)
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

	noCDP := spec.BrowserArgs("/usr/bin/chromium", "about:blank", 0)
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
	m, err := desktop.New(desktop.Config{Root: ws})
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	defer m.Close()
	token, err := m.EnsureControlToken()
	if err != nil {
		t.Fatalf("EnsureControlToken: %v", err)
	}

	ipcDir := filepath.Dir(m.SocketPath())
	if err := os.MkdirAll(ipcDir, 0o700); err != nil {
		t.Fatalf("mkdir ipcDir: %v", err)
	}
	ctlPath := m.ControlPath()
	const testPort = 49321
	defer netguard.UnregisterBlockedLoopbackPort(testPort)

	var browserRunning atomic.Bool
	startMockControl := func() (*net.UnixListener, chan struct{}) {
		_ = os.Remove(ctlPath)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: ctlPath, Net: "unix"})
		if err != nil {
			t.Fatalf("listen control socket: %v", err)
		}
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			for {
				conn, err := ln.AcceptUnix()
				if err != nil {
					return
				}
				scanner := bufio.NewScanner(conn)
				if !scanner.Scan() {
					_ = conn.Close()
					continue
				}
				var req struct {
					Op    string `json:"op"`
					Token string `json:"token"`
					URL   string `json:"url"`
				}
				_ = json.Unmarshal(scanner.Bytes(), &req)
				var resp map[string]any
				stopAfter := false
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
						stopAfter = true
					case "doctor":
						resp = map[string]any{"ok": true}
					}
				}
				if encoded, err := json.Marshal(resp); err == nil {
					_, _ = conn.Write(append(encoded, '\n'))
				}
				_ = conn.Close()
				if stopAfter {
					_ = ln.Close()
					_ = os.Remove(ctlPath)
					return
				}
			}
		}()
		return ln, serverDone
	}

	drvLn, err := net.ListenUnix("unix", &net.UnixAddr{Name: m.SocketPath(), Net: "unix"})
	if err != nil {
		t.Fatalf("listen mock cua socket: %v", err)
	}
	defer func() {
		_ = drvLn.Close()
		_ = os.Remove(m.SocketPath())
	}()
	go func() {
		for {
			conn, err := drvLn.AcceptUnix()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(conn)
			if sc.Scan() {
				_, _ = conn.Write([]byte(`{"ok":true,"result":{"content":[],"structuredContent":{"windows":[]}}}` + "\n"))
			}
			_ = conn.Close()
		}
	}()

	ln, serverDone := startMockControl()
	defer func() {
		_ = ln.Close()
		_ = os.Remove(ctlPath)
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

	// Launching browser via desktop_manage registers the CDP port with netguard.
	if _, err := m.Call(ctx, "desktop_manage", map[string]any{"action": "launch_browser", "url": "about:blank"}); err != nil {
		t.Fatalf("desktop_manage launch_browser: %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected ErrBlockedPort after browser launch, got: %v", err)
	}
	if err := netguard.SafeDialControl("tcp", fmt.Sprintf("127.0.0.1:%d", testPort), nil); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected SafeDialControl ErrBlockedPort, got: %v", err)
	}

	// Stopping clears the blocked CDP port.
	if _, err := m.Call(ctx, "desktop_manage", map[string]any{"action": "stop"}); err != nil {
		t.Fatalf("desktop_manage stop: %v", err)
	}
	<-serverDone
	if err := netguard.ValidateFetchURL(ctx, cdpURL); err != nil {
		t.Fatalf("expected port %d to be unblocked after stop, got: %v", testPort, err)
	}

	// Status (ping) discovers a running browser's CDP port and registers it; subsequent status clears it when stopped.
	ln, serverDone = startMockControl()
	browserRunning.Store(true)
	if _, err := m.Call(ctx, "desktop_manage", map[string]any{"action": "status"}); err != nil {
		t.Fatalf("desktop_manage status (running): %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("expected ErrBlockedPort after status with running browser, got: %v", err)
	}
	browserRunning.Store(false)
	if _, err := m.Call(ctx, "desktop_manage", map[string]any{"action": "status"}); err != nil {
		t.Fatalf("desktop_manage status (stopped): %v", err)
	}
	if err := netguard.ValidateFetchURL(ctx, cdpURL); err != nil {
		t.Fatalf("expected port %d unblocked after status shows browser stopped, got: %v", testPort, err)
	}

	_ = ln.Close()
	<-serverDone
}
