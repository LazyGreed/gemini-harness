package gateway_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func newCancellationServer(t *testing.T) (*gateway.Server, *httptest.Server, string, <-chan struct{}, <-chan error) {
	t.Helper()
	started := make(chan struct{}, 1)
	canceled := make(chan error, 1)
	s := testServer(t, gateway.Config{
		Tools: []gateway.Tool{{Name: "block"}},
		Call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			canceled <- ctx.Err()
			return map[string]any{"ok": false, "canceled": true}, nil
		},
	})
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	creds, _ := s.Credentials()
	return s, srv, creds["operator_bearer_token"], started, canceled
}

func postMCP(ctx context.Context, client *http.Client, baseURL, bearer, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/mcp", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	return client.Do(req)
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func readTestBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestMCPNotificationCancelsInflightRequest(t *testing.T) {
	s, srv, bearer, started, canceled := newCancellationServer(t)
	client := &http.Client{Transport: &http.Transport{}}
	const call = `{"jsonrpc":"2.0","id":"cancel-me","method":"tools/call","params":{"name":"block"}}`

	type callResult struct {
		resp *http.Response
		err  error
	}
	done := make(chan callResult, 1)
	go func() {
		resp, err := postMCP(context.Background(), client, srv.URL, bearer, call)
		done <- callResult{resp, err}
	}()
	waitSignal(t, started, "tool handler start")

	// A cancellation for a different request ID must not affect this call.
	resp, err := postMCP(context.Background(), client, srv.URL, bearer,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"someone-else"}}`)
	if err != nil {
		t.Fatal(err)
	}
	_ = readTestBody(t, resp)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}
	select {
	case got := <-canceled:
		t.Fatalf("unrelated cancellation canceled the request: %v", got)
	case <-time.After(100 * time.Millisecond):
	}

	resp, err = postMCP(context.Background(), client, srv.URL, bearer,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"cancel-me","reason":"client"}}`)
	if err != nil {
		t.Fatal(err)
	}
	_ = readTestBody(t, resp)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}

	select {
	case got := <-canceled:
		if !errors.Is(got, context.Canceled) {
			t.Fatalf("tool context error = %v, want context.Canceled", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tool context was not canceled by notifications/cancelled")
	}

	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		body := readTestBody(t, result.resp)
		if result.resp.StatusCode != http.StatusOK || !strings.Contains(body, "canceled") {
			t.Fatalf("cancelled request response = %d %s", result.resp.StatusCode, body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled request did not finish")
	}

	if remaining := s.InflightCount(); remaining != 0 {
		t.Fatalf("%d inflight entries remain after cancellation", remaining)
	}
}

func TestMCPHTTPContextCancellationCancelsInflightRequest(t *testing.T) {
	_, srv, bearer, started, canceled := newCancellationServer(t)
	client := &http.Client{Transport: &http.Transport{}}
	const call = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"block"}}`

	ctx, cancelRequest := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		resp, err := postMCP(ctx, client, srv.URL, bearer, call)
		if err == nil {
			_ = readTestBody(t, resp)
		}
		done <- err
	}()
	waitSignal(t, started, "tool handler start")
	cancelRequest()

	select {
	case got := <-canceled:
		if !errors.Is(got, context.Canceled) {
			t.Fatalf("tool context error = %v, want context.Canceled", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tool context was not canceled by HTTP request context")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP request did not return after context cancellation")
	}
}

func TestMCPCancellationNotificationToleratesMalformedParams(t *testing.T) {
	_, srv, bearer, _, _ := newCancellationServer(t)
	client := &http.Client{Transport: &http.Transport{}}
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/cancelled"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":true}}`,
	} {
		resp, err := postMCP(context.Background(), client, srv.URL, bearer, body)
		if err != nil {
			t.Fatal(err)
		}
		_ = readTestBody(t, resp)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("malformed cancellation status = %d, want 202", resp.StatusCode)
		}
	}
}
