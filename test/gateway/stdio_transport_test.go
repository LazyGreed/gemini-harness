package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestServeStdioLifecycleAndDispatch(t *testing.T) {
	srv := testServer(t, gateway.Config{
		Tools: []gateway.Tool{
			{
				Name:        "echo_principal",
				Description: "Returns caller principal and message.",
				ReadOnly:    true,
				Properties:  map[string]string{"msg": "string"},
				Required:    []string{"msg"},
			},
		},
		Resources: []gateway.Resource{
			{URI: "harness://workspace/note", Name: "note", MIMEType: "text/plain"},
		},
		Call: func(ctx context.Context, name string, args map[string]any) (any, error) {
			return map[string]any{
				"tool":      name,
				"principal": gateway.Principal(ctx),
				"msg":       args["msg"],
			}, nil
		},
		ReadResource: func(ctx context.Context, uri string) (string, error) {
			return "hello " + gateway.Principal(ctx), nil
		},
	})

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"stdio-test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo_principal","arguments":{"msg":"ok"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"harness://workspace/note"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"no/such/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := gateway.ServeStdio(context.Background(), srv, strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}

	lines := splitNonEmptyLines(t, out.String())
	if len(lines) != 6 {
		t.Fatalf("got %d response lines, want 6 (notification must produce no output):\n%s", len(lines), out.String())
	}

	byID := make(map[int]string, len(lines))
	for _, line := range lines {
		var env struct {
			ID int `json:"id"`
		}
		mustUnmarshalLine(t, line, &env)
		byID[env.ID] = line
	}

	var initResp struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	mustUnmarshalLine(t, byID[1], &initResp)
	if initResp.ID != 1 || initResp.Result["protocolVersion"] != "2025-11-25" {
		t.Fatalf("unexpected initialize response: %s", byID[1])
	}

	var pingResp struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	mustUnmarshalLine(t, byID[2], &pingResp)
	if pingResp.ID != 2 || pingResp.Result == nil {
		t.Fatalf("unexpected ping response: %s", byID[2])
	}

	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	mustUnmarshalLine(t, byID[3], &listResp)
	if listResp.ID != 3 || len(listResp.Result.Tools) != 1 || listResp.Result.Tools[0].Name != "echo_principal" {
		t.Fatalf("unexpected tools/list response: %s", byID[3])
	}

	var callResp struct {
		ID     int `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	mustUnmarshalLine(t, byID[4], &callResp)
	if callResp.ID != 4 || callResp.Result.IsError || len(callResp.Result.Content) != 1 {
		t.Fatalf("unexpected tools/call response: %s", byID[4])
	}
	if !strings.Contains(callResp.Result.Content[0].Text, `"principal":"operator"`) {
		t.Fatalf("expected operator principal in tools/call result, got: %s", callResp.Result.Content[0].Text)
	}

	if !strings.Contains(byID[5], "hello operator") {
		t.Fatalf("expected operator principal in resources/read result, got: %s", byID[5])
	}

	var errResp struct {
		ID    int                `json:"id"`
		Error gateway.RPCFailure `json:"error"`
	}
	mustUnmarshalLine(t, byID[6], &errResp)
	if errResp.ID != 6 || errResp.Error.Code != -32601 {
		t.Fatalf("expected -32601 method not found error, got: %s", byID[6])
	}
}

func TestServeStdioBatchAndParseErrors(t *testing.T) {
	srv := testServer(t, gateway.Config{})

	input := strings.Join([]string{
		"",
		"   ",
		`{not-json`,
		`[]`,
		`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`,
		`[{"jsonrpc":"2.0","id":"a","method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":"b","method":"ping"}]`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := gateway.ServeStdio(context.Background(), srv, strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}

	lines := splitNonEmptyLines(t, out.String())
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3:\n%s", len(lines), out.String())
	}

	var sawParseErr, sawEmptyBatchErr, sawBatchResp bool
	for _, line := range lines {
		if strings.HasPrefix(line, "[") {
			var batchResp []struct {
				ID     string         `json:"id"`
				Result map[string]any `json:"result"`
			}
			mustUnmarshalLine(t, line, &batchResp)
			if len(batchResp) != 2 || batchResp[0].ID != "a" || batchResp[1].ID != "b" {
				t.Fatalf("unexpected batch response: %s", line)
			}
			sawBatchResp = true
			continue
		}
		var errResp struct {
			Error gateway.RPCFailure `json:"error"`
		}
		mustUnmarshalLine(t, line, &errResp)
		switch errResp.Error.Code {
		case -32700:
			sawParseErr = true
		case -32600:
			sawEmptyBatchErr = true
		default:
			t.Fatalf("unexpected error response: %s", line)
		}
	}
	if !sawParseErr || !sawEmptyBatchErr || !sawBatchResp {
		t.Fatalf("missing expected responses (parseErr=%v, emptyBatchErr=%v, batchResp=%v):\n%s",
			sawParseErr, sawEmptyBatchErr, sawBatchResp, out.String())
	}
}

func TestServeStdioContextCancellation(t *testing.T) {
	srv := testServer(t, gateway.Config{})
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var out bytes.Buffer
	go func() {
		done <- gateway.ServeStdio(ctx, srv, pr, &out)
	}()

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("ServeStdio on canceled context = %v, want nil", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on clean cancellation, got %q", out.String())
	}
}

func TestStdioProxyAgainstGatewayAndSSE(t *testing.T) {
	t.Run("proxies JSON-RPC and batch to live gateway.Server", func(t *testing.T) {
		srv := testServer(t, gateway.Config{
			Tools: []gateway.Tool{
				{Name: "greet", Description: "Greet caller.", ReadOnly: true},
			},
			Call: func(ctx context.Context, name string, args map[string]any) (any, error) {
				return map[string]any{"principal": gateway.Principal(ctx), "tool": name}, nil
			},
		})
		creds, err := srv.Credentials()
		if err != nil {
			t.Fatalf("Credentials: %v", err)
		}
		ts := httptest.NewServer(srv)
		defer ts.Close()

		input := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"greet","arguments":{}}}`,
			`[{"jsonrpc":"2.0","id":3,"method":"ping"},{"jsonrpc":"2.0","id":4,"method":"ping"}]`,
		}, "\n") + "\n"

		var out bytes.Buffer
		if err := gateway.StdioProxy(context.Background(), ts.URL+"/mcp", creds["operator_bearer_token"], strings.NewReader(input), &out); err != nil {
			t.Fatalf("StdioProxy returned error: %v", err)
		}

		lines := splitNonEmptyLines(t, out.String())
		if len(lines) != 3 {
			t.Fatalf("got %d lines, want 3:\n%s", len(lines), out.String())
		}
		if !strings.Contains(lines[0], `"protocolVersion":"2025-11-25"`) {
			t.Fatalf("unexpected initialize response: %s", lines[0])
		}
		var callResp struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		mustUnmarshalLine(t, lines[1], &callResp)
		if callResp.ID != 2 || callResp.Result.IsError || len(callResp.Result.Content) != 1 || !strings.Contains(callResp.Result.Content[0].Text, `"principal":"operator"`) {
			t.Fatalf("unexpected tools/call response: %s", lines[1])
		}
		var batch []struct {
			ID int `json:"id"`
		}
		mustUnmarshalLine(t, lines[2], &batch)
		if len(batch) != 2 || batch[0].ID != 3 || batch[1].ID != 4 {
			t.Fatalf("unexpected batch response: %s", lines[2])
		}
	})

	t.Run("extracts SSE data frames as single-line JSON-RPC messages", func(t *testing.T) {
		var sawAuth, sawAccept, sawContentType string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawAuth = r.Header.Get("Authorization")
			sawAccept = r.Header.Get("Accept")
			sawContentType = r.Header.Get("Content-Type")
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n")
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\ndata: \"id\":99,\"result\":{\"ok\":true}}\n\n")
		}))
		defer ts.Close()

		var out bytes.Buffer
		input := `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"slow"}}` + "\n"
		if err := gateway.StdioProxy(context.Background(), ts.URL+"/mcp", "tok-123", strings.NewReader(input), &out); err != nil {
			t.Fatalf("StdioProxy SSE returned error: %v", err)
		}
		if sawAuth != "Bearer tok-123" {
			t.Fatalf("Authorization = %q, want %q", sawAuth, "Bearer tok-123")
		}
		if sawContentType != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", sawContentType)
		}
		if !strings.Contains(sawAccept, "application/json") || !strings.Contains(sawAccept, "text/event-stream") {
			t.Fatalf("Accept = %q, want both application/json and text/event-stream", sawAccept)
		}

		lines := splitNonEmptyLines(t, out.String())
		if len(lines) != 2 {
			t.Fatalf("got %d SSE frames, want 2:\n%s", len(lines), out.String())
		}
		if !strings.Contains(lines[0], `"notifications/progress"`) {
			t.Fatalf("expected progress notification first, got: %s", lines[0])
		}
		if !strings.Contains(lines[1], `"id":99`) || !strings.Contains(lines[1], `"ok":true`) {
			t.Fatalf("expected compacted final JSON-RPC response second, got: %s", lines[1])
		}
	})
}

