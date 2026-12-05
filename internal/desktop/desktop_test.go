package desktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if handled, err := RunInternal(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 4 && os.Args[1] == "__desktop-test-action" {
		manager, err := New(Config{Root: os.Args[2], Resolution: "640x480", ImageMode: "text_only"})
		if err == nil {
			_, err = manager.Call(context.Background(), "desktop_manage", map[string]any{"action": os.Args[3]})
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "gh-desktop-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func newTestManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func resultServer(t *testing.T, path string, reply func([]byte) []byte) *net.UnixListener {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			if line, err := readLine(conn, maxRequest); err == nil {
				_, _ = conn.Write(reply(line))
			}
			_ = conn.Close()
		}
	}()
	return listener
}

func TestCuratedProxy(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	ipc, err := privateDir(filepath.Dir(m.cfg.SocketPath), true)
	if err != nil {
		t.Fatal(err)
	}
	ipc.Close()
	if _, err := m.token(true); err != nil {
		t.Fatal(err)
	}
	control := resultServer(t, m.controlPath(), func(_ []byte) []byte { return []byte("{\"ok\":true}\n") })
	t.Cleanup(func() { _ = control.Close() })
	calls := make(chan driverRequest, 16)
	resultServer(t, m.cfg.SocketPath, func(line []byte) []byte {
		var req driverRequest
		if err := json.Unmarshal(line, &req); err == nil {
			calls <- req
		}
		if req.Name == "list_windows" {
			return []byte("{\"ok\":true,\"result\":{\"content\":[],\"structuredContent\":{\"windows\":[]}}}\n")
		}
		return append(bytes.Repeat([]byte{'x'}, maxResponse+1), '\n')
	})
	ctx := context.Background()
	names := Names()
	if len(names) != 43 || !names["cua_list_windows"] || names["cua_click"] || names["desktop_manage"] {
		t.Fatalf("unexpected curated names: %v", names)
	}
	delete(names, "cua_list_windows")
	if !Names()["cua_list_windows"] {
		t.Fatal("Names leaked permission map")
	}
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"cua_run_script", nil},
		{"cua_run_steps", map[string]any{"steps": []any{map[string]any{"tool": "move_cursor"}}}},
		{"cua_run_steps", map[string]any{"steps": []any{map[string]any{"run_script": map[string]any{}}}}},
		{"cua_get_window_state", map[string]any{"screenshot_out_file": "/tmp/bypass.png"}},
		{"cua_browser_set_input_files", map[string]any{"files": []string{"/desktop/files/link/sensitive"}}},
		{"cua_browser_download", map[string]any{"destination_root": "/desktop/files/link"}},
		{"cua_browser_download", nil},
		{"cua_type_text", map[string]any{"text": strings.Repeat("x", maxRequest)}},
	} {
		if _, err := m.Call(ctx, call.name, call.args); err == nil {
			t.Errorf("unexpectedly accepted %s", call.name)
		}
	}
	select {
	case call := <-calls:
		t.Fatalf("invalid request reached socket: %+v", call)
	default:
	}
	output, err := m.Call(ctx, "cua_list_windows", nil)
	if err != nil || output.(Result).IsError {
		t.Fatalf("curated read call: %v, %v", output, err)
	}
	if call := <-calls; call.Method != "call" || call.Name != "list_windows" || call.Args == nil || len(*call.Args) != 0 || call.SessionID == "" {
		t.Fatalf("invalid wire request: %+v", call)
	}
	if _, err := m.Call(ctx, "cua_click", nil); err == nil || !strings.Contains(err.Error(), "JSON frame exceeds") {
		t.Fatalf("oversized response was not refused: %v", err)
	}
}

