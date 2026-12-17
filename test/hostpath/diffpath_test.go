package hostpath_test

import (
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

func TestParseDiffHeader(t *testing.T) {
	cases := []struct {
		name      string
		line      string
		wantOK    bool
		wantMark  string
		wantPath  string
		wantPref  bool
		wantQuote bool
		wantSuf   string
	}{
		{
			name:     "git old header",
			line:     "--- a/pkg/foo.go",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "pkg/foo.go",
			wantPref: true,
		},
		{
			name:     "git new header with timestamp",
			line:     "+++ b/pkg/foo.go\t2026-01-01 00:00:00 +0000",
			wantOK:   true,
			wantMark: "+++ ",
			wantPath: "pkg/foo.go",
			wantPref: true,
			wantSuf:  "\t2026-01-01 00:00:00 +0000",
		},
		{
			name:     "bare absolute header",
			line:     "--- /tmp/example.txt\t2026-01-01 00:00:00 +0000",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "/tmp/example.txt",
			wantPref: false,
			wantSuf:  "\t2026-01-01 00:00:00 +0000",
		},
		{
			name:     "double slash compatibility",
			line:     "--- a//tmp/example.txt",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "/tmp/example.txt",
			wantPref: true,
		},
		{
			name:     "relative tmp path not rewritten to absolute",
			line:     "--- a/tmp/example.txt",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "tmp/example.txt",
			wantPref: true,
		},
		{
			name:     "nested a/ prefix not double stripped",
			line:     "--- a/a/b/foo.go",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "a/b/foo.go",
			wantPref: true,
		},
		{
			name:     "dev null preserved with timestamp",
			line:     "--- /dev/null\t1970-01-01 00:00:00 +0000",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "/dev/null",
			wantPref: false,
			wantSuf:  "\t1970-01-01 00:00:00 +0000",
		},
		{
			name:      "quoted relative path with spaces",
			line:      "--- \"a/path with spaces.txt\"\t2026-01-01",
			wantOK:    true,
			wantMark:  "--- ",
			wantPath:  "path with spaces.txt",
			wantPref:  true,
			wantQuote: true,
			wantSuf:   "\t2026-01-01",
		},
		{
			name:      "quoted absolute path with spaces",
			line:      "+++ \"/tmp/foo bar.txt\"\t2026-01-01",
			wantOK:    true,
			wantMark:  "+++ ",
			wantPath:  "/tmp/foo bar.txt",
			wantPref:  false,
			wantQuote: true,
			wantSuf:   "\t2026-01-01",
		},
		{
			name:      "quoted octal utf8 path",
			line:      "+++ \"b/caf\\303\\251.txt\"",
			wantOK:    true,
			wantMark:  "+++ ",
			wantPath:  "café.txt",
			wantPref:  true,
			wantQuote: true,
		},
		{
			name:     "crlf preserved in suffix",
			line:     "--- a/foo.go\r",
			wantOK:   true,
			wantMark: "--- ",
			wantPath: "foo.go",
			wantPref: true,
			wantSuf:  "\r",
		},
		{
			name:   "non-header line ignored",
			line:   "@@ -1,2 +1,2 @@",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := hostpath.ParseDiffHeader(tc.line)
			if ok != tc.wantOK {
				t.Fatalf("ParseDiffHeader(%q) ok=%v, want %v", tc.line, ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if got.Marker != tc.wantMark || got.Path != tc.wantPath || got.HasPrefix != tc.wantPref || got.Quoted != tc.wantQuote || got.Suffix != tc.wantSuf {
				t.Fatalf("ParseDiffHeader(%q) = %+v, want marker=%q path=%q hasPrefix=%v quoted=%v suffix=%q",
					tc.line, got, tc.wantMark, tc.wantPath, tc.wantPref, tc.wantQuote, tc.wantSuf)
			}
		})
	}
}

func TestFormatDiffHeader(t *testing.T) {
	cases := []struct {
		name   string
		marker string
		path   string
		quoted bool
		suffix string
		want   string
	}{
		{
			name:   "relative old",
			marker: "--- ",
			path:   "pkg/foo.go",
			want:   "--- a/pkg/foo.go",
		},
		{
			name:   "relative new with timestamp",
			marker: "+++ ",
			path:   "pkg/foo.go",
			suffix: "\t2026-01-01",
			want:   "+++ b/pkg/foo.go\t2026-01-01",
		},
		{
			name:   "absolute old bare",
			marker: "--- ",
			path:   "/tmp/foo.go",
			want:   "--- /tmp/foo.go",
		},
		{
			name:   "absolute new bare with timestamp",
			marker: "+++ ",
			path:   "/tmp/foo.go",
			suffix: "\t2026-01-01",
			want:   "+++ /tmp/foo.go\t2026-01-01",
		},
		{
			name:   "dev null untouched",
			marker: "--- ",
			path:   "/dev/null",
			suffix: "\t1970-01-01",
			want:   "--- /dev/null\t1970-01-01",
		},
		{
			name:   "quoted relative with spaces",
			marker: "--- ",
			path:   "dir/my file.txt",
			quoted: true,
			suffix: "\t2026-01-01",
			want:   "--- \"a/dir/my file.txt\"\t2026-01-01",
		},
		{
			name:   "quoted absolute with spaces",
			marker: "+++ ",
			path:   "/tmp/foo bar.txt",
			quoted: true,
			suffix: "\t2026-01-01",
			want:   "+++ \"/tmp/foo bar.txt\"\t2026-01-01",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hostpath.FormatDiffHeader(tc.marker, tc.path, tc.quoted, tc.suffix)
			if got != tc.want {
				t.Fatalf("FormatDiffHeader(%q, %q, %v, %q) = %q, want %q",
					tc.marker, tc.path, tc.quoted, tc.suffix, got, tc.want)
			}
		})
	}
}
