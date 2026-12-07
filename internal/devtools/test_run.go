package devtools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

// TestRunOptions configures structured test execution.
type TestRunOptions struct {
	RepoPath   string
	Runner     string // auto, go, pytest, unittest, cargo, npm
	Target     string // optional package/file/test target
	Filter     string // optional test name filter (-run / -k / --filter)
	TimeoutSec int
	HostMode   bool
}

// TestRunResult summarizes a test run with compact failure diagnostics.
type TestRunResult struct {
	OK          bool     `json:"ok"`
	Runner      string   `json:"runner"`
	Command     string   `json:"command"`
	ExitCode    int      `json:"exit_code"`
	DurationSec float64  `json:"duration_sec"`
	Passed      int      `json:"passed"`
	Failed      int      `json:"failed"`
	FailedTests []string `json:"failed_tests,omitempty"`
	Summary     string   `json:"summary"`
	FailureTail string   `json:"failure_tail,omitempty"`
}

var (
	goFailRe     = regexp.MustCompile(`^---\s+FAIL:\s+(\S+)`)
	goPassRe     = regexp.MustCompile(`^---\s+PASS:\s+(\S+)`)
	pytestFailRe = regexp.MustCompile(`^FAILED\s+(\S+)`)
	cargoFailRe  = regexp.MustCompile(`^test\s+(\S+)\s+\.\.\.\s+FAILED`)
	cargoPassRe  = regexp.MustCompile(`^test\s+(\S+)\s+\.\.\.\s+ok`)
)

// RunTests auto-detects the project test runner, executes bounded tests, and returns parsed pass/fail output.
func RunTests(ctx context.Context, workspaceRoot string, opts TestRunOptions) (TestRunResult, error) {
	rel := strings.TrimSpace(opts.RepoPath)
	if rel == "" {
		rel = "."
	}
	dir, err := hostpath.Resolve(workspaceRoot, rel, opts.HostMode)
	if err != nil {
		return TestRunResult{}, err
	}
	runner := strings.ToLower(strings.TrimSpace(opts.Runner))
	if runner == "" || runner == "auto" {
		runner = detectTestRunner(dir)
		if runner == "" {
			return TestRunResult{}, fmt.Errorf("test_run: could not detect test runner in %q (pass runner=go|pytest|cargo|npm)", rel)
		}
	}
	bin, args, err := buildTestCommand(runner, opts.Target, opts.Filter)
	if err != nil {
		return TestRunResult{}, err
	}
	timeoutSec := opts.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = dir
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	runErr := cmd.Run()
	dur := time.Since(start).Seconds()

	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return TestRunResult{}, fmt.Errorf("test_run: %w", runErr)
		}
	}

	raw := combined.String()
	passed, failed, failedTests := parseTestOutput(runner, raw)
	res := TestRunResult{
		OK:          exitCode == 0,
		Runner:      runner,
		Command:     bin + " " + strings.Join(args, " "),
		ExitCode:    exitCode,
		DurationSec: dur,
		Passed:      passed,
		Failed:      failed,
		FailedTests: failedTests,
		Summary:     summarizeTestLines(raw, exitCode == 0),
	}
	if exitCode != 0 {
		res.FailureTail = tailChars(raw, 4000)
	}
	return res, nil
}

func detectTestRunner(dir string) string {
	checks := []struct {
		file   string
		runner string
	}{
		{"go.mod", "go"},
		{"Cargo.toml", "cargo"},
		{"pyproject.toml", "pytest"},
		{"pytest.ini", "pytest"},
		{"package.json", "npm"},
	}
	for _, c := range checks {
		if _, err := os.Stat(filepath.Join(dir, c.file)); err == nil {
			if c.runner == "pytest" {
				if _, pErr := exec.LookPath("pytest"); pErr != nil {
					return "unittest"
				}
			}
			return c.runner
		}
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, "test_") && strings.HasSuffix(n, ".py") || strings.HasSuffix(n, "_test.py") {
				if _, pErr := exec.LookPath("pytest"); pErr == nil {
					return "pytest"
				}
				return "unittest"
			}
		}
	}
	return ""
}

func buildTestCommand(runner, target, filter string) (string, []string, error) {
	target = strings.TrimSpace(target)
	filter = strings.TrimSpace(filter)
	switch runner {
	case "go":
		bin, err := exec.LookPath("go")
		if err != nil {
			return "", nil, errors.New("go binary not found in PATH")
		}
		args := []string{"test", "-v", "-count=1"}
		if filter != "" {
			args = append(args, "-run", filter)
		}
		if target == "" {
			target = "./..."
		}
		args = append(args, target)
		return bin, args, nil
	case "pytest":
		bin, err := exec.LookPath("pytest")
		if err != nil {
			// Fall back cleanly to python3 -m unittest when pytest is unavailable.
			pyBin, pyErr := exec.LookPath("python3")
			if pyErr != nil {
				return "", nil, errors.New("neither pytest nor python3 found in PATH")
			}
			args := []string{"-m", "unittest", "discover", "-v"}
			if filter != "" {
				args = append(args, "-k", filter)
			}
			return pyBin, args, nil
		}
		args := []string{"-q", "--tb=short"}
		if filter != "" {
			args = append(args, "-k", filter)
		}
		if target != "" {
			args = append(args, target)
		}
		return bin, args, nil
	case "unittest":
		pyBin, err := exec.LookPath("python3")
		if err != nil {
			return "", nil, errors.New("python3 binary not found in PATH")
		}
		args := []string{"-m", "unittest", "discover", "-v"}
		if filter != "" {
			args = append(args, "-k", filter)
		}
		return pyBin, args, nil
	case "cargo":
		bin, err := exec.LookPath("cargo")
		if err != nil {
			return "", nil, errors.New("cargo binary not found in PATH")
		}
		args := []string{"test"}
		if target != "" {
			args = append(args, "--test", target)
		}
		if filter != "" {
			args = append(args, filter)
		}
		return bin, args, nil
	case "npm":
		bin, err := exec.LookPath("npm")
		if err != nil {
			return "", nil, errors.New("npm binary not found in PATH")
		}
		args := []string{"test", "--"}
		if filter != "" {
			args = append(args, filter)
		}
		if target != "" {
			args = append(args, target)
		}
		return bin, args, nil
	default:
		return "", nil, fmt.Errorf("unsupported test runner %q", runner)
	}
}

func parseTestOutput(runner, raw string) (passed, failed int, failedTests []string) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		switch runner {
		case "go":
			if m := goPassRe.FindStringSubmatch(line); len(m) == 2 {
				passed++
			} else if m := goFailRe.FindStringSubmatch(line); len(m) == 2 {
				failed++
				failedTests = append(failedTests, m[1])
			}
		case "pytest":
			if m := pytestFailRe.FindStringSubmatch(line); len(m) == 2 {
				failed++
				failedTests = append(failedTests, m[1])
			}
		case "cargo":
			if cargoPassRe.MatchString(line) {
				passed++
			} else if m := cargoFailRe.FindStringSubmatch(line); len(m) == 2 {
				failed++
				failedTests = append(failedTests, m[1])
			}
		}
	}
	return passed, failed, failedTests
}

func summarizeTestLines(raw string, ok bool) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) == 0 {
		if ok {
			return "passed"
		}
		return "failed"
	}
	start := max(0, len(lines)-6)
	return strings.Join(lines[start:], "\n")
}

func tailChars(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	return "...[truncated]\n" + s[len(s)-maxChars:]
}