func TestStdioProxyRejectsNonLoopbackAndRedirects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		wantErr  error
	}{
		{"public https", "https://example.com/mcp", netguard.ErrNonLoopback},
		{"metadata ip", "http://169.254.169.254/latest/meta-data/", netguard.ErrNonLoopback},
		{"private ip", "http://10.0.0.1:8765/mcp", netguard.ErrNonLoopback},
		{"invalid scheme", "file:///etc/passwd", netguard.ErrInvalidURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := gateway.StdioProxy(context.Background(), tc.endpoint, "tok", strings.NewReader(""), &out)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("StdioProxy(%q) error = %v, want %v", tc.endpoint, err, tc.wantErr)
			}
		})
	}

	t.Run("blocks HTTP redirects", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		}))
		defer ts.Close()

		var out bytes.Buffer
		err := gateway.StdioProxy(context.Background(), ts.URL+"/mcp", "tok", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &out)
		if err == nil || !strings.Contains(err.Error(), "redirects are not allowed") {
			t.Fatalf("StdioProxy redirect error = %v, want redirect rejection", err)
		}
	})
}

func splitNonEmptyLines(t *testing.T, s string) []string {
	t.Helper()
	raw := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	var out []string
	for _, line := range raw {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func mustUnmarshalLine(t *testing.T, line string, dst any) {
	t.Helper()
	if err := json.Unmarshal([]byte(line), dst); err != nil {
		t.Fatalf("invalid JSON line %q: %v", line, err)
	}
}

func TestServeStdioCancelsInflightToolCall(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan error, 1)
	srv := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "slow_op", Description: "Blocks until canceled.", ReadOnly: true}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			canceled <- ctx.Err()
			return map[string]any{"canceled": true}, nil
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	serveDone := make(chan error, 1)
	go func() {
		err := gateway.ServeStdio(context.Background(), srv, inR, outW)
		_ = outW.Close()
		serveDone <- err
	}()

	outLines := make(chan string, 8)
	go func() {
		defer close(outLines)
		scanner := bufio.NewScanner(outR)
		for scanner.Scan() {
			if line := strings.TrimSpace(scanner.Text()); line != "" {
				outLines <- line
			}
		}
	}()

	// Start a blocking tool call.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":"slow-op","method":"tools/call","params":{"name":"slow_op","arguments":{}}}`+"\n"); err != nil {
		t.Fatalf("write tools/call: %v", err)
	}
	testutil.WaitForChan(t, started, 3*time.Second, "slow_op start")

	// While slow_op is in-flight, a concurrent ping must still be answered immediately.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":"ping-busy","method":"ping"}`+"\n"); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	pingLine := testutil.WaitForChan(t, outLines, 3*time.Second, "ping response while slow_op in-flight")
	if !strings.Contains(pingLine, `"id":"ping-busy"`) {
		t.Fatalf("expected ping-busy response while tool is blocked, got: %s", pingLine)
	}

	// Send notifications/cancelled on stdin while slow_op is still running.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow-op","reason":"client canceled"}}`+"\n"); err != nil {
		t.Fatalf("write notifications/cancelled: %v", err)
	}
	cancelErr := testutil.WaitForChan(t, canceled, 3*time.Second, "slow_op context cancellation")
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("tool context error = %v, want context.Canceled", cancelErr)
	}

	callLine := testutil.WaitForChan(t, outLines, 3*time.Second, "canceled slow_op response")
	var callResp struct {
		ID     string `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	mustUnmarshalLine(t, callLine, &callResp)
	if callResp.ID != "slow-op" || len(callResp.Result.Content) != 1 || !strings.Contains(callResp.Result.Content[0].Text, `"canceled":true`) {
		t.Fatalf("unexpected canceled slow_op response: %s", callLine)
	}

	_ = inW.Close()
	if err := testutil.WaitForChan(t, serveDone, 3*time.Second, "ServeStdio exit"); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
	if remaining := srv.InflightCount(); remaining != 0 {
		t.Fatalf("InflightCount = %d, want 0", remaining)
	}
}

func TestStdioProxyStreamsSSEIncrementally(t *testing.T) {
	releaseFinal := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n")
		flusher.Flush()

		select {
		case <-releaseFinal:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{\"done\":true}}\n\n")
		flusher.Flush()
	}))
	defer ts.Close()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	proxyDone := make(chan error, 1)
	go func() {
		err := gateway.StdioProxy(context.Background(), ts.URL+"/mcp", "tok-live", inR, outW)
		_ = outW.Close()
		proxyDone <- err
	}()

	outLines := make(chan string, 4)
	go func() {
		defer close(outLines)
		scanner := bufio.NewScanner(outR)
		for scanner.Scan() {
			if line := strings.TrimSpace(scanner.Text()); line != "" {
				outLines <- line
			}
		}
	}()

	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"stream_op"}}`+"\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	_ = inW.Close()

	// Progress notification must arrive BEFORE releaseFinal is closed (proving non-buffered SSE streaming).
	firstLine := testutil.WaitForChan(t, outLines, 3*time.Second, "incremental SSE progress frame")
	if !strings.Contains(firstLine, `"notifications/progress"`) {
		t.Fatalf("expected progress notification first, got: %s", firstLine)
	}

	close(releaseFinal)
	secondLine := testutil.WaitForChan(t, outLines, 3*time.Second, "final SSE response frame")
	if !strings.Contains(secondLine, `"id":99`) || !strings.Contains(secondLine, `"done":true`) {
		t.Fatalf("expected final response second, got: %s", secondLine)
	}

	if err := testutil.WaitForChan(t, proxyDone, 3*time.Second, "StdioProxy exit"); err != nil {
		t.Fatalf("StdioProxy returned error: %v", err)
	}
}

