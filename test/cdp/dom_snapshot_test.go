package cdp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func assertUnifiedDOMSnapshotResponse(t *testing.T, expectedProtocol string, resp any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("%s: marshal response: %v", expectedProtocol, err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("%s: unmarshal response: %v", expectedProtocol, err)
	}
	if okVal, ok := envelope["ok"].(bool); !ok || !okVal {
		t.Fatalf("%s: expected ok=true, got %#v", expectedProtocol, envelope["ok"])
	}
	if proto, _ := envelope["protocol"].(string); proto != expectedProtocol {
		t.Fatalf("%s: expected protocol=%q, got %#v", expectedProtocol, expectedProtocol, envelope["protocol"])
	}
	if tid, _ := envelope["target_id"].(string); tid == "" {
		t.Fatalf("%s: expected non-empty target_id, got %#v", expectedProtocol, envelope["target_id"])
	}
	if _, hasLegacyHTML := envelope["html"]; hasLegacyHTML {
		t.Fatalf("%s: unexpected legacy html field in unified response: %s", expectedProtocol, string(raw))
	}
	snap, ok := envelope["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("%s: expected snapshot object, got %T (%s)", expectedProtocol, envelope["snapshot"], string(raw))
	}

	requiredKeys := []string{"title", "url", "text", "controls", "headings", "links"}
	if len(snap) != len(requiredKeys) {
		t.Fatalf("%s: expected exactly %d snapshot keys %v, got %d (%v)", expectedProtocol, len(requiredKeys), requiredKeys, len(snap), snap)
	}
	for _, k := range []string{"title", "url", "text"} {
		v, exists := snap[k]
		if !exists {
			t.Fatalf("%s: missing required string field %q", expectedProtocol, k)
		}
		if _, isStr := v.(string); !isStr {
			t.Fatalf("%s: field %q expected string, got %T (%#v)", expectedProtocol, k, v, v)
		}
	}

	checkArray := func(field string, requiredItemKeys []string) {
		v, exists := snap[field]
		if !exists {
			t.Fatalf("%s: missing required array field %q", expectedProtocol, field)
		}
		arr, isSlice := v.([]any)
		if !isSlice || arr == nil {
			t.Fatalf("%s: field %q expected non-null JSON array, got %T (%#v)", expectedProtocol, field, v, v)
		}
		for i, elem := range arr {
			obj, isObj := elem.(map[string]any)
			if !isObj {
				t.Fatalf("%s: %s[%d] expected object, got %T", expectedProtocol, field, i, elem)
			}
			if len(obj) != len(requiredItemKeys) {
				t.Fatalf("%s: %s[%d] expected keys %v, got %v", expectedProtocol, field, i, requiredItemKeys, obj)
			}
			for _, ik := range requiredItemKeys {
				iv, ok := obj[ik]
				if !ok {
					t.Fatalf("%s: %s[%d] missing key %q", expectedProtocol, field, i, ik)
				}
				if _, isStr := iv.(string); !isStr {
					t.Fatalf("%s: %s[%d].%s expected string, got %T", expectedProtocol, field, i, ik, iv)
				}
			}
		}
	}

	checkArray("controls", []string{"tag", "type", "name", "id", "text"})
	checkArray("headings", []string{"tag", "text"})
	checkArray("links", []string{"text", "href"})
	return snap
}

func TestNormalizeDOMSnapshotDefaultsAndShapes(t *testing.T) {
	cases := []struct {
		name string
		raw  any
	}{
		{name: "nil", raw: nil},
		{name: "empty_map", raw: map[string]any{}},
		{name: "null_arrays", raw: map[string]any{
			"title":    "Empty Page",
			"url":      "https://example.test/empty",
			"text":     "",
			"controls": nil,
			"headings": nil,
			"links":    nil,
		}},
		{name: "populated_map", raw: map[string]any{
			"title": "Demo",
			"url":   "https://example.test/demo",
			"text":  "Hello world",
			"controls": []any{
				map[string]any{"tag": "BUTTON", "type": "submit", "name": "go", "id": "submit-btn", "text": "Go"},
			},
			"headings": []any{
				map[string]any{"tag": "H1", "text": "Demo"},
			},
			"links": []any{
				map[string]any{"text": "Docs", "href": "/docs"},
			},
		}},
		{name: "struct_with_nil_slices", raw: cdp.PageDOMSnapshot{Title: "Struct"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := cdp.BuildDOMSnapshotResponse("cdp", "t-1", "", tc.raw)
			assertUnifiedDOMSnapshotResponse(t, "cdp", resp)
		})
	}
}

func TestBuildDOMSnapshotScript(t *testing.T) {
	s1 := cdp.BuildDOMSnapshotScript("", 100)
	if !strings.Contains(s1, ", 500)") {
		t.Fatalf("expected min max_chars clamp to 500, got: %s", s1)
	}
	s2 := cdp.BuildDOMSnapshotScript("main#app", 99999)
	if !strings.Contains(s2, `"main#app"`) || !strings.Contains(s2, ", 32000)") {
		t.Fatalf("expected selector and max_chars clamp to 32000, got: %s", s2)
	}
}

