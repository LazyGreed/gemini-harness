package devtools_test

import (
	"context"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
)

func TestRunTestsGoNonVerbosePackagePassLines(t *testing.T) {
	dir := t.TempDir()
	out := "ok  \texample.com/pkg/alpha\t0.015s\nok  \texample.com/pkg/beta\t0.023s\n?   \texample.com/pkg/notests\t[no test files]\n"

	for _, tc := range []struct {
		name    string
		runner  string
		command string
	}{
		{name: "go runner", runner: "go"},
		{name: "custom go test ./...", runner: "custom", command: "go test ./..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
				Runner:  tc.runner,
				Command: tc.command,
				Executor: func(_ context.Context, _ string, _ string, _ int) (int, string, error) {
					return 0, out, nil
				},
			})
			if err != nil {
				t.Fatalf("RunTests: %v", err)
			}
			if !res.OK {
				t.Fatalf("expected OK=true, got false (passed=%d failed=%d summary=%q)", res.Passed, res.Failed, res.Summary)
			}
			if res.Passed != 2 {
				t.Fatalf("expected passed=2 from ok <pkg> lines, got %d", res.Passed)
			}
		})
	}
}