func TestStdioProxyPersistsSessionAndProtocolHeaders(t *testing.T) {
	type seenHeaders struct {
		method          string
		sessionID       string
		protocolVersion string
	}
	var (
		mu       sync.Mutex
		recorded []seenHeaders
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)

		mu.Lock()
		recorded = append(recorded, seenHeaders{
			method:          msg.Method,
			sessionID:       r.Header.Get("Mcp-Session-Id"),
			protocolVersion: r.Header.Get("MCP-Protocol-Version"),
		})
		mu.Unlock()

		switch msg.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-initial-1")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "ping":
			// Rotate headers via response headers to verify header-based updates are also persisted.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-rotated-2")
			w.Header().Set("MCP-Protocol-Version", "2025-06-18")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":3,"result":{"ok":true}}`)
		}
	}))
	defer ts.Close()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := gateway.StdioProxy(context.Background(), ts.URL+"/mcp", "tok-sess", strings.NewReader(input), &out); err != nil {
		t.Fatalf("StdioProxy returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 4 {
		t.Fatalf("recorded %d requests, want 4: %+v", len(recorded), recorded)
	}
	if recorded[0].sessionID != "" || recorded[0].protocolVersion != "" {
		t.Fatalf("initialize request unexpectedly had session/protocol headers: %+v", recorded[0])
	}
	for i := 1; i <= 2; i++ {
		if recorded[i].sessionID != "sess-initial-1" || recorded[i].protocolVersion != "2025-11-25" {
			t.Fatalf("request[%d] (%s) headers = (%q, %q), want (%q, %q)",
				i, recorded[i].method, recorded[i].sessionID, recorded[i].protocolVersion, "sess-initial-1", "2025-11-25")
		}
	}
	if recorded[3].sessionID != "sess-rotated-2" || recorded[3].protocolVersion != "2025-06-18" {
		t.Fatalf("request[3] (%s) headers = (%q, %q), want (%q, %q)",
			recorded[3].method, recorded[3].sessionID, recorded[3].protocolVersion, "sess-rotated-2", "2025-06-18")
	}
}

