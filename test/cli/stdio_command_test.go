package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestRunStdioFlagValidation(t *testing.T) {
	t.Run("mutually exclusive flags", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.RunStdio(context.Background(), t.TempDir(), "", []string{"--direct", "--connect", "http://127.0.0.1:8765/mcp"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 || err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("RunStdio(--direct --connect) = (%d, %v), want (2, mutually exclusive)", code, err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout polluted on flag error: %q", stdout.String())
		}
	})

	t.Run("non-loopback connect rejected", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.RunStdio(context.Background(), t.TempDir(), "", []string{"--connect", "https://example.com/mcp"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 || err == nil {
			t.Fatalf("RunStdio(--connect non-loopback) = (%d, %v), want (2, non-nil)", code, err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout polluted on non-loopback error: %q", stdout.String())
		}
	})

	t.Run("unexpected positional argument", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.RunStdio(context.Background(), t.TempDir(), "", []string{"extra"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 || err == nil {
			t.Fatalf("RunStdio(extra) = (%d, %v), want (2, non-nil)", code, err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout polluted on positional arg error: %q", stdout.String())
		}
	})

	t.Run("help writes only to stderr", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.RunStdio(context.Background(), t.TempDir(), "", []string{"--help"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("RunStdio(--help) = (%d, %v), want (0, nil)", code, err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout polluted by --help: %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "gemini-harness stdio") {
			t.Fatalf("expected usage in stderr, got %q", stderr.String())
		}
	})
}

func TestRunStdioDirectInProcess(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GEMINI_HARNESS_EXECUTION_MODE", "")
	t.Setenv("GEMINI_HARNESS_BEARER_TOKEN", "")
	ws := t.TempDir()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"cli-test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	code, err := cli.RunStdio(context.Background(), ws, "", []string{"--direct"}, strings.NewReader(input), &stdout, &stderr)
	if code != 0 || err != nil {
		t.Fatalf("RunStdio(--direct) = (%d, %v), stderr=%q", code, err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "sandbox mode") {
		t.Fatalf("expected sandbox mode diagnostic on stderr, got %q", stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d stdout lines, want 3:\n%s", len(lines), stdout.String())
	}

	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	foundList := false
	for _, line := range lines {
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("stdout line is not valid JSON: %v\nline: %s", err, line)
		}
		if resp.ID == 3 {
			listResp = resp
			foundList = true
		}
	}
	if !foundList {
		t.Fatalf("missing tools/list response (id=3) in stdout:\n%s", stdout.String())
	}
	var names []string
	for _, tool := range listResp.Result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"act", "batch", "batch_read", "code_run", "describe", "inspect"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools/list = %v, want %v", names, want)
	}
}

func TestRunStdioConnectToLoopbackDaemon(t *testing.T) {
	ws := t.TempDir()
	srv, err := gateway.New(gateway.Config{
		Root:      ws,
		PublicURL: "http://127.0.0.1:8765",
		Hosts:     []string{"127.0.0.1:*", "localhost:*"},
		Tools: []gateway.Tool{
			{Name: "ping_tool", Description: "Test tool.", ReadOnly: true},
		},
		Call: func(ctx context.Context, name string, args map[string]any) (any, error) {
			return map[string]any{"principal": gateway.Principal(ctx), "tool": name}, nil
		},
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	creds, err := srv.Credentials()
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	t.Run("connect with bearer token env var", func(t *testing.T) {
		t.Setenv("GEMINI_HARNESS_BEARER_TOKEN", creds["operator_bearer_token"])
		var stdout, stderr bytes.Buffer
		input := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"ping_tool","arguments":{}}}` + "\n"
		code, err := cli.RunStdio(context.Background(), t.TempDir(), "", []string{"--connect", ts.URL + "/mcp"}, strings.NewReader(input), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("RunStdio(--connect) = (%d, %v), stderr=%q", code, err, stderr.String())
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
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &callResp); err != nil {
			t.Fatalf("invalid JSON stdout %q: %v", stdout.String(), err)
		}
		if callResp.ID != 10 || callResp.Result.IsError || len(callResp.Result.Content) != 1 || !strings.Contains(callResp.Result.Content[0].Text, `"principal":"operator"`) {
			t.Fatalf("unexpected stdout: %s", stdout.String())
		}
		if !strings.Contains(stderr.String(), "connecting to") {
			t.Fatalf("expected connection diagnostic on stderr, got %q", stderr.String())
		}
	})

	t.Run("connect normalizes bare origin and reads workspace credentials.json", func(t *testing.T) {
		t.Setenv("GEMINI_HARNESS_BEARER_TOKEN", "")
		credWS := t.TempDir()
		privDir := filepath.Join(credWS, ".harness", "private")
		if err := os.MkdirAll(privDir, 0o700); err != nil {
			t.Fatal(err)
		}
		credBody := fmt.Sprintf(`{"operator_bearer_token":%q}`, creds["operator_bearer_token"])
		if err := os.WriteFile(filepath.Join(privDir, "credentials.json"), []byte(credBody), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		input := `{"jsonrpc":"2.0","id":11,"method":"ping"}` + "\n"
		code, err := cli.RunStdio(context.Background(), credWS, "", []string{"--connect", ts.URL}, strings.NewReader(input), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("RunStdio(--connect bare URL) = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		var resp struct {
			ID     int            `json:"id"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &resp); err != nil {
			t.Fatalf("invalid JSON stdout %q: %v", stdout.String(), err)
		}
		if resp.ID != 11 {
			t.Fatalf("unexpected ping response: %s", stdout.String())
		}
	})
}

func TestRunStdioAutoDetectDaemonAndFallback(t *testing.T) {
	t.Run("auto-detects healthy loopback daemon and proxies to it", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GEMINI_HARNESS_BEARER_TOKEN", "")
		ws := t.TempDir()
		srv, err := gateway.New(gateway.Config{
			Root:      ws,
			PublicURL: "http://127.0.0.1:8765",
			Hosts:     []string{"127.0.0.1:*", "localhost:*"},
			Health: func(context.Context) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		})
		if err != nil {
			t.Fatalf("gateway.New: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		var mcpHits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mcp" {
				mcpHits.Add(1)
			}
			srv.ServeHTTP(w, r)
		}))
		defer ts.Close()

		parsed, err := url.Parse(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(ws, "config.toml")
		cfgBody := fmt.Sprintf("host = \"127.0.0.1\"\nport = %s\n", parsed.Port())
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		input := `{"jsonrpc":"2.0","id":21,"method":"ping"}` + "\n"
		code, err := cli.RunStdio(context.Background(), ws, cfgPath, nil, strings.NewReader(input), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("RunStdio(auto-detect) = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		if mcpHits.Load() != 1 {
			t.Fatalf("expected 1 proxied /mcp request, got %d (stderr=%q)", mcpHits.Load(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "proxying to local daemon") {
			t.Fatalf("expected proxy diagnostic on stderr, got %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), `"id":21`) {
			t.Fatalf("unexpected stdout: %s", stdout.String())
		}
	})

	t.Run("falls back to direct mode when no daemon is listening", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GEMINI_HARNESS_BEARER_TOKEN", "")
		ws := t.TempDir()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		unusedPort := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()

		cfgPath := filepath.Join(ws, "config.toml")
		cfgBody := fmt.Sprintf("host = \"127.0.0.1\"\nport = %d\n", unusedPort)
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		input := `{"jsonrpc":"2.0","id":22,"method":"ping"}` + "\n"
		code, err := cli.RunStdio(context.Background(), ws, cfgPath, nil, strings.NewReader(input), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("RunStdio(fallback) = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "starting in-process") {
			t.Fatalf("expected direct fallback diagnostic on stderr, got %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), `"id":22`) {
			t.Fatalf("unexpected stdout: %s", stdout.String())
		}
	})
}
