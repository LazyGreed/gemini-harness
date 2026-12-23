package harness_test

import (
	"reflect"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestPreEditPathsForOpDiffHeaders(t *testing.T) {
	tests := []struct {
		name  string
		op    string
		patch string
		want  []string
	}{
		{
			name: "crlf and tab timestamps with a/b prefixes",
			op:   "apply_patch",
			patch: "--- a/internal/foo/bar.go\t2026-12-11 10:00:00.000000000 +0000\r\n" +
				"+++ b/internal/foo/bar.go\t2026-12-11 10:01:00.000000000 +0000\r\n" +
				"@@ -1,1 +1,1 @@\r\n" +
				"-old\r\n" +
				"+new\r\n",
			want: []string{"internal/foo/bar.go", "internal/foo/bar.go"},
		},
		{
			name: "new file with dev null timestamp",
			op:   "apply_patch",
			patch: "--- /dev/null\t1970-01-01 00:00:00.000000000 +0000\r\n" +
				"+++ b/cmd/new.go\t2026-12-11 10:01:00.000000000 +0000\r\n" +
				"@@ -0,0 +1,1 @@\r\n" +
				"+package main\r\n",
			want: []string{"cmd/new.go"},
		},
		{
			name: "deleted file with dev null timestamp",
			op:   "apply_patch",
			patch: "--- a/cmd/old.go\t2026-12-11 10:00:00.000000000 +0000\r\n" +
				"+++ /dev/null\t1970-01-01 00:00:00.000000000 +0000\r\n" +
				"@@ -1,1 +0,0 @@\r\n" +
				"-package main\r\n",
			want: []string{"cmd/old.go"},
		},
		{
			name: "multi-file diff without a/b prefixes and mixed eol",
			op:   "apply_patch",
			patch: "--- dir/one.txt\t2026-12-11 10:00:00 +0000\n" +
				"+++ dir/one.txt\t2026-12-11 10:01:00 +0000\r\n" +
				"@@ -1 +1 @@\n" +
				"-a\n" +
				"+b\n" +
				"--- a/dir/two.txt\t2026-12-11 10:00:00 +0000\r\n" +
				"+++ b/dir/two.txt\t2026-12-11 10:01:00 +0000\n",
			want: []string{"dir/one.txt", "dir/one.txt", "dir/two.txt", "dir/two.txt"},
		},
		{
			name: "quoted paths and absolute a/b compat prefixes",
			op:   "apply_patch",
			patch: "--- a//tmp/compat.txt\n" +
				"+++ b//tmp/compat.txt\n" +
				"@@ -1 +1 @@\n-a\n+b\n" +
				"--- /dev/null\t1970-01-01\n" +
				"+++ \"b/dir/my file.txt\"\t2026-01-01\n" +
				"@@ -0,0 +1 @@\n+new\n" +
				"--- \"/tmp/foo bar.txt\"\t2026-01-01\n" +
				"+++ /dev/null\n" +
				"@@ -1 +0,0 @@\n-gone\n",
			want: []string{"/tmp/compat.txt", "/tmp/compat.txt", "dir/my file.txt", "/tmp/foo bar.txt"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := harness.ExtractPreEditPaths(tc.op, map[string]any{"patch": tc.patch})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ExtractPreEditPaths() = %#v, want %#v", got, tc.want)
			}
		})
	}
}
