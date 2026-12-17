package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

func mcpTestRequest(s *gateway.Server, auth, body string, extra map[string]string) *httptest.ResponseRecorder {
	headers := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	if auth != "" {
		headers["Authorization"] = "Bearer " + auth
	}
	for key, value := range extra {
		headers[key] = value
	}
	return request(s, http.MethodPost, "/mcp", body, headers)
}

var localHeaders = map[string]string{"Host": "localhost:8765", "RemoteAddr": "127.0.0.1:49439"}

func TestMCPJSONFixtures(t *testing.T) {
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{
			{Name: "update", Description: "Write workspace data.", Properties: map[string]string{"value": "integer", "path": "string"}, Required: []string{"value", "path"}},
			{Name: "look", Description: "Read workspace data.", ReadOnly: true},
		},
		Resources: []gateway.Resource{{URI: "harness://workspace/identity", Name: "identity", MIMEType: "text/markdown"}},
		Call: func(ctx context.Context, name string, args map[string]any) (any, error) {
			if name == "look" {
				return nil, errors.New("workspace path unavailable")
			}
			return map[string]any{"ok": true, "principal": gateway.Principal(ctx), "value": args["value"]}, nil
		},
		ReadResource: func(ctx context.Context, uri string) (string, error) {
			if uri == "harness://workspace/missing" {
				return "", errors.New("not found")
			}
			return "Workspace identity for " + gateway.Principal(ctx), nil
		},
	})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]
	initialize := response[struct {
		Result map[string]any `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`, localHeaders), 200)
	if initialize.Result["protocolVersion"] != "2025-11-25" || initialize.Result["serverInfo"].(map[string]any)["name"] != "gemini-harness" {
		t.Fatal("incorrect initialize result")
	}
	for _, version := range []string{"2025-06-18", "2025-03-26", "2028-01-01"} {
		want := version
		if version == "2028-01-01" {
			want = "2025-11-25"
		}
		w := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+version+`"}}`, localHeaders)
		expectStatus(t, w, 200)
		if !strings.Contains(w.Body.String(), `"protocolVersion":"`+want+`"`) || w.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("incorrect version negotiation or unexpected session: %s", w.Body.String())
		}
	}
	expectStatus(t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, localHeaders), 202)
	tests := []struct {
		name, request, result string
	}{
		{"tools/list", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"look","description":"Read workspace data.","inputSchema":{"type":"object","properties":{},"additionalProperties":false},"annotations":{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false,"readOnlyHint":true}},{"name":"update","description":"Write workspace data.","inputSchema":{"type":"object","properties":{"path":{"type":"string"},"value":{"type":"integer"}},"required":["path","value"],"additionalProperties":false},"annotations":{"destructiveHint":true,"idempotentHint":false,"openWorldHint":true,"readOnlyHint":false}}]}}`},
		{"tools/call", `{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"update","arguments":{"value":42,"path":"note"}}}`,
			`{"jsonrpc":"2.0","id":"call","result":{"content":[{"type":"text","text":"{\"ok\":true,\"principal\":\"operator\",\"value\":42}"}],"isError":false}}`},
		{"tools/call error", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"look"}}`,
			`{"jsonrpc":"2.0","id":4,"result":{"content":[{"type":"text","text":"{\"error\":\"workspace path unavailable\",\"ok\":false}"}],"isError":true}}`},
		{"resources/list", `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`,
			`{"jsonrpc":"2.0","id":5,"result":{"resources":[{"uri":"harness://workspace/identity","name":"identity","mimeType":"text/markdown"}]}}`},
		{"resources/read", `{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"harness://workspace/identity"}}`,
			`{"jsonrpc":"2.0","id":6,"result":{"contents":[{"mimeType":"text/markdown","text":"Workspace identity for operator","uri":"harness://workspace/identity"}]}}`},
	}
	for _, item := range tests {
		t.Run(item.name, func(t *testing.T) {
			w := mcpTestRequest(s, bearer, item.request, localHeaders)
			expectStatus(t, w, 200)
			if got := w.Body.String(); got != item.result {
				t.Fatalf("fixture mismatch\n got: %s\nwant: %s", got, item.result)
			}
			if w.Header().Get("Content-Type") != "application/json" {
				t.Fatal("non-JSON MCP response")
			}
		})
	}
	if got := gateway.Principal(context.Background()); got != "" {
		t.Fatalf("unauthenticated principal %q is unexpected", got)
	}
}

