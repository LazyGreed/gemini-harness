package devtools_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func TestFetchURLLoopbackOnlyBlocksDirectNonLoopback(t *testing.T) {
	ctx := context.Background()
	targets := []string{
		"https://example.com/resource",
		"http://93.184.216.34/",
		"http://192.0.2.1/test",
		"http://10.0.0.1/private",
	}
	for _, target := range targets {
		_, err := devtools.FetchURL(ctx, devtools.WebFetchOptions{
			URL:          target,
			LoopbackOnly: true,
		})
		if err == nil {
			t.Fatalf("FetchURL(%q, LoopbackOnly=true) succeeded, want ErrNonLoopback", target)
		}
		if !errors.Is(err, netguard.ErrNonLoopback) {
			t.Fatalf("FetchURL(%q, LoopbackOnly=true) err = %v, want ErrNonLoopback", target, err)
		}
	}
}

func TestFetchURLLoopbackOnlyBlocksRedirectToNonLoopback(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-public":
			http.Redirect(w, r, "https://example.com/escaped", http.StatusFound)
		case "/to-ip":
			http.Redirect(w, r, "http://192.0.2.1/escaped", http.StatusTemporaryRedirect)
		case "/chain":
			http.Redirect(w, r, "/to-public", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	for _, path := range []string{"/to-public", "/to-ip", "/chain"} {
		_, err := devtools.FetchURL(ctx, devtools.WebFetchOptions{
			URL:          srv.URL + path,
			LoopbackOnly: true,
		})
		if err == nil {
			t.Fatalf("FetchURL(%s, LoopbackOnly=true) succeeded, want ErrNonLoopback", path)
		}
		if !errors.Is(err, netguard.ErrNonLoopback) {
			t.Fatalf("FetchURL(%s, LoopbackOnly=true) err = %v, want ErrNonLoopback", path, err)
		}
	}
}

func TestFetchURLLoopbackOnlyAllowsLoopbackToLoopbackRedirect(t *testing.T) {
	ctx := context.Background()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("loopback-redirect-ok"))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/final", http.StatusFound)
	}))
	defer redirector.Close()

	res, err := devtools.FetchURL(ctx, devtools.WebFetchOptions{
		URL:          redirector.URL + "/start",
		LoopbackOnly: true,
	})
	if err != nil {
		t.Fatalf("FetchURL loopback->loopback redirect failed: %v", err)
	}
	if !res.OK || !strings.Contains(res.Body, "loopback-redirect-ok") {
		t.Fatalf("unexpected loopback redirect result: %+v", res)
	}
	if res.URL != target.URL+"/final" {
		t.Fatalf("expected final URL %q, got %q", target.URL+"/final", res.URL)
	}
}

func TestFetchURLLoopbackOnlyPreservesBlockedLoopbackPortsAndIgnoresProxy(t *testing.T) {
	ctx := context.Background()

	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("should-not-reach"))
	}))
	defer blockedSrv.Close()

	u, err := url.Parse(blockedSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	netguard.RegisterBlockedLoopbackPort(uint16(port))
	defer netguard.UnregisterBlockedLoopbackPort(uint16(port))

	if _, err := devtools.FetchURL(ctx, devtools.WebFetchOptions{
		URL:          blockedSrv.URL,
		LoopbackOnly: true,
	}); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("FetchURL(blocked loopback port, LoopbackOnly=true) = %v, want ErrBlockedPort", err)
	}

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("direct-loopback-ok"))
	}))
	defer okSrv.Close()

	t.Setenv("HTTP_PROXY", "http://192.0.2.1:3128")
	t.Setenv("NO_PROXY", "")

	res, err := devtools.FetchURL(ctx, devtools.WebFetchOptions{
		URL:          okSrv.URL,
		LoopbackOnly: true,
	})
	if err != nil || !res.OK || !strings.Contains(res.Body, "direct-loopback-ok") {
		t.Fatalf("FetchURL with HTTP_PROXY set should bypass proxy in LoopbackOnly mode: err=%v res=%+v", err, res)
	}
}
