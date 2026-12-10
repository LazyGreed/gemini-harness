package devtools_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/release"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestRepoMapExtractsGoAndPythonSignatures(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "main.go"), "package main\ntype Widget struct{}\nfunc (w *Widget) Render() {}\nfunc Hello() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "app.py"), "class Engine:\n    pass\ndef run_all(x):\n    return x\n")

	res, err := devtools.BuildRepoMap(dir, devtools.RepoMapOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"main.go", "type Widget", "func (*Widget) Render()", "func Hello()", "app.py", "class Engine:", "def run_all(x):"} {
		if !strings.Contains(res.Map, want) {
			t.Fatalf("repo_map missing %q:\n%s", want, res.Map)
		}
	}
}

func TestMultiEditAtomicAndRejectsMissing(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.txt")
	f2 := filepath.Join(dir, "b.txt")
	testutil.WriteFile(t, f1, "hello world\n")
	testutil.WriteFile(t, f2, "foo bar\n")

	// Failure on second edit must leave first file untouched
	_, err := devtools.ApplyMultiEdit(dir, []devtools.EditSpec{
		{Path: "a.txt", OldText: "hello", NewText: "hi"},
		{Path: "b.txt", OldText: "NOPE", NewText: "baz"},
	}, false, false)
	if err == nil {
		t.Fatal("expected error on missing old_text")
	}
	if raw := testutil.ReadFile(t, f1); raw != "hello world\n" {
		t.Fatalf("a.txt was modified despite atomic failure: %q", raw)
	}

	// Valid multi-file edit succeeds
	res, err := devtools.ApplyMultiEdit(dir, []devtools.EditSpec{
		{Path: "a.txt", OldText: "hello", NewText: "hi"},
		{Path: "b.txt", OldText: "bar", NewText: "baz"},
	}, false, false)
	if err != nil || !res.OK || res.Count != 2 {
		t.Fatalf("unexpected multi_edit result: %v %+v", err, res)
	}
	if r1, r2 := testutil.ReadFile(t, f1), testutil.ReadFile(t, f2); r1 != "hi world\n" || r2 != "foo baz\n" {
		t.Fatalf("unexpected contents: %q / %q", r1, r2)
	}
}