func TestSocketSymlink(t *testing.T) {
	root := testRoot(t)
	target := filepath.Join(root, "target.sock")
	resultServer(t, target, func(_ []byte) []byte { return []byte("{}\n") })
	link := filepath.Join(root, "link.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := exchange(context.Background(), link, struct{}{}, &result); err == nil {
		t.Fatal("socket exchange followed a symlink")
	}
	if err := exchange(context.Background(), target, struct{}{}, &result); err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceAndHash(t *testing.T) {
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"multimodal", "text_only"} {
		t.Run(mode, func(t *testing.T) {
			m := newTestManager(t, Config{Root: testRoot(t), ImageMode: mode, MaxImageWidth: 3})
			ctx := WithTaskID(context.Background(), "test-task")
			result, err := m.capture(ctx, "cua_verify_state", map[string]any{"include_screenshot": true}, Result{
				Content:           []Content{{Type: "image", Data: base64.StdEncoding.EncodeToString(input.Bytes()), MIMEType: "image/png"}},
				StructuredContent: map[string]any{"passed": true, "window_title": "Synthetic window"},
			})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := m.listEvidence("test-task", 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("evidence %v, %v", rows, err)
			}
			row := rows[0]
			if row.Passed == nil || !*row.Passed || row.WindowTitle != "Synthetic window" || row.ScreenshotPath == "" || row.Metadata["width"] != float64(3) || row.Metadata["height"] != float64(2) {
				t.Fatalf("invalid row %+v", row)
			}
			data, err := os.ReadFile(filepath.Join(m.cfg.Root, row.ScreenshotPath))
			if err != nil || row.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
				t.Fatalf("screenshot digest mismatch: %v", err)
			}
			metadata := result.StructuredContent["evidence"].([]map[string]any)[0]
			if metadata["sha256"] != row.SHA256 {
				t.Fatalf("missing structured screenshot metadata: %v", metadata)
			}
			if (result.Content[0].Type == "image") != (mode == "multimodal") {
				t.Fatalf("unexpected image block in %s", mode)
			}
			if _, err := m.capture(ctx, "cua_get_window_state", nil, Result{Content: []Content{{Type: "text", Text: "synthetic tree"}}}); err != nil {
				t.Fatal(err)
			}
			rows, err = m.listEvidence("test-task", 1)
			if err != nil || len(rows) != 1 || rows[0].ScreenshotPath != "" || rows[0].Observations != "synthetic tree" {
				t.Fatalf("text-only observation: %v, %v", rows, err)
			}
		})
	}
}

func TestEvidenceDirectorySymlink(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	if err := os.Mkdir(filepath.Join(m.cfg.Root, ".harness"), 0700); err != nil {
		t.Fatal(err)
	}
	outside := testRoot(t)
	if err := os.Symlink(outside, filepath.Join(m.cfg.Root, ".harness", "evidence")); err != nil {
		t.Fatal(err)
	}
	row := evidence{ScreenshotPath: filepath.Join(screenshotsRelative, "fixture.jpg"), CreatedAt: time.Now()}
	if err := m.storeEvidence(&row, []byte("write must fail")); err == nil {
		t.Fatal("evidence followed a symlink")
	}
	if names, err := os.ReadDir(outside); err != nil || len(names) != 0 {
		t.Fatalf("unexpected outside output: %v, %v", names, err)
	}
}

func TestLifecycleValidation(t *testing.T) {
	root := testRoot(t)
	for _, cfg := range []Config{
		{Root: root, Display: "host:99"}, {Root: root, Resolution: "1x1"},
		{Root: root, SocketPath: ".harness/private/a.sock"}, {Root: root, SocketPath: "public/a.sock"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("accepted invalid configuration %+v", cfg)
		}
	}
	m := newTestManager(t, Config{Root: root})
	ctx := context.Background()
	status, err := m.Call(ctx, "desktop_manage", nil)
	if err != nil || status.(map[string]any)["running"] != false {
		t.Fatalf("initial status: %v, %v", status, err)
	}
	for _, args := range []map[string]any{{"action": "unknown"}, {"action": "launch_browser", "url": "--no-sandbox"}, {"action": "list_evidence", "limit": 1.5}} {
		if _, err := m.Call(ctx, "desktop_manage", args); err == nil {
			t.Errorf("accepted bad desktop arguments: %v", args)
		}
	}
	if _, err := m.Call(ctx, "desktop_manage", map[string]any{"action": "start"}); err == nil || !strings.Contains(err.Error(), "pinned cua-driver") {
		t.Fatalf("start must fail closed without the pinned driver: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Call(ctx, "desktop_manage", nil); err == nil {
		t.Fatal("a closed manager accepted a call")
	}
}

func TestConfigSeparatesIPCAndFixtures(t *testing.T) {
	root := testRoot(t)
	private := filepath.Join(root, ".harness", "private")
	fixtures := filepath.Join(private, fixtureDir)
	if err := os.MkdirAll(fixtures, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(private, "fixture-alias")
	if err := os.Symlink(fixtures, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, wantError string
	}{
		{"same", fixtures, "overlaps desktop fixtures"},
		{"descendant", fixtures + "/../" + fixtureDir + "/nested", "overlaps desktop fixtures"},
		{"ancestor", filepath.Dir(root), "overlaps desktop fixtures"},
		{"symlink", filepath.Join(alias, "not-created"), "desktop mount directory"},
		{"sibling with common prefix", fixtures + "-ipc", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Config{Root: root, SocketPath: tc.dir + "/cua.sock"})
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %q, got %v", tc.wantError, err)
			}
		})
	}
	if err := os.Remove(fixtures); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(private, "desktop-ipc"), fixtures); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Root: root}); err == nil || !strings.Contains(err.Error(), "desktop mount directory") {
		t.Fatalf("accepted a symlink at the fixture mount: %v", err)
	}
}

