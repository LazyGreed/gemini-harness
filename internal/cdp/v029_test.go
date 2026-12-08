package cdp

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type mockWSReq struct {
	ID     int64          `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

func readWSFrame(br *bufio.Reader) ([]byte, byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, 0, err
	}
	opcode := hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7F)
	if n == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, 0, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	} else if n == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, 0, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return nil, 0, err
		}
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, 0, err
	}
	if masked {
		for i := range buf {
			buf[i] ^= mask[i%4]
		}
	}
	return buf, opcode, nil
}

func writeWSJSON(conn io.Writer, payload any) error {
	resp, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var frame []byte
	frame = append(frame, 0x81)
	if len(resp) < 126 {
		frame = append(frame, byte(len(resp)))
	} else {
		frame = append(frame, 126, byte(len(resp)>>8), byte(len(resp)))
	}
	frame = append(frame, resp...)
	_, err = conn.Write(frame)
	return err
}

func TestCDPResizeAction(t *testing.T) {
	var (
		mu         sync.Mutex
		emulations []map[string]any
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-resize"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]Target{
				{ID: "T1", Type: "page", Title: "App", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			for {
				buf, opcode, err := readWSFrame(rw.Reader)
				if err != nil {
					return
				}
				if opcode == 0x8 {
					return
				}
				var req mockWSReq
				if json.Unmarshal(buf, &req) != nil {
					continue
				}
				if req.Method == "Emulation.setDeviceMetricsOverride" {
					mu.Lock()
					emulations = append(emulations, req.Params)
					mu.Unlock()
				}
				_ = writeWSJSON(conn, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Default desktop viewport (1280x720, dsf=1, mobile=false).
	res, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "resize",
	})
	if err != nil {
		t.Fatalf("default resize failed: %v", err)
	}
	m := res.(map[string]any)
	if m["ok"] != true || m["width"] != 1280 || m["height"] != 720 || m["device_scale_factor"] != float64(1) || m["mobile"] != false {
		t.Fatalf("unexpected default resize response: %+v", m)
	}

	// Custom mobile viewport.
	res, err = client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":              "resize",
		"width":               390,
		"height":              844,
		"device_scale_factor": 2.5,
		"mobile":              true,
	})
	if err != nil {
		t.Fatalf("mobile resize failed: %v", err)
	}
	m = res.(map[string]any)
	if m["ok"] != true || m["width"] != 390 || m["height"] != 844 || m["device_scale_factor"] != 2.5 || m["mobile"] != true {
		t.Fatalf("unexpected mobile resize response: %+v", m)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(emulations) != 2 {
		t.Fatalf("expected 2 Emulation.setDeviceMetricsOverride calls, got %d", len(emulations))
	}
	if emulations[0]["width"] != float64(1280) || emulations[0]["height"] != float64(720) || emulations[0]["deviceScaleFactor"] != float64(1) || emulations[0]["mobile"] != false {
		t.Fatalf("unexpected default CDP params: %+v", emulations[0])
	}
	if emulations[1]["width"] != float64(390) || emulations[1]["height"] != float64(844) || emulations[1]["deviceScaleFactor"] != 2.5 || emulations[1]["mobile"] != true {
		t.Fatalf("unexpected mobile CDP params: %+v", emulations[1])
	}
}

func TestCDPProjectIsolationAndCloseProject(t *testing.T) {
	var (
		mu             sync.Mutex
		nextCtx        int
		nextTarget     int
		targets        = map[string]Target{}
		targetCtx      = map[string]string{}
		disposedCtxs   []string
		targetRequests = map[string][]string{}
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		switch {
		case r.URL.Path == "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser":              "Chrome/130.0-isolated",
				"webSocketDebuggerUrl": wsBase + "/devtools/browser/B1",
			})
		case r.URL.Path == "/json/list":
			mu.Lock()
			list := make([]Target, 0, len(targets)+1)
			list = append(list, Target{
				ID:                   "DEFAULT",
				Type:                 "page",
				Title:                "Default",
				URL:                  "about:blank",
				WebSocketDebuggerURL: wsBase + "/devtools/page/DEFAULT",
			})
			for _, tgt := range targets {
				list = append(list, tgt)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(list)
		case r.URL.Path == "/devtools/browser/B1":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			for {
				buf, opcode, err := readWSFrame(rw.Reader)
				if err != nil || opcode == 0x8 {
					return
				}
				var req mockWSReq
				if json.Unmarshal(buf, &req) != nil {
					continue
				}
				var result map[string]any
				switch req.Method {
				case "Target.createBrowserContext":
					mu.Lock()
					nextCtx++
					ctxID := fmt.Sprintf("CTX-%d", nextCtx)
					mu.Unlock()
					result = map[string]any{"browserContextId": ctxID}
				case "Target.createTarget":
					ctxID, _ := req.Params["browserContextId"].(string)
					mu.Lock()
					nextTarget++
					tid := fmt.Sprintf("T-P%d", nextTarget)
					targets[tid] = Target{
						ID:                   tid,
						Type:                 "page",
						Title:                "Project " + ctxID,
						URL:                  "about:blank",
						WebSocketDebuggerURL: wsBase + "/devtools/page/" + tid,
					}
					targetCtx[tid] = ctxID
					mu.Unlock()
					result = map[string]any{"targetId": tid}
				case "Target.disposeBrowserContext":
					ctxID, _ := req.Params["browserContextId"].(string)
					mu.Lock()
					disposedCtxs = append(disposedCtxs, ctxID)
					for tid, cID := range targetCtx {
						if cID == ctxID {
							delete(targets, tid)
							delete(targetCtx, tid)
						}
					}
					mu.Unlock()
					result = map[string]any{}
				default:
					result = map[string]any{}
				}
				_ = writeWSJSON(conn, map[string]any{"id": req.ID, "result": result})
			}
		case strings.HasPrefix(r.URL.Path, "/devtools/page/"):
			tid := strings.TrimPrefix(r.URL.Path, "/devtools/page/")
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			for {
				buf, opcode, err := readWSFrame(rw.Reader)
				if err != nil || opcode == 0x8 {
					return
				}
				var req mockWSReq
				if json.Unmarshal(buf, &req) != nil {
					continue
				}
				mu.Lock()
				targetRequests[tid] = append(targetRequests[tid], req.Method)
				mu.Unlock()
				_ = writeWSJSON(conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": tid}},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Project A navigates -> lazily creates CTX-1 & T-P1.
	resA, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "navigate",
		"project_id": "proj-a",
		"url":        "http://localhost:3001",
	})
	if err != nil {
		t.Fatalf("proj-a navigate failed: %v", err)
	}
	tidA := resA.(map[string]any)["target_id"].(string)
	if tidA == "DEFAULT" || tidA == "" {
		t.Fatalf("expected isolated target for proj-a, got %q", tidA)
	}

	// Project B evaluates -> lazily creates CTX-2 & T-P2.
	resB, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "eval",
		"project_id": "proj-b",
		"expression": "document.title",
	})
	if err != nil {
		t.Fatalf("proj-b eval failed: %v", err)
	}
	tidB := resB.(map[string]any)["target_id"].(string)
	if tidB == tidA || tidB == "DEFAULT" || tidB == "" {
		t.Fatalf("expected distinct isolated target for proj-b, got %q (proj-a=%q)", tidB, tidA)
	}

	// Calling targets with project_id filters to that project's target.
	tgtRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "targets",
		"project_id": "proj-a",
	})
	if err != nil {
		t.Fatalf("proj-a targets failed: %v", err)
	}
	tgtMap := tgtRes.(map[string]any)
	projTargets := tgtMap["targets"].([]Target)
	if len(projTargets) != 1 || projTargets[0].ID != tidA {
		t.Fatalf("expected targets filtered to %q, got %+v", tidA, projTargets)
	}
	if tgtMap["browser_context_id"] == "" {
		t.Fatalf("expected browser_context_id for proj-a, got %+v", tgtMap)
	}

	// Close only proj-a via close_project; proj-b must remain alive and intact!
	closeARes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "close_project",
		"project_id": "proj-a",
	})
	if err != nil {
		t.Fatalf("close_project proj-a failed: %v", err)
	}
	if closeARes.(map[string]any)["disposed"] != true {
		t.Fatalf("expected proj-a context disposed, got %+v", closeARes)
	}

	client.mu.RLock()
	_, aCtxExists := client.projectContexts["proj-a"]
	_, aTgtExists := client.projectTargets["proj-a"]
	_, aSessExists := client.sessions[tidA]
	bCtxID := client.projectContexts["proj-b"]
	bTgtID := client.projectTargets["proj-b"]
	bSess := client.sessions[tidB]
	client.mu.RUnlock()

	if aCtxExists || aTgtExists || aSessExists {
		t.Fatalf("expected proj-a cleaned up, got ctx=%v tgt=%v sess=%v", aCtxExists, aTgtExists, aSessExists)
	}
	if bCtxID == "" || bTgtID != tidB || bSess == nil || bSess.isClosed() {
		t.Fatalf("expected proj-b untouched, got ctx=%q tgt=%q sess=%v", bCtxID, bTgtID, bSess)
	}

	// Project B can still run commands after proj-a is closed.
	if _, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "resize",
		"project_id": "proj-b",
		"width":      800,
		"height":     600,
	}); err != nil {
		t.Fatalf("proj-b resize after proj-a close failed: %v", err)
	}

	// Close proj-b via close with project_id.
	closeBRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "close",
		"project_id": "proj-b",
	})
	if err != nil {
		t.Fatalf("close with project_id proj-b failed: %v", err)
	}
	if closeBRes.(map[string]any)["disposed"] != true {
		t.Fatalf("expected proj-b disposed, got %+v", closeBRes)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(disposedCtxs) != 2 {
		t.Fatalf("expected 2 disposed browser contexts, got %v", disposedCtxs)
	}
}

func TestCDPProjectIsolationFallbackWithoutBrowserWS(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		switch r.URL.Path {
		case "/json/version":
			// Intentionally omit webSocketDebuggerUrl to trigger fallback.
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-no-browser-ws"})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]Target{
				{ID: "T1", Type: "page", Title: "Tab 1", URL: "about:blank", WebSocketDebuggerURL: wsBase + "/devtools/page/T1"},
				{ID: "T2", Type: "page", Title: "Tab 2", URL: "about:blank", WebSocketDebuggerURL: wsBase + "/devtools/page/T2"},
			})
		case "/devtools/page/T1", "/devtools/page/T2":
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

	client, err := New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	res1, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "eval",
		"project_id": "alpha",
		"expression": "1+1",
	})
	if err != nil {
		t.Fatalf("alpha fallback eval failed: %v", err)
	}
	res2, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":     "eval",
		"project_id": "beta",
		"expression": "2+2",
	})
	if err != nil {
		t.Fatalf("beta fallback eval failed: %v", err)
	}
	t1 := res1.(map[string]any)["target_id"].(string)
	t2 := res2.(map[string]any)["target_id"].(string)
	if t1 == t2 {
		t.Fatalf("expected fallback to assign distinct available targets, got both %q", t1)
	}
}

func TestCDPIdleReaperCleanup(t *testing.T) {
	client, err := New(t.TempDir(), "http://127.0.0.1:9222")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Verify lastUsed updates on Call.
	before := time.Now().Add(-time.Hour)
	client.mu.Lock()
	client.lastUsed = before
	client.mu.Unlock()

	// Any Call (even targets against an offline endpoint) updates lastUsed.
	_, _ = client.Call(context.Background(), "browser_cdp", map[string]any{"action": "targets"})
	client.mu.RLock()
	after := client.lastUsed
	client.mu.RUnlock()
	if !after.After(before) {
		t.Fatalf("expected Call to update lastUsed (before=%v, after=%v)", before, after)
	}

	// Start a harmless dummy managed process & profile dir to verify idle reaper kills it.
	managedDir := t.TempDir()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start dummy process: %v", err)
	}

	client.mu.Lock()
	client.managedCmd = cmd
	client.managedDir = managedDir
	client.lastUsed = time.Now()
	client.mu.Unlock()

	// Configure a short idle timeout -> starts reaper immediately for running managedCmd.
	client.SetIdleTimeout(60 * time.Millisecond)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.RLock()
		stillManaged := client.managedCmd != nil
		client.mu.RUnlock()
		_, statErr := os.Stat(managedDir)
		if !stillManaged && os.IsNotExist(statErr) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	client.mu.RLock()
	stillManaged := client.managedCmd != nil
	client.mu.RUnlock()
	if stillManaged {
		t.Fatal("expected idle reaper to stop managed browser after idleTimeout")
	}

	if _, err := os.Stat(managedDir); !os.IsNotExist(err) {
		t.Fatalf("expected managedDir %q to be removed by idle reaper, stat err=%v", managedDir, err)
	}

	// Calling Close() after reaper finishes must return cleanly without deadlocking.
	if err := client.Close(); err != nil {
		t.Fatalf("Close() returned error: %v", err)
	}
}
