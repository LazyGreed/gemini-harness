package cdp_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

type wsFrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (fw *wsFrameWriter) sendJSON(v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		return
	}
	var frame []byte
	frame = append(frame, 0x81)
	switch {
	case len(payload) < 126:
		frame = append(frame, byte(len(payload)))
	case len(payload) < 65536:
		frame = append(frame, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		frame = append(frame, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(len(payload)))
		frame = append(frame, ext[:]...)
	}
	frame = append(frame, payload...)
	fw.mu.Lock()
	_, _ = fw.w.Write(frame)
	fw.mu.Unlock()
}

func readClientFrame(br *bufio.Reader) ([]byte, bool) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, false
	}
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, false
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, false
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return nil, false
		}
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, false
	}
	if masked {
		for i := range buf {
			buf[i] ^= mask[i%4]
		}
	}
	return buf, true
}

func startFakeCDPServer(t *testing.T, handler func(reqID int64, method string, params map[string]any, fw *wsFrameWriter)) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/130.0-intel"})
		case "/json/list":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/T1"
			_ = json.NewEncoder(w).Encode([]cdp.Target{
				{ID: "T1", Type: "page", Title: "Intel App", URL: "http://localhost:3000", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/T1":
			conn, rw, ok := acceptWebSocket(w, r)
			if !ok {
				return
			}
			defer conn.Close()
			fw := &wsFrameWriter{w: conn}
			for {
				buf, ok := readClientFrame(rw.Reader)
				if !ok {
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
				handler(req.ID, req.Method, req.Params, fw)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAccessibilitySnapshotPruningAndBounds(t *testing.T) {
	rawAX := []map[string]any{
		{
			"nodeId":   "1",
			"ignored":  false,
			"role":     map[string]any{"type": "role", "value": "RootWebArea"},
			"name":     map[string]any{"type": "computedString", "value": "Dashboard"},
			"childIds": []string{"2", "3"},
		},
		{
			"nodeId":   "2",
			"ignored":  true,
			"role":     map[string]any{"type": "role", "value": "generic"},
			"childIds": []string{"4"},
		},
		{
			"nodeId":   "3",
			"ignored":  false,
			"role":     map[string]any{"type": "role", "value": "generic"},
			"childIds": []string{"5"},
		},
		{
			"nodeId":           "4",
			"ignored":          false,
			"role":             map[string]any{"type": "role", "value": "button"},
			"name":             map[string]any{"type": "computedString", "value": "Submit"},
			"backendDOMNodeId": 104,
			"properties": []map[string]any{
				{"name": "focusable", "value": map[string]any{"type": "boolean", "value": true}},
				{"name": "disabled", "value": map[string]any{"type": "boolean", "value": false}},
			},
		},
		{
			"nodeId":           "5",
			"ignored":          false,
			"role":             map[string]any{"type": "role", "value": "textbox"},
			"name":             map[string]any{"type": "computedString", "value": "Email"},
			"value":            map[string]any{"type": "string", "value": "user@example.com"},
			"backendDOMNodeId": 105,
			"properties": []map[string]any{
				{"name": "focusable", "value": map[string]any{"type": "boolean", "value": true}},
				{"name": "disabled", "value": map[string]any{"type": "boolean", "value": true}},
			},
		},
	}

	srv := startFakeCDPServer(t, func(reqID int64, method string, _ map[string]any, fw *wsFrameWriter) {
		switch method {
		case "Accessibility.getFullAXTree":
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{"nodes": rawAX}})
		default:
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
		}
	})

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Full pruned snapshot: ignored (2) and empty generic (3) should be hoisted, leaving RootWebArea -> [button, textbox].
	snap, err := client.AccessibilitySnapshot(context.Background(), cdp.AXSnapshotOptions{})
	if err != nil {
		t.Fatalf("AccessibilitySnapshot: %v", err)
	}
	if snap.TotalRawNodes != 5 || snap.KeptNodes != 3 || snap.Truncated {
		t.Fatalf("unexpected snapshot counts: %+v", snap)
	}
	if len(snap.Nodes) != 1 || snap.Nodes[0].Role != "RootWebArea" || len(snap.Nodes[0].Children) != 2 {
		t.Fatalf("unexpected pruned AX tree: %+v", snap.Nodes)
	}
	btn := snap.Nodes[0].Children[0]
	if btn.Role != "button" || btn.Name != "Submit" || !btn.Focusable || btn.Disabled || btn.BackendDOMNodeID != 104 {
		t.Fatalf("unexpected button node: %+v", btn)
	}
	tb := snap.Nodes[0].Children[1]
	if tb.Role != "textbox" || tb.Value != "user@example.com" || !tb.Disabled || tb.BackendDOMNodeID != 105 {
		t.Fatalf("unexpected textbox node: %+v", tb)
	}

	// Node cap truncation.
	capped, err := client.AccessibilitySnapshot(context.Background(), cdp.AXSnapshotOptions{MaxNodes: 2})
	if err != nil {
		t.Fatalf("capped AccessibilitySnapshot: %v", err)
	}
	if capped.KeptNodes != 2 || !capped.Truncated {
		t.Fatalf("expected truncation at MaxNodes=2, got %+v", capped)
	}

	// InteractiveOnly via Call action.
	callRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":           "accessibility_snapshot",
		"interactive_only": true,
	})
	if err != nil {
		t.Fatalf("Call accessibility_snapshot: %v", err)
	}
	m := callRes.(map[string]any)
	if m["ok"] != true {
		t.Fatalf("unexpected call result: %+v", m)
	}
	axSnap := m["snapshot"].(cdp.AXSnapshot)
	if axSnap.KeptNodes != 2 || len(axSnap.Nodes) != 2 {
		t.Fatalf("expected 2 hoisted interactive nodes, got %+v", axSnap)
	}
}

func TestCaptureDOMSnapshotAndDOMDiff(t *testing.T) {
	var callNum int
	var mu sync.Mutex

	beforeTree := map[string]any{
		"url":        "http://localhost:3000",
		"title":      "Before",
		"node_count": 3,
		"root": map[string]any{
			"tag": "body",
			"children": []map[string]any{
				{"tag": "h1", "id": "title", "text": "Hello", "attributes": map[string]any{"class": "hero"}},
				{"tag": "button", "id": "save", "text": "Save", "attributes": map[string]any{"disabled": "true"}},
				{"tag": "p", "id": "old-note", "text": "Deprecated"},
			},
		},
	}
	afterTree := map[string]any{
		"url":        "http://localhost:3000",
		"title":      "After",
		"node_count": 3,
		"root": map[string]any{
			"tag": "body",
			"children": []map[string]any{
				{"tag": "h1", "id": "title", "text": "Hello World", "attributes": map[string]any{"class": "hero active"}},
				{"tag": "button", "id": "save", "text": "Save", "attributes": map[string]any{}},
				{"tag": "div", "id": "banner", "text": "Saved!"},
			},
		},
	}

	srv := startFakeCDPServer(t, func(reqID int64, method string, _ map[string]any, fw *wsFrameWriter) {
		if method == "Runtime.evaluate" {
			mu.Lock()
			callNum++
			n := callNum
			mu.Unlock()
			val := beforeTree
			if n >= 2 {
				val = afterTree
			}
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{"result": map[string]any{"value": val}}})
			return
		}
		fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
	})

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	before, err := client.CaptureDOMSnapshot(context.Background())
	if err != nil {
		t.Fatalf("CaptureDOMSnapshot before: %v", err)
	}
	after, err := client.CaptureDOMSnapshot(context.Background())
	if err != nil {
		t.Fatalf("CaptureDOMSnapshot after: %v", err)
	}

	diff, err := client.DOMDiff(context.Background(), before, after)
	if err != nil {
		t.Fatalf("DOMDiff: %v", err)
	}
	if !diff.Changed || diff.Added != 1 || diff.Removed != 1 || diff.AttrChanged != 2 || diff.TextChanged != 1 {
		t.Fatalf("unexpected diff summary: %+v", diff)
	}

	// Identical diff reports Changed == false.
	sameDiff, err := client.DOMDiff(context.Background(), before, before)
	if err != nil {
		t.Fatalf("identical DOMDiff: %v", err)
	}
	if sameDiff.Changed || len(sameDiff.Changes) != 0 {
		t.Fatalf("expected no changes for identical snapshots, got %+v", sameDiff)
	}

	// Call tool action dom_diff with live after capture.
	toolRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "dom_diff",
		"before": before,
	})
	if err != nil {
		t.Fatalf("Call dom_diff: %v", err)
	}
	resMap := toolRes.(map[string]any)
	if resMap["ok"] != true {
		t.Fatalf("unexpected dom_diff tool result: %+v", resMap)
	}
	toolDiff := resMap["diff"].(cdp.DOMDiffResult)
	if toolDiff.Added != 1 || toolDiff.Removed != 1 || toolDiff.TextChanged != 1 {
		t.Fatalf("unexpected tool dom_diff: %+v", toolDiff)
	}
}