func TestMCPReadResourceSurfacesError(t *testing.T) {
	s := testServer(t, gateway.Config{
		Resources: []gateway.Resource{{URI: "harness://workspace/broken", Name: "broken", MIMEType: "text/plain"}},
		ReadResource: func(context.Context, string) (string, error) {
			return "", errors.New("permission denied on workspace file")
		},
	})
	creds, _ := s.Credentials()
	w := mcpTestRequest(s, creds["operator_bearer_token"], `{"jsonrpc":"2.0","id":9,"method":"resources/read","params":{"uri":"harness://workspace/broken"}}`, localHeaders)
	expectStatus(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), "permission denied on workspace file") {
		t.Fatalf("ReadResource masked underlying error: %s", w.Body.String())
	}
}

func TestMCPGrantsCacheAvoidsRepeatedDiskReads(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	fields := url.Values{"client_id": {creds["client_id"]}, "client_secret": {creds["client_secret"]}, "grant_type": {gateway.GrantClient}}
	token := response[gateway.TokenResponse](t, form(s, "/token", fields, nil), http.StatusOK).Access

	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	expectStatus(t, mcpTestRequest(s, token, ping, nil), http.StatusOK)
	readsAfterFirst := s.GrantsReadCount()

	for range 10 {
		expectStatus(t, mcpTestRequest(s, token, ping, nil), http.StatusOK)
	}
	if got := s.GrantsReadCount(); got != readsAfterFirst {
		t.Fatalf("grants.json reloaded on unchanged requests: before=%d after=%d", readsAfterFirst, got)
	}

	// Revoking the token updates grants.json on disk and invalidates the cache.
	revoke := url.Values{"client_id": {creds["client_id"]}, "client_secret": {creds["client_secret"]}, "token": {token}}
	expectStatus(t, form(s, "/revoke", revoke, nil), http.StatusOK)
	expectStatus(t, mcpTestRequest(s, token, ping, nil), http.StatusUnauthorized)
	if s.GrantsReadCount() <= readsAfterFirst {
		t.Fatal("grants.json was not reloaded after revocation")
	}
}

func TestMCPStrictNativeArguments(t *testing.T) {
	calls := 0
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "native", Properties: map[string]string{"args": "object"}}},
		Call: func(_ context.Context, _ string, args map[string]any) (any, error) {
			calls++
			return args["args"], nil
		},
	})
	creds, _ := s.Credentials()
	call := func(arguments string) string {
		w := mcpTestRequest(s, creds["operator_bearer_token"],
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"native","arguments":`+arguments+`}}`, localHeaders)
		expectStatus(t, w, 200)
		return w.Body.String()
	}
	for _, test := range []struct{ args, want string }{
		{`{"args":{"id":1,"\u0069d":2}}`, `duplicate JSON key`},
		{`{"args":{},"args":{}}`, `duplicate JSON key`},
		{`{"args":{"deep":` + strings.Repeat("[", 40) + `1` + strings.Repeat("]", 40) + `}}`, `JSON nesting exceeds`},
		{`{"args":[]}`, `must be of type object`},
		{`{"args":{}} , "arguments": {"args":{}}`, `duplicate JSON key`},
	} {
		if got := call(test.args); !strings.Contains(got, test.want) || calls != 0 {
			t.Fatalf("invalid native arguments dispatched (%d calls): %s", calls, got)
		}
	}
	if got := call(`{"args":{"id":9007199254740993}}`); calls != 1 || !strings.Contains(got, `9007199254740993`) {
		t.Fatalf("native integer was rounded: %s", got)
	}
}

func TestMCPRejectsDuplicateEnvelopeKeys(t *testing.T) {
	calls := 0
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "look"}},
		Call: func(context.Context, string, map[string]any) (any, error) {
			calls++
			return "ok", nil
		},
	})
	creds, _ := s.Credentials()
	for _, fields := range []string{
		`"params":{"name":"unregistered"},"params":{"name":"look"}`,
		`"pa\u0072ams":{"name":"unregistered"},"params":{"name":"look"}`,
		`"Params":{"name":"unregistered"},"params":{"name":"look"}`,
		`"params":{"name":"look"},"unknown":1,"unknown":2`,
	} {
		w := mcpTestRequest(s, creds["operator_bearer_token"],
			`{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call",`+fields+`}`, localHeaders)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":-32600`) || calls != 0 {
			t.Fatalf("duplicate envelope key dispatched (%d calls), HTTP %d: %s", calls, w.Code, w.Body.String())
		}
	}
	w := mcpTestRequest(s, creds["operator_bearer_token"],
		`{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call","params":{"name":"look"}}`, localHeaders)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":9007199254740993`) || calls != 1 {
		t.Fatalf("valid envelope or exact request ID lost: %s", w.Body.String())
	}
}

type mcpToolResponseFixture gateway.ToolResponse

func (r mcpToolResponseFixture) MCPToolResponse() gateway.ToolResponse {
	return gateway.ToolResponse(r)
}

type mcpToolStatusFixture struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (r mcpToolStatusFixture) ToolFailed() bool { return !r.OK }

func TestMCPToolResults(t *testing.T) {
	image := mcpToolResponseFixture{
		Content:           []map[string]string{{"type": "image", "mimeType": "image/jpeg", "data": "/9j/2Q=="}},
		StructuredContent: map[string]any{"width": 640, "height": 480},
	}
	tests := []struct {
		name   string
		result any
		err    error
		want   string
	}{
		{
			name:   "typed JPEG and structured content",
			result: image,
			want:   `{"content":[{"data":"/9j/2Q==","mimeType":"image/jpeg","type":"image"}],"structuredContent":{"height":480,"width":640},"isError":false}`,
		},
		{
			name: "desktop error",
			result: mcpToolResponseFixture{
				Content: []gateway.TextContent{{Type: "text", Text: "display unavailable"}},
				IsError: true,
			},
			want: `{"content":[{"type":"text","text":"display unavailable"}],"isError":true}`,
		},
		{
			name:   "regular app error",
			result: mcpToolStatusFixture{Error: "workspace path unavailable"},
			want:   `{"content":[{"type":"text","text":"{\"ok\":false,\"error\":\"workspace path unavailable\"}"}],"isError":true}`,
		},
		{
			name:   "regular app success",
			result: mcpToolStatusFixture{OK: true},
			want:   `{"content":[{"type":"text","text":"{\"ok\":true}"}],"isError":false}`,
		},
		{
			name:   "Go error takes precedence over typed result",
			result: image,
			err:    errors.New("workspace path unavailable"),
			want:   `{"content":[{"type":"text","text":"{\"error\":\"workspace path unavailable\",\"ok\":false}"}],"isError":true}`,
		},
	}
	for _, item := range tests {
		t.Run(item.name, func(t *testing.T) {
			s := testServer(t, gateway.Config{
				Tools: []gateway.Tool{{Name: "fixture"}},
				Call: func(context.Context, string, map[string]any) (any, error) {
					return item.result, item.err
				},
			})
			creds, _ := s.Credentials()
			const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fixture"}}`
			w := mcpTestRequest(s, creds["operator_bearer_token"], call, localHeaders)
			got := response[gateway.RPCMessage](t, w, http.StatusOK)
			if string(got.Result) != item.want {
				t.Fatalf("tool result mismatch\n got: %s\nwant: %s", w.Body.String(), item.want)
			}
		})
	}
}