func TestDOMSnapshotSchemaAcrossBackends(t *testing.T) {
	t.Run("cdp", func(t *testing.T) {
		var returnEmpty atomic.Bool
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
					Title:                "Mock CDP",
					URL:                  "https://example.test/cdp",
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
						ID     int64          `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.Unmarshal(msg, &req); err != nil {
						return
					}
					var result any = map[string]any{}
					if req.Method == "Runtime.evaluate" {
						if returnEmpty.Load() {
							result = map[string]any{"result": map[string]any{"value": map[string]any{
								"title": "Empty CDP",
								"url":   "https://example.test/cdp-empty",
								"text":  "",
							}}}
						} else {
							result = map[string]any{"result": map[string]any{"value": map[string]any{
								"title":    "Mock CDP",
								"url":      "https://example.test/cdp",
								"text":     "CDP body text",
								"controls": []any{map[string]any{"tag": "BUTTON", "type": "button", "name": "run", "id": "btn1", "text": "Run"}},
								"headings": []any{map[string]any{"tag": "H1", "text": "CDP Heading"}},
								"links":    []any{map[string]any{"text": "Home", "href": "/"}},
							}}}
						}
					}
					respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
					if err := testWriteWSFrame(conn, false, respBytes); err != nil {
						return
					}
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client, err := cdp.New(t.TempDir(), srv.URL)
		if err != nil {
			t.Fatalf("New client: %v", err)
		}
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "dom_snapshot", "backend": "cdp"})
		if err != nil {
			t.Fatalf("cdp dom_snapshot: %v", err)
		}
		snap := assertUnifiedDOMSnapshotResponse(t, "cdp", resp)
		if snap["title"] != "Mock CDP" || len(snap["controls"].([]any)) != 1 || len(snap["headings"].([]any)) != 1 || len(snap["links"].([]any)) != 1 {
			t.Fatalf("cdp unexpected snapshot content: %#v", snap)
		}

		returnEmpty.Store(true)
		emptyResp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "dom_snapshot", "backend": "cdp", "selector": "#missing"})
		if err != nil {
			t.Fatalf("cdp empty dom_snapshot: %v", err)
		}
		emptySnap := assertUnifiedDOMSnapshotResponse(t, "cdp", emptyResp)
		if len(emptySnap["controls"].([]any)) != 0 || len(emptySnap["headings"].([]any)) != 0 || len(emptySnap["links"].([]any)) != 0 {
			t.Fatalf("cdp expected empty arrays, got: %#v", emptySnap)
		}
	})

	t.Run("bidi", func(t *testing.T) {
		var returnEmpty atomic.Bool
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
				case "script.evaluate":
					expr, _ := req.Params["expression"].(string)
					if expr == "document.title || ''" {
						result = map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": "Mock BiDi"}}
					} else if returnEmpty.Load() {
						result = map[string]any{"type": "success", "result": map[string]any{
							"type": "object",
							"value": []any{
								[]any{"title", map[string]any{"type": "string", "value": "Empty BiDi"}},
								[]any{"url", map[string]any{"type": "string", "value": "https://example.test/bidi-empty"}},
								[]any{"text", map[string]any{"type": "string", "value": ""}},
							},
						}}
					} else {
						result = map[string]any{"type": "success", "result": map[string]any{
							"type": "object",
							"value": []any{
								[]any{"title", map[string]any{"type": "string", "value": "Mock BiDi"}},
								[]any{"url", map[string]any{"type": "string", "value": "https://example.test/bidi"}},
								[]any{"text", map[string]any{"type": "string", "value": "BiDi body text"}},
								[]any{"controls", map[string]any{"type": "array", "value": []any{
									map[string]any{"type": "object", "value": []any{
										[]any{"tag", map[string]any{"type": "string", "value": "INPUT"}},
										[]any{"type", map[string]any{"type": "string", "value": "email"}},
										[]any{"name", map[string]any{"type": "string", "value": "user_email"}},
										[]any{"id", map[string]any{"type": "string", "value": "email-in"}},
										[]any{"text", map[string]any{"type": "string", "value": "Enter email"}},
									}},
								}}},
								[]any{"headings", map[string]any{"type": "array", "value": []any{
									map[string]any{"type": "object", "value": []any{
										[]any{"tag", map[string]any{"type": "string", "value": "H2"}},
										[]any{"text", map[string]any{"type": "string", "value": "BiDi Heading"}},
									}},
								}}},
								[]any{"links", map[string]any{"type": "array", "value": []any{
									map[string]any{"type": "object", "value": []any{
										[]any{"text", map[string]any{"type": "string", "value": "About"}},
										[]any{"href", map[string]any{"type": "string", "value": "/about"}},
									}},
								}}},
							},
						}}
					}
				}
				respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "type": "success", "result": result})
				if err := testWriteWSFrame(conn, false, respBytes); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		bidiURL := srv.URL + "/session"
		client, err := cdp.New(t.TempDir(), bidiURL)
		if err != nil {
			t.Fatalf("New bidi client: %v", err)
		}
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "dom_snapshot", "backend": "bidi"})
		if err != nil {
			t.Fatalf("bidi dom_snapshot: %v", err)
		}
		snap := assertUnifiedDOMSnapshotResponse(t, "bidi", resp)
		if snap["title"] != "Mock BiDi" || len(snap["controls"].([]any)) != 1 || len(snap["headings"].([]any)) != 1 || len(snap["links"].([]any)) != 1 {
			t.Fatalf("bidi unexpected snapshot content: %#v", snap)
		}

		returnEmpty.Store(true)
		emptyResp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "dom_snapshot", "backend": "bidi", "selector": "#missing"})
		if err != nil {
			t.Fatalf("bidi empty dom_snapshot: %v", err)
		}
		emptySnap := assertUnifiedDOMSnapshotResponse(t, "bidi", emptyResp)
		if len(emptySnap["controls"].([]any)) != 0 || len(emptySnap["headings"].([]any)) != 0 || len(emptySnap["links"].([]any)) != 0 {
			t.Fatalf("bidi expected empty arrays, got: %#v", emptySnap)
		}
	})

	t.Run("bridge", func(t *testing.T) {
		client, err := cdp.New(t.TempDir(), "")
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

		var returnEmpty atomic.Bool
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
				if req.Method != "dom_snapshot" {
					continue
				}
				var result any
				if returnEmpty.Load() {
					result = map[string]any{
						"target_id": "42",
						"snapshot": map[string]any{
							"title": "Empty Bridge",
							"url":   "https://example.test/bridge-empty",
							"text":  "",
						},
					}
				} else {
					result = map[string]any{
						"target_id": "42",
						"snapshot": map[string]any{
							"title":    "Mock Bridge",
							"url":      "https://example.test/bridge",
							"text":     "Bridge body text",
							"controls": []any{map[string]any{"tag": "SELECT", "type": "select-one", "name": "role", "id": "role-sel", "text": "Admin"}},
							"headings": []any{map[string]any{"tag": "H3", "text": "Bridge Heading"}},
							"links":    []any{map[string]any{"text": "Contact", "href": "/contact"}},
						},
					}
				}
				respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "ok": true, "result": result})
				if err := testWriteWSFrame(extConn, true, respBytes); err != nil {
					return
				}
			}
		}()

		testutil.WaitUntil(t, 2*time.Second, "bridge connection", func() bool {
			return client.BridgeStatus().Connected
		})

		resp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "dom_snapshot", "backend": "bridge"})
		if err != nil {
			t.Fatalf("bridge dom_snapshot: %v", err)
		}
		snap := assertUnifiedDOMSnapshotResponse(t, "bridge", resp)
		if snap["title"] != "Mock Bridge" || len(snap["controls"].([]any)) != 1 || len(snap["headings"].([]any)) != 1 || len(snap["links"].([]any)) != 1 {
			t.Fatalf("bridge unexpected snapshot content: %#v", snap)
		}

		returnEmpty.Store(true)
		emptyResp, err := client.Call(ctx, "browser_cdp", map[string]any{"action": "dom_snapshot", "backend": "bridge", "selector": "#missing"})
		if err != nil {
			t.Fatalf("bridge empty dom_snapshot: %v", err)
		}
		emptySnap := assertUnifiedDOMSnapshotResponse(t, "bridge", emptyResp)
		if len(emptySnap["controls"].([]any)) != 0 || len(emptySnap["headings"].([]any)) != 0 || len(emptySnap["links"].([]any)) != 0 {
			t.Fatalf("bridge expected empty arrays, got: %#v", emptySnap)
		}

		_ = extConn.Close()
		<-done
	})
}

func TestBiDiLaunchEnv(t *testing.T) {
	cases := []struct {
		name string
		in   []string
	}{
		{name: "missing", in: []string{"PATH=/usr/bin", "HOME=/tmp"}},
		{name: "disabled", in: []string{"PATH=/usr/bin", "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=0"}},
		{name: "duplicate", in: []string{"MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=0", "FOO=bar", "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cdp.BiDiLaunchEnv(tc.in)
			count := 0
			for _, kv := range got {
				if strings.HasPrefix(kv, "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=") {
					if kv != "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1" {
						t.Fatalf("unexpected value: %q", kv)
					}
					count++
				}
			}
			if count != 1 {
				t.Fatalf("expected exactly 1 MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1 entry, got %d in %v", count, got)
			}
		})
	}
}
