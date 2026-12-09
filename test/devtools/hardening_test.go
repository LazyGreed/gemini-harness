package devtools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestRepoMapBlocksSymlinkEscapeInSandbox(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "secret.py")
	testutil.WriteFile(t, secretFile, "def leaked_secret():\n    return 42\n")
	testutil.WriteFile(t, filepath.Join(ws, "ok.py"), "def safe_fn():\n    return 1\n")
	if err := os.Symlink(secretFile, filepath.Join(ws, "escape.py")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	res, err := devtools.BuildRepoMap(ws, devtools.RepoMapOptions{Path: ".", HostMode: false})
	if err != nil {
		t.Fatalf("BuildRepoMap sandbox error: %v", err)
	}
	if strings.Contains(res.Map, "leaked_secret") || strings.Contains(res.Map, "escape.py") {
		t.Fatalf("sandbox repo_map leaked outside symlink: %s", res.Map)
	}
	if !strings.Contains(res.Map, "safe_fn") {
		t.Fatalf("expected safe_fn in map: %s", res.Map)
	}
}

func TestRunTestsExecutorCustomAndParsers(t *testing.T) {
	ws := t.TempDir()
	var capturedCmd string
	execStub := func(_ context.Context, _ string, command string, _ int) (int, string, error) {
		capturedCmd = command
		return 0, "test_add (test_calc.TestCalc.test_add) ... ok\ntest_sub (test_calc.TestCalc.test_sub) ... ok\nRan 2 tests in 0.001s\nOK\n", nil
	}

	res, err := devtools.RunTests(context.Background(), ws, devtools.TestRunOptions{
		RepoPath: ".",
		Runner:   "unittest",
		Target:   "test_calc.py",
		Filter:   "add",
		Executor: execStub,
	})
	if err != nil {
		t.Fatalf("RunTests unittest error: %v", err)
	}
	if !strings.Contains(capturedCmd, "test_calc.py") || !strings.Contains(capturedCmd, "-k add") {
		t.Fatalf("expected unittest target and filter in command, got: %s", capturedCmd)
	}
	if !res.OK || res.Passed != 2 || res.Failed != 0 {
		t.Fatalf("expected passed=2 failed=0, got %+v", res)
	}

	// Custom command + generic pass/fail count parsing
	customRes, err := devtools.RunTests(context.Background(), ws, devtools.TestRunOptions{
		RepoPath: ".",
		Command:  "bun test",
		Executor: func(_ context.Context, _ string, command string, _ int) (int, string, error) {
			if command != "bun test" {
				t.Fatalf("expected custom command 'bun test', got %q", command)
			}
			return 1, " 5 passed\n 1 failed\n", nil
		},
	})
	if err != nil {
		t.Fatalf("RunTests custom error: %v", err)
	}
	if customRes.OK || customRes.Runner != "custom" || customRes.Passed != 5 || customRes.Failed != 1 {
		t.Fatalf("unexpected custom result: %+v", customRes)
	}

	// Pytest pass/fail parsing via stubbed python3 + Executor
	fakeBin := t.TempDir()
	testutil.WriteFileMode(t, filepath.Join(fakeBin, "python3"), []byte("#!/bin/sh\necho 'pytest 8.3.0'\n"), 0o755)
	t.Setenv("PATH", fakeBin)
	pytestRes, err := devtools.RunTests(context.Background(), ws, devtools.TestRunOptions{
		RepoPath: ".",
		Runner:   "pytest",
		Executor: func(_ context.Context, _ string, _ string, _ int) (int, string, error) {
			return 1, "FAILED test_a.py::test_bad\n1 failed, 4 passed in 0.12s\n", nil
		},
	})
	if err != nil {
		t.Fatalf("RunTests pytest error: %v", err)
	}
	if pytestRes.Passed != 4 || pytestRes.Failed != 1 || len(pytestRes.FailedTests) != 1 || pytestRes.FailedTests[0] != "test_a.py::test_bad" {
		t.Fatalf("unexpected pytest parse: %+v", pytestRes)
	}
}