type gatedReader struct {
	entered chan struct{}
	release chan struct{}
	payload []byte
	err     error
	once    sync.Once
}

func (g *gatedReader) Read(p []byte) (int, error) {
	first := false
	g.once.Do(func() {
		first = true
		g.entered <- struct{}{}
	})
	if !first {
		return 0, io.EOF
	}
	<-g.release
	if g.err != nil {
		return 0, g.err
	}
	n := copy(p, g.payload)
	return n, nil
}

func TestServeStdioReadLoopDoesNotLeakOnContextCancel(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		err     error
	}{
		{name: "data send after cancel", payload: []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")},
		{name: "error send after cancel", err: errors.New("simulated read error")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t, gateway.Config{})
			reader := &gatedReader{
				entered: make(chan struct{}, 1),
				release: make(chan struct{}),
				payload: tc.payload,
				err:     tc.err,
			}

			before := runtime.NumGoroutine()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			var out bytes.Buffer
			go func() {
				done <- gateway.ServeStdio(ctx, srv, reader, &out)
			}()

			testutil.WaitForChan(t, reader.entered, 3*time.Second, "reader entered")
			cancel()
			if err := testutil.WaitForChan(t, done, 3*time.Second, "ServeStdio cancel exit"); err != nil {
				t.Fatalf("ServeStdio returned error on cancel: %v", err)
			}

			// Release the blocked reader so readStdioLines attempts to send on its unbuffered channel.
			close(reader.release)
			testutil.WaitUntil(t, 3*time.Second, "readStdioLines goroutine exit without leaking", func() bool {
				return runtime.NumGoroutine() <= before
			})
		})
	}
}