func TestMCPStructuredResultsWithOutputSchema(t *testing.T) {
	var result any
	var callErr error
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "fixture", OutputSchema: json.RawMessage(`{"type":"object"}`)}},
		Call: func(context.Context, string, map[string]any) (any, error) {
			return result, callErr
		},
	})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]
	list := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, localHeaders)
	if !strings.Contains(list.Body.String(), `"outputSchema":{"type":"object"}`) || strings.Contains(list.Body.String(), `"title"`) {
		t.Fatalf("unexpected tool listing: %s", list.Body.String())
	}
	image := []map[string]string{{"type": "image", "mimeType": "image/jpeg", "data": "/9j/2Q=="}}
	for _, test := range []struct {
		name       string
		result     any
		err        error
		structured string
		content    string
		isError    bool
	}{
		{"object", map[string]any{"n": 42}, nil, `{"n":42}`, `{"n":42}`, false},
		{"string", "message", nil, `{"result":"message"}`, "message", false},
		{"array", []int{1, 2}, nil, `{"result":[1,2]}`, `[1,2]`, false},
		{"image only", mcpToolResponseFixture{Content: image}, nil, `{}`, "", false},
		{"image with object", mcpToolResponseFixture{Content: image, StructuredContent: map[string]int{"width": 4}}, nil, `{"width":4}`, "", false},
		{"application error", mcpToolStatusFixture{Error: "failure"}, nil, `{"ok":false,"error":"failure"}`, `{"ok":false,"error":"failure"}`, true},
		{"Go error", nil, errors.New("failure"), `{"error":"failure","ok":false}`, `{"error":"failure","ok":false}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, callErr = test.result, test.err
			const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fixture"}}`
			w := mcpTestRequest(s, bearer, call, localHeaders)
			got := response[struct {
				Result struct {
					Content           []map[string]string
					StructuredContent json.RawMessage
					IsError           bool
				}
			}](t, w, http.StatusOK).Result
			if string(got.StructuredContent) != test.structured || got.IsError != test.isError || len(got.Content) != 1 {
				t.Fatalf("unexpected tool result: %s", w.Body.String())
			}
			if test.content == "" {
				if got.Content[0]["type"] != "image" || got.Content[0]["data"] != image[0]["data"] {
					t.Fatalf("image content changed: %v", got.Content)
				}
			} else if got.Content[0]["text"] != test.content {
				t.Fatalf("text content changed: %v", got.Content)
			}
		})
	}
}

