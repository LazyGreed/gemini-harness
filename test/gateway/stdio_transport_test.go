package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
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

	var initResp struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	mustUnmarshalLine(t, lines[0], &initResp)
	if initResp.ID != 1 || initResp.Result["protocolVersion"] != "2025-11-25" {
		t.Fatalf("unexpected initialize response: %s", lines[0])
	}

	var pingResp struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	mustUnmarshalLine(t, lines[1], &pingResp)
	if pingResp.ID != 2 || pingResp.Result == nil {
		t.Fatalf("unexpected ping response: %s", lines[1])
	}

	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	mustUnmarshalLine(t, lines[2], &listResp)
	if listResp.ID != 3 || len(listResp.Result.Tools) != 1 || listResp.Result.Tools[0].Name != "echo_principal" {
		t.Fatalf("unexpected tools/list response: %s", lines[2])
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
	mustUnmarshalLine(t, lines[3], &callResp)
	if callResp.ID != 4 || callResp.Result.IsError || len(callResp.Result.Content) != 1 {
		t.Fatalf("unexpected tools/call response: %s", lines[3])
	}
	if !strings.Contains(callResp.Result.Content[0].Text, `"principal":"operator"`) {
		t.Fatalf("expected operator principal in tools/call result, got: %s", callResp.Result.Content[0].Text)
	}

	if !strings.Contains(lines[4], "hello operator") {
		t.Fatalf("expected operator principal in resources/read result, got: %s", lines[4])
	}

	var errResp struct {
		ID    int                `json:"id"`
		Error gateway.RPCFailure `json:"error"`
	}
	mustUnmarshalLine(t, lines[5], &errResp)
	if errResp.ID != 6 || errResp.Error.Code != -32601 {
		t.Fatalf("expected -32601 method not found error, got: %s", lines[5])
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

	var parseErr struct {
		Error gateway.RPCFailure `json:"error"`
	}
	mustUnmarshalLine(t, lines[0], &parseErr)
	if parseErr.Error.Code != -32700 {
		t.Fatalf("expected -32700 parse error, got: %s", lines[0])
	}

	var emptyBatchErr struct {
		Error gateway.RPCFailure `json:"error"`
	}
	mustUnmarshalLine(t, lines[1], &emptyBatchErr)
	if emptyBatchErr.Error.Code != -32600 {
		t.Fatalf("expected -32600 invalid request for empty batch, got: %s", lines[1])
	}

	var batchResp []struct {
		ID     string         `json:"id"`
		Result map[string]any `json:"result"`
	}
	mustUnmarshalLine(t, lines[2], &batchResp)
	if len(batchResp) != 2 || batchResp[0].ID != "a" || batchResp[1].ID != "b" {
		t.Fatalf("unexpected batch response: %s", lines[2])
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
