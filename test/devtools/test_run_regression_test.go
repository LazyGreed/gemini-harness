package devtools_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/receipts"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestRunTestsUnittestAutoDiscoversTestsDirWithoutInit(t *testing.T) {
	t.Run("passes -s tests when tests/ lacks __init__.py", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "tests", "test_math.py"), `import unittest

class TestMath(unittest.TestCase):
    def test_add(self):
        self.assertEqual(1 + 1, 2)
    def test_sub(self):
        self.assertEqual(3 - 1, 2)
    def test_mul(self):
        self.assertEqual(2 * 2, 4)
`)
		var capturedCmd string
		res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "unittest",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				capturedCmd = command
				return 0, "test_add (test_math.TestMath.test_add) ... ok\ntest_sub (test_math.TestMath.test_sub) ... ok\ntest_mul (test_math.TestMath.test_mul) ... ok\n\nRan 3 tests in 0.001s\n\nOK\n", nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(capturedCmd, "discover -s tests -v") {
			t.Fatalf("expected unittest command to include 'discover -s tests -v', got %q", capturedCmd)
		}
		if !res.OK || res.Passed != 3 || res.Failed != 0 {
			t.Fatalf("unexpected result: %+v", res)
		}

		// Also verify end-to-end against real python3 when installed.
		if _, err := exec.LookPath("python3"); err == nil {
			realRes, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{Runner: "unittest"})
			if err != nil {
				t.Fatalf("real python3 unittest failed: %v", err)
			}
			if !realRes.OK || realRes.Passed != 3 || realRes.Failed != 0 {
				t.Fatalf("expected real python3 unittest to discover 3 tests, got: %+v", realRes)
			}
		}
	})

	t.Run("omits -s tests when tests/__init__.py exists", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "tests", "__init__.py"), "")
		testutil.WriteFile(t, filepath.Join(dir, "tests", "test_math.py"), "import unittest\n")

		var capturedCmd string
		_, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "unittest",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				capturedCmd = command
				return 0, "Ran 1 test in 0.001s\n\nOK\n", nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(capturedCmd, "-s tests") {
			t.Fatalf("did not expect '-s tests' when tests/__init__.py exists, got %q", capturedCmd)
		}
		if !strings.Contains(capturedCmd, "discover -v") {
			t.Fatalf("expected 'discover -v', got %q", capturedCmd)
		}
	})

	t.Run("explicit target overrides auto -s tests", func(t *testing.T) {
		dir := t.TempDir()
		testutil.WriteFile(t, filepath.Join(dir, "tests", "test_math.py"), "import unittest\n")

		var capturedCmd string
		_, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
			Runner: "unittest",
			Target: "tests/test_math.py",
			Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
				capturedCmd = command
				return 0, "Ran 1 test in 0.001s\n\nOK\n", nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(capturedCmd, "discover") || strings.Contains(capturedCmd, "-s tests") {
			t.Fatalf("expected explicit target to override discover/-s tests, got %q", capturedCmd)
		}
	})
}

func TestRunTestsCustomParsesUnittestAndPytestOutcomes(t *testing.T) {
	dir := t.TempDir()
	builder := receipts.NewBuilder()

	cases := []struct {
		name            string
		command         string
		exitCode        int
		output          string
		wantPassed      int
		wantFailed      int
		wantFailedTests []string
		wantOutcome     receipts.Outcome
	}{
		{
			name:        "custom verbose unittest pass",
			command:     "python3 -m unittest discover -s tests -v",
			exitCode:    0,
			output:      "test_add (test_math.TestMath.test_add) ... ok\ntest_sub (test_math.TestMath.test_sub) ... ok\ntest_mul (test_math.TestMath.test_mul) ... ok\n\n----------------------------------------------------------------------\nRan 3 tests in 0.001s\n\nOK\n",
			wantPassed:  3,
			wantFailed:  0,
			wantOutcome: receipts.OutcomeSuccess,
		},
		{
			name:        "custom non-verbose unittest pass",
			command:     "python3 -m unittest discover -s tests",
			exitCode:    0,
			output:      "...\n----------------------------------------------------------------------\nRan 3 tests in 0.001s\n\nOK\n",
			wantPassed:  3,
			wantFailed:  0,
			wantOutcome: receipts.OutcomeSuccess,
		},
		{
			name:        "custom non-verbose unittest fail",
			command:     "python3 -m unittest discover -s tests",
			exitCode:    1,
			output:      ".FE\n----------------------------------------------------------------------\nRan 3 tests in 0.002s\n\nFAILED (failures=1, errors=1)\n",
			wantPassed:  1,
			wantFailed:  2,
			wantOutcome: receipts.OutcomeFailed,
		},
		{
			name:        "custom pytest pass",
			command:     "pytest -q",
			exitCode:    0,
			output:      "...\n3 passed in 0.02s\n",
			wantPassed:  3,
			wantFailed:  0,
			wantOutcome: receipts.OutcomeSuccess,
		},
		{
			name:            "custom pytest fail",
			command:         "pytest -q",
			exitCode:        1,
			output:          "FAILED tests/test_math.py::test_bad - AssertionError\n1 failed, 2 passed in 0.05s\n",
			wantPassed:      2,
			wantFailed:      1,
			wantFailedTests: []string{"tests/test_math.py::test_bad"},
			wantOutcome:     receipts.OutcomeFailed,
		},
		{
			name:        "custom zero tests remains uncertain",
			command:     "python3 -m unittest discover -v",
			exitCode:    0,
			output:      "\n----------------------------------------------------------------------\nRan 0 tests in 0.000s\n\nOK\n",
			wantPassed:  0,
			wantFailed:  0,
			wantOutcome: receipts.OutcomeUncertain,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := devtools.RunTests(context.Background(), dir, devtools.TestRunOptions{
				Runner:  "custom",
				Command: tc.command,
				Executor: func(_ context.Context, _ string, _ string, _ int) (int, string, error) {
					return tc.exitCode, tc.output, nil
				},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Runner != "custom" {
				t.Fatalf("expected runner=custom, got %q", res.Runner)
			}
			if res.Passed != tc.wantPassed || res.Failed != tc.wantFailed {
				t.Fatalf("counts mismatch: got passed=%d failed=%d, want passed=%d failed=%d", res.Passed, res.Failed, tc.wantPassed, tc.wantFailed)
			}
			if len(res.FailedTests) != len(tc.wantFailedTests) {
				t.Fatalf("failed_tests mismatch: got %v, want %v", res.FailedTests, tc.wantFailedTests)
			}
			for i := range tc.wantFailedTests {
				if res.FailedTests[i] != tc.wantFailedTests[i] {
					t.Fatalf("failed_tests[%d] = %q, want %q", i, res.FailedTests[i], tc.wantFailedTests[i])
				}
			}
			rec, err := builder.BuildTestReceipt(receipts.TestInput{
				Tool:           "test_run",
				Command:        res.Command,
				Duration:       time.Duration(res.DurationSec * float64(time.Second)),
				ExitCode:       res.ExitCode,
				Passed:         res.Passed,
				Failed:         res.Failed,
				FailureSummary: res.FailureTail,
			})
			if err != nil {
				t.Fatalf("BuildTestReceipt failed: %v", err)
			}
			if rec.Outcome != tc.wantOutcome {
				t.Fatalf("receipt outcome = %q, want %q (receipt=%+v)", rec.Outcome, tc.wantOutcome, rec)
			}
		})
	}
}