func TestConsoleErrorsCollectionAndRingBuffer(t *testing.T) {
	var sentEvents bool
	var mu sync.Mutex

	srv := startFakeCDPServer(t, func(reqID int64, method string, _ map[string]any, fw *wsFrameWriter) {
		fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
		if method == "Log.enable" {
			mu.Lock()
			already := sentEvents
			sentEvents = true
			mu.Unlock()
			if !already {
				// Push an info log (should NOT enter consoleErrors), an error, a warning, an exception, and a Log.entryAdded.
				fw.sendJSON(map[string]any{
					"method": "Runtime.consoleAPICalled",
					"params": map[string]any{
						"type": "log",
						"args": []map[string]any{{"value": "ignorable info"}},
					},
				})
				fw.sendJSON(map[string]any{
					"method": "Runtime.consoleAPICalled",
					"params": map[string]any{
						"type": "error",
						"args": []map[string]any{{"value": "failed to load"}},
						"stackTrace": map[string]any{
							"callFrames": []map[string]any{{"url": "http://localhost:3000/app.js", "lineNumber": 41}},
						},
					},
				})
				fw.sendJSON(map[string]any{
					"method": "Runtime.consoleAPICalled",
					"params": map[string]any{
						"type": "warning",
						"args": []map[string]any{{"value": "deprecated api"}},
					},
				})
				fw.sendJSON(map[string]any{
					"method": "Runtime.exceptionThrown",
					"params": map[string]any{
						"exceptionDetails": map[string]any{
							"text":       "Uncaught TypeError",
							"url":        "http://localhost:3000/app.js",
							"lineNumber": 9,
							"exception":  map[string]any{"description": "TypeError: boom"},
						},
					},
				})
				fw.sendJSON(map[string]any{
					"method": "Log.entryAdded",
					"params": map[string]any{
						"entry": map[string]any{
							"source":     "network",
							"level":      "error",
							"text":       "500 Internal Server Error",
							"url":        "http://localhost:3000/api",
							"lineNumber": 0,
						},
					},
				})
			}
		}
	})

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var res cdp.ConsoleErrorsResult
	testutil.WaitUntil(t, 2*time.Second, "4 console error/warning entries captured", func() bool {
		var err error
		res, err = client.ConsoleErrors(context.Background(), cdp.ConsoleErrorsOptions{})
		return err == nil && res.Count == 4
	})

	if res.ErrorCount != 3 || res.WarningCount != 1 {
		t.Fatalf("unexpected error/warning counts: %+v", res)
	}

	// Exclude warnings via option.
	noWarn := false
	errOnly, err := client.ConsoleErrors(context.Background(), cdp.ConsoleErrorsOptions{
		IncludeWarnings: &noWarn,
	})
	if err != nil {
		t.Fatalf("ConsoleErrors without warnings: %v", err)
	}
	if errOnly.Count != 3 || errOnly.WarningCount != 0 {
		t.Fatalf("expected 3 errors without warnings, got %+v", errOnly)
	}

	// Clear via Call action.
	callRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action": "console_errors",
		"clear":  true,
	})
	if err != nil {
		t.Fatalf("Call console_errors: %v", err)
	}
	if callRes.(map[string]any)["count"] != 4 {
		t.Fatalf("expected 4 entries before clear, got %+v", callRes)
	}
	afterClear, err := client.ConsoleErrors(context.Background(), cdp.ConsoleErrorsOptions{})
	if err != nil {
		t.Fatalf("ConsoleErrors after clear: %v", err)
	}
	if afterClear.Count != 0 {
		t.Fatalf("expected 0 entries after clear, got %+v", afterClear)
	}
}