func TestRunTestsParsesGoPassAndFail(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/t\n\ngo 1.22\n")
	testutil.WriteFile(t, filepath.Join(dir, "sample_test.go"), "package t\nimport \"testing\"\nfunc TestGood(t *testing.T) {}\nfunc TestBad(t *testing.T) { t.Fatal(\"boom\") }\n")
	res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{Runner: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Runner != "go" || res.Passed != 1 || res.Failed != 1 || len(res.FailedTests) != 1 || res.FailedTests[0] != "TestBad" {
		t.Fatalf("unexpected test_run result: %+v", res)
	}
}

func TestWebFetchLoopbackHTMLAndBlocksMetadata(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><script>evil()</script></head><body><h1>Title</h1><p>Hello &amp; world</p></body></html>`))
	}))
	defer ts.Close()

	res, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: ts.URL})
	if err != nil || !res.OK {
		t.Fatalf("web_fetch failed: %v %+v", err, res)
	}
	if strings.Contains(res.Body, "evil()") || !strings.Contains(res.Body, "Hello & world") {
		t.Fatalf("unexpected stripped body: %q", res.Body)
	}
	for _, blocked := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[::ffff:169.254.169.254]/",
		"http://100.64.0.1/",
		"http://[fd00:ec2::254]/",
		"http://metadata.google.internal/",
	} {
		if _, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: blocked}); err == nil {
			t.Errorf("expected FetchURL(%q) to be blocked", blocked)
		}
	}
}

func TestSSRFHostAndDialControlHardening(t *testing.T) {
	ctx := context.Background()
	blockedHosts := []string{
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"0.0.0.0",
		"::",
		"::ffff:0.0.0.0",
		"100.64.0.1",
		"100.100.100.200",
		"::ffff:100.64.0.1",
		"fd00:ec2::254",
		"fe80::1",
		"metadata.google.internal",
		"metadata.google.internal.",
	}
	for _, host := range blockedHosts {
		if err := netguard.ValidateFetchHost(ctx, host); err == nil {
			t.Errorf("expected ValidateFetchHost(%q) to be blocked", host)
		}
	}

	allowedHosts := []string{
		"127.0.0.1",
		"::1",
		"localhost",
	}
	for _, host := range allowedHosts {
		if err := netguard.ValidateFetchHost(ctx, host); err != nil {
			t.Errorf("expected ValidateFetchHost(%q) to be allowed, got: %v", host, err)
		}
	}

	// Verify Dialer.Control blocks DNS-rebinding targets right before connect().
	for _, addr := range []string{
		"169.254.169.254:80",
		"[::ffff:169.254.169.254]:80",
		"100.64.0.1:80",
		"100.100.100.200:80",
		"0.0.0.0:80",
		"[fd00:ec2::254]:80",
	} {
		if err := netguard.SafeDialControl("tcp", addr, nil); err == nil {
			t.Errorf("expected SafeDialControl(%q) to be blocked", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080"} {
		if err := netguard.SafeDialControl("tcp", addr, nil); err != nil {
			t.Errorf("expected SafeDialControl(%q) to be allowed, got: %v", addr, err)
		}
	}
}

func writeStubPython3(t *testing.T, binDir, script string) {
	t.Helper()
	testutil.WriteFileMode(t, filepath.Join(binDir, "python3"), []byte(script), 0o755)
}

func TestRunTestsExplicitPytestFailsWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	testutil.WriteFile(t, filepath.Join(dir, "test_sample.py"), "def test_ok():\n    assert True\n")

	fakeBin := t.TempDir()
	writeStubPython3(t, fakeBin, `#!/bin/sh
if [ "$1" = "-m" ] && [ "$2" = "pytest" ]; then
  echo "No module named pytest" >&2
  exit 1
fi
echo "test_ok (test_sample.TestSample) ... ok"
echo "Ran 1 test in 0.001s"
echo "OK"
exit 0
`)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	_, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{Runner: "pytest"})
	if err == nil {
		t.Fatal("expected error when explicit runner=pytest and pytest is unavailable")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "pytest not installed") {
		t.Fatalf("expected 'pytest not installed' error, got: %v", err)
	}
}

func TestRunTestsAutoFallsBackToUnittestAndReportsTrueRunner(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	testutil.WriteFile(t, filepath.Join(dir, "test_sample.py"), "import unittest\n")

	fakeBin := t.TempDir()
	writeStubPython3(t, fakeBin, `#!/bin/sh
if [ "$1" = "-m" ] && [ "$2" = "pytest" ]; then
  echo "No module named pytest" >&2
  exit 1
fi
if [ "$1" = "-m" ] && [ "$2" = "unittest" ]; then
  echo "test_ok (test_sample.TestSample) ... ok"
  echo "Ran 1 test in 0.001s"
  echo "OK"
  exit 0
fi
exit 2
`)
	t.Setenv("PATH", fakeBin)

	res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{Runner: "auto"})
	if err != nil {
		t.Fatalf("unexpected error for runner=auto fallback: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}
	if res.Runner != "unittest" {
		t.Fatalf("expected reported runner to be unittest, got %q (command=%q)", res.Runner, res.Command)
	}
	if !strings.Contains(res.Command, "unittest") {
		t.Fatalf("expected command to invoke unittest, got %q", res.Command)
	}
	if res.Passed != 1 || res.Failed != 0 {
		t.Fatalf("expected 1 passed / 0 failed, got %+v", res)
	}
}

func TestRunTestsExplicitPytestUsesPythonModuleWhenBinaryAbsent(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "test_sample.py"), "def test_ok():\n    assert True\n")

	fakeBin := t.TempDir()
	writeStubPython3(t, fakeBin, `#!/bin/sh
if [ "$1" = "-m" ] && [ "$2" = "pytest" ] && [ "$3" = "--version" ]; then
  echo "pytest 8.3.0"
  exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "pytest" ]; then
  echo "1 passed in 0.01s"
  exit 0
fi
exit 2
`)
	t.Setenv("PATH", fakeBin)

	res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{Runner: "pytest"})
	if err != nil {
		t.Fatalf("expected python3 -m pytest to succeed, got: %v", err)
	}
	if !res.OK || res.Runner != "pytest" || res.Passed != 1 || !strings.Contains(res.Command, "-m pytest") {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestWebFetchVersionUserAgentAndBlockedLoopbackPorts(t *testing.T) {
	var gotUA string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	defer ts.Close()

	res, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: ts.URL})
	if err != nil || !res.OK {
		t.Fatalf("FetchURL failed: %v %+v", err, res)
	}
	wantUA := "gemini-harness/" + release.Version
	if gotUA != wantUA {
		t.Fatalf("User-Agent = %q, want %q", gotUA, wantUA)
	}

	// Default harness loopback ports 8765 and 8766 must be blocked by web_fetch.
	for _, blocked := range []string{
		"http://127.0.0.1:8765/mcp",
		"http://localhost:8766/",
	} {
		if _, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: blocked}); !errors.Is(err, netguard.ErrBlockedPort) {
			t.Errorf("FetchURL(%q) = %v, want ErrBlockedPort", blocked, err)
		}
	}

	// Dynamically registered loopback port must also be blocked by web_fetch.
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse ts.URL: %v", err)
	}
	var port uint16
	if _, err := fmt.Sscanf(u.Port(), "%d", &port); err != nil || port == 0 {
		t.Fatalf("parse port %q: %v", u.Port(), err)
	}
	netguard.RegisterBlockedLoopbackPort(port)
	defer netguard.UnregisterBlockedLoopbackPort(port)

	if _, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: ts.URL}); !errors.Is(err, netguard.ErrBlockedPort) {
		t.Fatalf("FetchURL(registered loopback port %d) = %v, want ErrBlockedPort", port, err)
	}
}
