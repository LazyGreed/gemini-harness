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