func TestConsoleErrorsRingBufferCap(t *testing.T) {
	var sent bool
	var mu sync.Mutex

	srv := startFakeCDPServer(t, func(reqID int64, method string, _ map[string]any, fw *wsFrameWriter) {
		fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
		if method == "Log.enable" {
			mu.Lock()
			already := sent
			sent = true
			mu.Unlock()
			if !already {
				for i := 1; i <= 215; i++ {
					fw.sendJSON(map[string]any{
						"method": "Runtime.consoleAPICalled",
						"params": map[string]any{
							"type": "error",
							"args": []map[string]any{{"value": fmt.Sprintf("err-%d", i)}},
						},
					})
				}
			}
		}
	})

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var res cdp.ConsoleErrorsResult
	testutil.WaitUntil(t, 2*time.Second, "ring buffer capped at 200 with newest entry err-215", func() bool {
		var err error
		res, err = client.ConsoleErrors(context.Background(), cdp.ConsoleErrorsOptions{Limit: 200})
		return err == nil && res.Count == 200 && res.Entries[len(res.Entries)-1].Text == "err-215"
	})
	if res.Entries[0].Text != "err-16" {
		t.Fatalf("expected oldest retained entry err-16, got %q", res.Entries[0].Text)
	}
}

func TestResponsiveVerifyPresetsAndDiagnostics(t *testing.T) {
	var mu sync.Mutex
	var currentWidth int
	var resizedWidths []int
	var clearedOverride bool

	srv := startFakeCDPServer(t, func(reqID int64, method string, params map[string]any, fw *wsFrameWriter) {
		switch method {
		case "Emulation.setDeviceMetricsOverride":
			mu.Lock()
			if w, ok := params["width"].(float64); ok {
				currentWidth = int(w)
				resizedWidths = append(resizedWidths, currentWidth)
			}
			w := currentWidth
			mu.Unlock()
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
			// Inject a console error specifically on tablet width (768).
			if w == 768 {
				fw.sendJSON(map[string]any{
					"method": "Runtime.consoleAPICalled",
					"params": map[string]any{
						"type": "error",
						"args": []map[string]any{{"value": "tablet layout error"}},
					},
				})
			}
		case "Emulation.clearDeviceMetricsOverride":
			mu.Lock()
			clearedOverride = true
			mu.Unlock()
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
		case "Runtime.evaluate":
			mu.Lock()
			w := currentWidth
			mu.Unlock()
			var audit map[string]any
			switch w {
			case 375:
				audit = map[string]any{
					"horizontal_overflow": true,
					"scroll_width":        450,
					"client_width":        375,
					"clipped_elements": []map[string]any{
						{
							"tag":            "div",
							"id":             "hero-card",
							"overflow_x":     75,
							"rect_right":     450,
							"viewport_width": 375,
						},
					},
				}
			default:
				audit = map[string]any{
					"horizontal_overflow": false,
					"scroll_width":        w,
					"client_width":        w,
					"clipped_elements":    []map[string]any{},
				}
			}
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{"result": map[string]any{"value": audit}}})
		default:
			fw.sendJSON(map[string]any{"id": reqID, "result": map[string]any{}})
		}
	})

	client, err := cdp.New(t.TempDir(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Default presets (mobile 375x812, tablet 768x1024, desktop 1440x900).
	res, err := client.ResponsiveVerify(context.Background(), nil)
	if err != nil {
		t.Fatalf("ResponsiveVerify: %v", err)
	}
	if res.Passed {
		t.Fatalf("expected overall Passed=false due to mobile overflow/tablet error: %+v", res)
	}
	if len(res.Viewports) != 3 {
		t.Fatalf("expected 3 default viewports, got %d", len(res.Viewports))
	}
	// Mobile fails due to overflow + clipped element.
	mobile := res.Viewports[0]
	if mobile.Passed || !mobile.HorizontalOverflow || len(mobile.ClippedElements) != 1 || mobile.ClippedElements[0].ID != "hero-card" {
		t.Fatalf("unexpected mobile report: %+v", mobile)
	}
	// Tablet fails due to console error raised during tablet resize.
	tablet := res.Viewports[1]
	if tablet.Passed || len(tablet.ConsoleErrors) != 1 || tablet.ConsoleErrors[0].Text != "tablet layout error" {
		t.Fatalf("unexpected tablet report: %+v", tablet)
	}
	// Desktop passes cleanly.
	desktop := res.Viewports[2]
	if !desktop.Passed || desktop.HorizontalOverflow || len(desktop.ClippedElements) != 0 {
		t.Fatalf("unexpected desktop report: %+v", desktop)
	}

	mu.Lock()
	gotWidths := append([]int(nil), resizedWidths...)
	gotCleared := clearedOverride
	mu.Unlock()
	if fmt.Sprint(gotWidths) != "[375 768 1440]" {
		t.Fatalf("unexpected resized widths: %v", gotWidths)
	}
	if !gotCleared {
		t.Fatal("expected Emulation.clearDeviceMetricsOverride to be called")
	}

	// Tool action responsive_verify with desktop preset only -> passes.
	callRes, err := client.Call(context.Background(), "browser_cdp", map[string]any{
		"action":    "responsive_verify",
		"viewports": []any{"desktop"},
	})
	if err != nil {
		t.Fatalf("Call responsive_verify: %v", err)
	}
	if callRes.(map[string]any)["passed"] != true {
		t.Fatalf("expected desktop-only responsive_verify to pass: %+v", callRes)
	}

	// Reject invalid viewport dimensions.
	if _, err := client.ResponsiveVerify(context.Background(), []cdp.Viewport{{Name: "bad", Width: 0, Height: 600}}); err == nil {
		t.Fatal("expected error for non-positive viewport width")
	}
}
