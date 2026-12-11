package devtools_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
)

func TestWebFetchHTMLToMarkdownAndDefaultMaxChars(t *testing.T) {
	page := `<!doctype html>
<html>
<head>
  <style>.hidden { display: none; }</style>
  <script>console.log("drop-script")</script>
  <noscript>drop-noscript</noscript>
</head>
<body>
  <header><h1>Site Header</h1></header>
  <nav><a href="/home">Nav Home</a></nav>
  <aside>Sidebar Ad</aside>
  <svg><text>svg-junk</text></svg>
  <main>
    <h1>Main Title</h1>
    <h2>Sub Section</h2>
    <p>Read the <a href="https://example.com/docs">API &amp; Docs</a> and call <code>Run()</code>.</p>
    <ul>
      <li>First item</li>
      <li>Second item</li>
    </ul>
    <pre><code class="language-go">func main() {
    println("indented")
}</code></pre>
    <table>
      <tr><th>Name</th><th>Value</th></tr>
      <tr><td>Alpha</td><td>42</td></tr>
    </table>
  </main>
  <footer>Copyright Footer</footer>
</body>
</html>`

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("a", 20000)))
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		}
	}))
	defer ts.Close()

	res, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: ts.URL})
	if err != nil || !res.OK {
		t.Fatalf("FetchURL html failed: %v %+v", err, res)
	}

	for _, dropped := range []string{"drop-script", "drop-noscript", ".hidden", "Site Header", "Nav Home", "Sidebar Ad", "svg-junk", "Copyright Footer"} {
		if strings.Contains(res.Body, dropped) {
			t.Fatalf("expected boilerplate %q to be dropped, got:\n%s", dropped, res.Body)
		}
	}
	for _, want := range []string{
		"# Main Title",
		"## Sub Section",
		"[API & Docs](https://example.com/docs)",
		"`Run()`",
		"- First item",
		"- Second item",
		"```go\nfunc main() {\n    println(\"indented\")\n}\n```",
		"| Name | Value |",
		"| --- | --- |",
		"| Alpha | 42 |",
	} {
		if !strings.Contains(res.Body, want) {
			t.Fatalf("expected markdown %q in body, got:\n%s", want, res.Body)
		}
	}

	largeRes, err := devtools.FetchURL(context.Background(), devtools.WebFetchOptions{URL: ts.URL + "/large"})
	if err != nil || !largeRes.OK {
		t.Fatalf("FetchURL large failed: %v %+v", err, largeRes)
	}
	if largeRes.Truncated || len(largeRes.Body) != 20000 {
		t.Fatalf("expected 20000-char body to fit under 65536 defaultMaxChars, got len=%d truncated=%v", len(largeRes.Body), largeRes.Truncated)
	}
}
