package harness_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestExtractPreEditPathsUnifiedDiffHeaders(t *testing.T) {
	patch := strings.Join([]string{
		"--- /tmp/bare.txt\t2026-01-01 00:00:00 +0000",
		"+++ /tmp/bare.txt\t2026-01-01 00:00:01 +0000",
		"@@ -1 +1 @@",
		"-a",
		"+b",
		"--- a//tmp/compat.txt",
		"+++ b//tmp/compat.txt",
		"@@ -1 +1 @@",
		"-a",
		"+b",
		"--- /dev/null\t1970-01-01",
		"+++ \"b/dir/my file.txt\"\t2026-01-01",
		"@@ -0,0 +1 @@",
		"+new",
		"--- \"/tmp/foo bar.txt\"\t2026-01-01",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-gone",
		"--- a/tmp/rel.txt",
		"+++ b/tmp/rel.txt",
		"@@ -1 +1 @@",
		"-1",
		"+2",
	}, "\n")

	got := harness.ExtractPreEditPaths("apply_patch", map[string]any{"patch": patch})
	want := []string{
		"/tmp/bare.txt",
		"/tmp/bare.txt",
		"/tmp/compat.txt",
		"/tmp/compat.txt",
		"dir/my file.txt",
		"/tmp/foo bar.txt",
		"tmp/rel.txt",
		"tmp/rel.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractPreEditPaths() = %#v, want %#v", got, want)
	}
}
