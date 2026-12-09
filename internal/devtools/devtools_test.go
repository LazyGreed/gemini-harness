package devtools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoMapExtractsGoAndPythonSignatures(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\ntype Widget struct{}\nfunc (w *Widget) Render() {}\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("class Engine:\n    pass\ndef run_all(x):\n    return x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := BuildRepoMap(dir, RepoMapOptions{})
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
	_ = os.WriteFile(f1, []byte("hello world\n"), 0o644)
	_ = os.WriteFile(f2, []byte("foo bar\n"), 0o644)

	// Failure on second edit must leave first file untouched
	_, err := ApplyMultiEdit(dir, []EditSpec{
		{Path: "a.txt", OldText: "hello", NewText: "hi"},
		{Path: "b.txt", OldText: "NOPE", NewText: "baz"},
	}, false, false)
	if err == nil {
		t.Fatal("expected error on missing old_text")
	}
	raw, _ := os.ReadFile(f1)
	if string(raw) != "hello world\n" {
		t.Fatalf("a.txt was modified despite atomic failure: %q", string(raw))
	}

	// Valid multi-file edit succeeds
	res, err := ApplyMultiEdit(dir, []EditSpec{
		{Path: "a.txt", OldText: "hello", NewText: "hi"},
		{Path: "b.txt", OldText: "bar", NewText: "baz"},
	}, false, false)
	if err != nil || !res.OK || res.Count != 2 {
		t.Fatalf("unexpected multi_edit result: %v %+v", err, res)
	}
	r1, _ := os.ReadFile(f1)
	r2, _ := os.ReadFile(f2)
	if string(r1) != "hi world\n" || string(r2) != "foo baz\n" {
		t.Fatalf("unexpected contents: %q / %q", string(r1), string(r2))
	}
}

func TestRunTestsParsesGoPassAndFail(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/t\n\ngo 1.22\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte("package t\nimport \"testing\"\nfunc TestGood(t *testing.T) {}\nfunc TestBad(t *testing.T) { t.Fatal(\"boom\") }\n"), 0o644)
	res, err := RunTests(context.Background(), dir, TestRunOptions{Runner: "auto"})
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

	res, err := FetchURL(context.Background(), WebFetchOptions{URL: ts.URL})
	if err != nil || !res.OK {
		t.Fatalf("web_fetch failed: %v %+v", err, res)
	}
	if strings.Contains(res.Body, "evil()") || !strings.Contains(res.Body, "Hello & world") {
		t.Fatalf("unexpected stripped body: %q", res.Body)
	}
	if _, err := FetchURL(context.Background(), WebFetchOptions{URL: "http://169.254.169.254/latest/meta-data/"}); err == nil {
		t.Fatal("expected metadata IP to be blocked")
	}
}

func TestSSRFHostAndDialControlHardening(t *testing.T) {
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
		if err := checkFetchHost(host); err == nil {
			t.Errorf("expected checkFetchHost(%q) to be blocked", host)
		}
	}

	allowedHosts := []string{
		"127.0.0.1",
		"::1",
		"localhost",
	}
	for _, host := range allowedHosts {
		if err := checkFetchHost(host); err != nil {
			t.Errorf("expected checkFetchHost(%q) to be allowed, got: %v", host, err)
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
		if err := safeDialControl("tcp", addr, nil); err == nil {
			t.Errorf("expected safeDialControl(%q) to be blocked", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080"} {
		if err := safeDialControl("tcp", addr, nil); err != nil {
			t.Errorf("expected safeDialControl(%q) to be allowed, got: %v", addr, err)
		}
	}
}

func writeStubPython3(t *testing.T, binDir, script string) {
	t.Helper()
	path := filepath.Join(binDir, "python3")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestRunTestsExplicitPytestFailsWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[tool.pytest.ini_options]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test_sample.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
	t.Setenv("PATH", fakeBin)

	_, err := RunTests(context.Background(), dir, TestRunOptions{Runner: "pytest"})
	if err == nil {
		t.Fatal("expected error when explicit runner=pytest and pytest is unavailable")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "pytest not installed") {
		t.Fatalf("expected 'pytest not installed' error, got: %v", err)
	}
}

func TestRunTestsAutoFallsBackToUnittestAndReportsTrueRunner(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[tool.pytest.ini_options]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test_sample.py"), []byte("import unittest\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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

	res, err := RunTests(context.Background(), dir, TestRunOptions{Runner: "auto"})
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
	if err := os.WriteFile(filepath.Join(dir, "test_sample.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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

	res, err := RunTests(context.Background(), dir, TestRunOptions{Runner: "pytest"})
	if err != nil {
		t.Fatalf("expected python3 -m pytest to succeed, got: %v", err)
	}
	if !res.OK || res.Runner != "pytest" || res.Passed != 1 || !strings.Contains(res.Command, "-m pytest") {
		t.Fatalf("unexpected result: %+v", res)
	}
}