func TestStopRecoversClosedSockets(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	if _, err := m.token(true); err != nil {
		t.Fatal(err)
	}
	ipc, err := privateDir(filepath.Dir(m.cfg.SocketPath), true)
	if err != nil {
		t.Fatal(err)
	}
	ipc.Close()
	for _, path := range []string{m.cfg.SocketPath, m.controlPath()} {
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		listener.SetUnlinkOnClose(false)
		listener.Close()
	}
	if _, err := m.Call(context.Background(), "desktop_manage", map[string]any{"action": "stop"}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Dir(m.cfg.SocketPath)); err != nil || len(entries) != 0 {
		t.Fatalf("stale endpoints remained: %v, %v", entries, err)
	}
}

func TestBubblewrapDesktopSmoke(t *testing.T) {
	installed := os.Getenv("GEMINI_DESKTOP_TEST_DRIVER")
	if installed == "" {
		t.Skip("set GEMINI_DESKTOP_TEST_DRIVER to the pinned executable for a disposable Bubblewrap desktop")
	}
	root := testRoot(t)
	m := newTestManager(t, Config{Root: root, Resolution: "640x480", ImageMode: "text_only"})
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	bin := filepath.Join(root, ".harness", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, "/usr/bin/cp", "--reflink=auto", "--", installed, filepath.Join(bin, "cua-driver")).CombinedOutput(); err != nil {
		t.Fatalf("prepare pinned smoke driver: %s: %v", output, err)
	}
	fixtures := filepath.Join(m.private, fixtureDir)
	if err := os.MkdirAll(fixtures, 0700); err != nil {
		t.Fatal(err)
	}
	for name, title := range map[string]string{"index.html": "Desktop fixture one", "second.html": "Desktop fixture two"} {
		if err := os.WriteFile(filepath.Join(fixtures, name), []byte("<!doctype html><title>"+title+"</title>"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	call := func(name string, args map[string]any) any {
		t.Helper()
		res, err := m.Call(ctx, name, args)
		if err != nil {
			logs := filepath.Join(m.private, "desktop")
			for _, service := range []string{"supervisor", "xvfb", "dbus", "atspi", "cua_driver", "chromium"} {
				if data, err := os.ReadFile(filepath.Join(logs, service+".log")); err == nil && len(data) != 0 {
					t.Logf("%s: %.2500s", service, data)
				}
			}
			t.Fatalf("%s (%v): %v", name, args, err)
		}
		return res
	}
	status := call("desktop_manage", map[string]any{"action": "start"}).(map[string]any)
	if status["running"] != true {
		t.Fatalf("unexpected start status %v", status)
	}
	catalog, err := m.ToolSchemas(ctx)
	if err != nil || len(catalog) != len(Names())-1 {
		t.Fatalf("curated pinned driver catalog: %d tools, %v", len(catalog), err)
	}
	for _, entry := range catalog {
		annotation, ok := Names()[entry.Name]
		if !ok || annotation != entry.ReadOnly || bytes.Contains(entry.InputSchema, []byte(`"screenshot_out_file"`)) {
			t.Fatalf("unexpected schema for %s", entry.Name)
		}
	}
	size := call("cua_get_screen_size", nil).(Result)
	if size.IsError || len(size.Content) == 0 {
		t.Fatalf("screen size tool failed: %+v", size)
	}
	capture := call("cua_get_desktop_state", nil).(Result)
	if capture.IsError || capture.StructuredContent["evidence"] == nil {
		t.Fatalf("screenshot evidence missing: %+v", capture)
	}
	if capture.Content[0].Type == "image" {
		t.Fatal("text-only smoke leaked inline image content")
	}
	browser := call("desktop_manage", map[string]any{"action": "launch_browser", "url": "http://" + fixtureAddr + "/"}).(map[string]any)
	if browser["ok"] != true || browser["window_id"] == nil {
		t.Fatalf("Chromium was not registered by the WM: %v", browser)
	}
	window := map[string]any{"pid": browser["pid"], "window_id": browser["window_id"], "include_screenshot": false}
	state := call("cua_get_window_state", window).(Result)
	if state.IsError || state.StructuredContent["evidence"] == nil {
		t.Fatalf("AT-SPI2 window state failed: %+v", state)
	}
	frame := call("cua_set_window_frame", map[string]any{
		"pid": browser["pid"], "window_id": browser["window_id"], "x": 20, "y": 20, "width": 500, "height": 360,
	}).(Result)
	if frame.IsError {
		t.Fatalf("EWMH frame update failed: %+v", frame)
	}
	prepare := call("cua_browser_prepare", map[string]any{
		"pid": browser["pid"], "window_id": browser["window_id"], "strategy": map[string]any{"kind": "existing_profile"}, "session": "smoke",
	}).(Result)
	if prepared := structuredPayload(prepare); prepare.IsError || prepared["prepared"] != true {
		t.Fatalf("Cua Chromium attachment failed: %+v", prepare)
	}
	bind := call("cua_get_browser_state", map[string]any{"pid": browser["pid"], "window_id": browser["window_id"], "session": "smoke"}).(Result)
	fields := structuredPayload(bind)
	tabs, _ := fields["tabs"].([]any)
	if bind.IsError || fields["target_id"] == nil || len(tabs) == 0 {
		t.Fatalf("Cua Chromium browser state failed: %+v", bind)
	}
	tab, _ := tabs[0].(map[string]any)
	if tab["title"] != "Desktop fixture one" {
		t.Fatalf("Chromium did not render the local fixture: %v", tab)
	}
	navigation := call("cua_browser_navigate", map[string]any{
		"target_id": fields["target_id"], "tab_id": tab["tab_id"], "session": "smoke", "url": "http://" + fixtureAddr + "/second.html",
	}).(Result)
	if response := structuredPayload(navigation); navigation.IsError || response["refusal"] != nil {
		t.Fatalf("could not navigate between local fixtures: %+v", navigation)
	}
	second := call("cua_get_browser_state", map[string]any{"pid": browser["pid"], "window_id": browser["window_id"], "session": "smoke"}).(Result)
	if encoded, _ := json.Marshal(structuredPayload(second)); second.IsError || !bytes.Contains(encoded, []byte("Desktop fixture two")) {
		t.Fatalf("second fixture was not rendered: %+v", second)
	}
	t.Logf("Xvfb, private D-Bus, AT-SPI2, Cua capture, EWMH resize and Chromium fixture navigation ready: %+v", browser)
	if output, err := exec.CommandContext(ctx, os.Args[0], "__desktop-test-action", root, "stop").CombinedOutput(); err != nil {
		t.Fatalf("terminal stop failed: %s: %v", output, err)
	}
	select {
	case <-m.child.done:
		if m.child.err != nil {
			t.Fatalf("supervisor did not exit normally: %v", m.child.err)
		}
	case <-ctx.Done():
		t.Fatal("sandbox processes did not exit after terminal stop")
	}
	if _, err := os.Lstat(m.cfg.SocketPath); !os.IsNotExist(err) {
		t.Fatalf("driver socket remained after stop: %v", err)
	}
	status = call("desktop_manage", nil).(map[string]any)
	if status["running"] != false {
		t.Fatalf("unexpected stopped status %v", status)
	}
	for _, action := range []string{"start", "stop"} {
		if output, err := exec.CommandContext(ctx, os.Args[0], "__desktop-test-action", root, action).CombinedOutput(); err != nil {
			t.Fatalf("detached terminal %s failed: %s: %v", action, output, err)
		}
		status = call("desktop_manage", nil).(map[string]any)
		if status["running"] != (action == "start") {
			t.Fatalf("unexpected status after detached %s: %v", action, status)
		}
	}
}