func TestMCPOperatorOnAlternateLoopback(t *testing.T) {
	s := testServer(t, gateway.Config{Hosts: []string{"127.0.0.2:8765"}})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	headers := map[string]string{"Host": "127.0.0.2:8765", "RemoteAddr": "127.0.0.1:49439"}
	expectStatus(t, mcpTestRequest(s, bearer, ping, headers), http.StatusOK)

	for _, host := range []string{"127.0.0.2:8764", "127.0.0.3:8765"} {
		t.Run(host, func(t *testing.T) {
			h := map[string]string{"Host": host, "RemoteAddr": headers["RemoteAddr"]}
			expectStatus(t, mcpTestRequest(s, bearer, ping, h), http.StatusForbidden)
		})
	}
	headers["Origin"] = "http://127.0.0.2:8765"
	expectStatus(t, mcpTestRequest(s, bearer, ping, headers), http.StatusForbidden)
	delete(headers, "Origin")

	headers["Forwarded"] = "for=127.0.0.1"
	expectStatus(t, mcpTestRequest(s, bearer, ping, headers), http.StatusUnauthorized)
	delete(headers, "Forwarded")
	headers["RemoteAddr"] = "192.0.2.1:49439"
	expectStatus(t, mcpTestRequest(s, bearer, ping, headers), http.StatusUnauthorized)

	if alternate, err := gateway.New(gateway.Config{Root: t.TempDir(), PublicURL: "http://127.0.0.2:8765"}); err == nil {
		_ = alternate.Close()
		t.Fatal("accepted an alternate loopback HTTP public URL")
	}
}

func TestLoopbackRequest(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil)
	r.RemoteAddr = "127.0.0.1:49439"
	for _, host := range []string{"localhost", "127.0.0.1", "127.0.0.2", "127.255.255.254", "[::1]", "[0:0:0:0:0:0:0:1]", "[::ffff:127.0.0.2]"} {
		r.Host = host
		if !oauth.IsLoopbackRequest(r) {
			t.Errorf("loopback request host rejected: %q", host)
		}
	}
	for _, host := range []string{"localhost.example", "localhost.", "127.0.0.2.example", "127.1", "192.0.2.1", "[::]", "[::ffff:192.0.2.1]"} {
		r.Host = host
		if oauth.IsLoopbackRequest(r) {
			t.Errorf("non-loopback request host accepted: %q", host)
		}
	}
}

