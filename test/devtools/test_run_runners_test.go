package devtools_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestRunTestsGoVerboseFlagDefaultOmitted(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/demo\n\ngo 1.22\n")

	var defaultCmd string
	_, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
		Runner: "go",
		Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
			defaultCmd = command
			return 0, "ok  \texample.com/demo\t0.010s\n", nil
		},
	})
	if err != nil {
		t.Fatalf("RunTests default go: %v", err)
	}
	if strings.Contains(defaultCmd, " -v ") || strings.HasSuffix(defaultCmd, " -v") {
		t.Fatalf("expected -v omitted by default on go tests, got %q", defaultCmd)
	}

	var verboseCmd string
	_, err = devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
		Runner:  "go",
		Verbose: true,
		Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
			verboseCmd = command
			return 0, "--- PASS: TestOne (0.00s)\nPASS\nok  \texample.com/demo\t0.010s\n", nil
		},
	})
	if err != nil {
		t.Fatalf("RunTests verbose go: %v", err)
	}
	if !strings.Contains(verboseCmd, " -v ") {
		t.Fatalf("expected -v when Verbose=true on go tests, got %q", verboseCmd)
	}
}

func TestRunTestsAutoDetectsVitestBunJestAndArgOrder(t *testing.T) {
	t.Run("vitest via config", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "package.json"), `{"name":"app"}`)
		testutil.WriteFile(t, filepath.Join(dir, "vitest.config.ts"), `export default {}`)

		var gotCmd string
		res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "auto",
			Target: "src/math.test.ts",
			Filter: "adds numbers",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				gotCmd = command
				return 0, "Tests  2 passed (2)\n", nil
			},
		})
		if err != nil {
			t.Fatalf("RunTests vitest: %v", err)
		}
		if res.Runner != "vitest" || res.Passed != 2 || res.Failed != 0 {
			t.Fatalf("unexpected vitest result: %+v", res)
		}
		if !strings.Contains(gotCmd, "vitest run -t 'adds numbers' src/math.test.ts") {
			t.Fatalf("unexpected vitest command: %q", gotCmd)
		}
	})

	t.Run("bun via bun.lock", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "package.json"), `{"name":"app"}`)
		testutil.WriteFile(t, filepath.Join(dir, "bun.lock"), "")

		var gotCmd string
		res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "auto",
			Target: "tests/unit.test.ts",
			Filter: "handles edge",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				gotCmd = command
				return 1, "(fail) handles edge [0.12ms]\n 2 pass\n 1 fail\n", nil
			},
		})
		if err != nil {
			t.Fatalf("RunTests bun: %v", err)
		}
		if res.Runner != "bun" || res.Passed != 2 || res.Failed != 1 || len(res.FailedTests) != 1 || res.FailedTests[0] != "handles edge" {
			t.Fatalf("unexpected bun result: %+v", res)
		}
		if !strings.Contains(gotCmd, "test -t 'handles edge' tests/unit.test.ts") {
			t.Fatalf("unexpected bun command: %q", gotCmd)
		}
	})

	t.Run("jest via scripts.test", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "package.json"), `{"scripts":{"test":"jest --runInBand"}}`)

		var gotCmd string
		res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "auto",
			Target: "src/app.test.js",
			Filter: "renders",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				gotCmd = command
				return 0, "Tests:       3 passed, 3 total\n", nil
			},
		})
		if err != nil {
			t.Fatalf("RunTests jest: %v", err)
		}
		if res.Runner != "jest" || res.Passed != 3 {
			t.Fatalf("unexpected jest result: %+v", res)
		}
		if !strings.Contains(gotCmd, "jest -t renders src/app.test.js") {
			t.Fatalf("unexpected jest command: %q", gotCmd)
		}
	})

	t.Run("npm target before filter", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "package.json"), `{"scripts":{"test":"node --test"}}`)

		var gotCmd string
		res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "auto",
			Target: "test/basic.test.js",
			Filter: "--test-name-pattern=ok",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				gotCmd = command
				return 0, "# pass 1\n# fail 0\n", nil
			},
		})
		if err != nil {
			t.Fatalf("RunTests npm: %v", err)
		}
		if res.Runner != "npm" || res.Passed != 1 {
			t.Fatalf("unexpected npm result: %+v", res)
		}
		if !strings.Contains(gotCmd, "test -- test/basic.test.js --test-name-pattern=ok") {
			t.Fatalf("expected npm target before filter, got %q", gotCmd)
		}
	})

	t.Run("cargo workspace crate uses -p and integration test uses --test", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "Cargo.toml"), "[workspace]\nmembers = [\"crates/*\"]\n")
		testutil.WriteFile(t, filepath.Join(dir, "crates", "core-lib", "Cargo.toml"), "[package]\nname = \"my-core\"\nversion = \"0.1.0\"\n")
		testutil.WriteFile(t, filepath.Join(dir, "tests", "smoke.rs"), "fn main() {}\n")

		var crateCmd string
		_, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "auto",
			Target: "my-core",
			Filter: "test_parse",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				crateCmd = command
				return 0, "test test_parse ... ok\n", nil
			},
		})
		if err != nil {
			t.Fatalf("RunTests cargo crate: %v", err)
		}
		if !strings.Contains(crateCmd, "test -p my-core test_parse") {
			t.Fatalf("expected cargo -p my-core test_parse, got %q", crateCmd)
		}

		var intCmd string
		_, err = devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "cargo",
			Target: "smoke",
			Filter: "test_smoke",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				intCmd = command
				return 0, "test test_smoke ... ok\n", nil
			},
		})
		if err != nil {
			t.Fatalf("RunTests cargo integration test: %v", err)
		}
		if !strings.Contains(intCmd, "test --test smoke test_smoke") {
			t.Fatalf("expected cargo --test smoke test_smoke, got %q", intCmd)
		}
	})
}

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