func TestMCPHTTPChecksBeforeToolEffects(t *testing.T) {
	var calls atomic.Int64
	s := testServer(t, gateway.Config{
		Hosts: []string{"mcp-alt.example:*"}, Tools: []gateway.Tool{{Name: "mutate"}},
		Call: func(context.Context, string, map[string]any) (any, error) {
			calls.Add(1)
			return "{}", nil
		},
	})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]
	const call = `{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"mutate"}}`
	bad := mcpTestRequest(s, "", call, nil)
	expectStatus(t, bad, http.StatusUnauthorized)
	if !strings.Contains(bad.Header().Get("WWW-Authenticate"), testIssuer+"/.well-known/oauth-protected-resource/mcp") {
		t.Fatal("missing resource discovery challenge")
	}
	for _, headers := range []map[string]string{
		{"Host": "forged.example", "RemoteAddr": "127.0.0.1:8765"},
		{"Host": "localhost:8765", "RemoteAddr": "127.0.0.1:8765", "Origin": "https://forged.example"},
		{"Host": "localhost:8765", "RemoteAddr": "127.0.0.1:8765", "Origin": "null"},
	} {
		expectStatus(t, mcpTestRequest(s, bearer, call, headers), http.StatusForbidden)
	}
	for _, headers := range []map[string]string{
		{"Host": "mcp-alt.example:8765", "RemoteAddr": "127.0.0.1:8765"},
		{"Host": "localhost:8765", "RemoteAddr": "192.0.2.1:8765"},
		{"Host": "localhost:8765", "RemoteAddr": "127.0.0.1:8765", "X-Forwarded-For": "192.0.2.1"},
	} {
		expectStatus(t, mcpTestRequest(s, bearer, call, headers), http.StatusUnauthorized)
	}
	expectStatus(t, request(s, http.MethodGet, "/healthz", "", map[string]string{"Host": "mcp-alt.example:8765"}), 200)

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		w := request(s, method, "/mcp", "", map[string]string{
			"Authorization": "Bearer " + bearer, "Host": "[::1]:8765", "RemoteAddr": "[::1]:49439",
		})
		expectStatus(t, w, http.StatusMethodNotAllowed)
		if w.Header().Get("Allow") != "GET, POST, DELETE" || w.Header().Get("Mcp-Session-Id") != "" {
			t.Fatal("invalid method response or session")
		}
	}
	expectStatus(t, request(s, http.MethodDelete, "/mcp", "", map[string]string{
		"Authorization": "Bearer " + bearer, "Host": "[::1]:8765", "RemoteAddr": "[::1]:49439",
	}), http.StatusNoContent)
	preflight := request(s, http.MethodOptions, "/mcp", "", map[string]string{
		"Origin": "https://gemini.google.com", "Access-Control-Request-Method": "POST",
	})
	expectStatus(t, preflight, 204)
	if preflight.Header().Get("Access-Control-Allow-Origin") != "https://gemini.google.com" {
		t.Fatal("missing CORS response for Gemini")
	}

	for _, item := range []struct {
		key, value string
		status     int
	}{
		{"Accept", "*/*, application/json;q=0, text/event-stream;q=0", 406},
		{"Accept", "text/plain", 406},
		{"MCP-Protocol-Version", "2028-01-01", 400},
		{"Content-Type", "text/plain", 415},
	} {
		h := map[string]string{"Host": "localhost:8765", "RemoteAddr": "127.0.0.1:49439", item.key: item.value}
		expectStatus(t, mcpTestRequest(s, bearer, call, h), item.status)
	}
	for _, invalid := range []string{call + `{}`, call[:len(call)-1], `[` + call + `]`,
		`{"jsonrpc":"2.0","method":"tools/call","id":null,"params":{"name":"mutate"}}`} {
		expectStatus(t, mcpTestRequest(s, bearer, invalid, localHeaders), 400)
	}
	for _, body := range []string{call + strings.Repeat(" ", gateway.MaxMCPBody), call} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost:8765/mcp", strings.NewReader(body))
		r.ContentLength = -1
		r.RemoteAddr = "127.0.0.1:49439"
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		status := http.StatusRequestEntityTooLarge
		if body == call {
			r.Body = io.NopCloser(io.MultiReader(strings.NewReader(call), unexpectedEOF{}))
			status = http.StatusBadRequest
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		expectStatus(t, w, status)
	}
	w := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","method":"tools/call","id":12,"params":{"name":"mutate","arguments":{"unknown":1}}}`, localHeaders)
	rpc := response[struct {
		Error gateway.RPCFailure `json:"error"`
	}](t, w, 200)
	if rpc.Error.Code != -32602 {
		t.Fatal("invalid arguments did not return JSON-RPC invalid params")
	}
	expectStatus(t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"mutate"}}`, localHeaders), 202)
	if n := calls.Load(); n != 0 {
		t.Fatalf("rejected requests invoked mutation %d times", n)
	}
	expectStatus(t, mcpTestRequest(s, bearer, call, localHeaders), 200)
	if n := calls.Load(); n != 1 {
		t.Fatalf("valid request did not invoke mutation once: %d", n)
	}
}

type unexpectedEOF struct{}

func (unexpectedEOF) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestOAuthAudienceAndPrincipal(t *testing.T) {
	cfg := gateway.Config{
		Tools: []gateway.Tool{{Name: "whoami", ReadOnly: true}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			return map[string]string{"principal": gateway.Principal(ctx)}, nil
		},
	}
	s := testServer(t, cfg)
	creds, _ := s.Credentials()
	params := url.Values{"grant_type": {gateway.GrantClient}, "client_id": {creds["client_id"]}, "client_secret": {creds["client_secret"]}}
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami"}}`
	for range 2 {
		token := response[gateway.TokenResponse](t, form(s, "/token", params, nil), 200).Access
		w := mcpTestRequest(s, token, call, nil)
		expectStatus(t, w, 200)
		var result struct {
			Result struct{ Content []gateway.TextContent } `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Result.Content) != 1 {
			t.Fatal("no tool text content")
		}
		actual := result.Result.Content[0].Text
		if actual != `{"principal":"client:`+creds["client_id"]+`"}` {
			t.Fatal("principal is unstable or missing")
		}
		other := testServer(t, gateway.Config{Root: s.Root(), PublicURL: "https://other.example"})
		expectStatus(t, mcpTestRequest(other, token, call, nil), 401)
	}
}
