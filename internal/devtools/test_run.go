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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

// ShellExecutor runs a shell command inside the active execution boundary (Bubblewrap in sandbox mode, host in host mode).
type ShellExecutor func(ctx context.Context, cwd, command string, timeoutSec int) (exitCode int, combined string, err error)

// TestRunOptions configures structured test execution.
type TestRunOptions struct {
	RepoPath   string
	Runner     string // auto, go, pytest, unittest, cargo, npm, custom
	Command    string // optional explicit test command overriding runner auto-detection
	Target     string // optional package/file/test target
	Filter     string // optional test name filter (-run / -k / --filter)
	TimeoutSec int
	HostMode   bool
	Executor   ShellExecutor // when set, executes inside compute engine (sandbox/host) instead of raw exec.CommandContext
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
	goFailRe          = regexp.MustCompile(`^---\s+FAIL:\s+(\S+)`)
	goPassRe          = regexp.MustCompile(`^---\s+PASS:\s+(\S+)`)
	goPkgPassRe       = regexp.MustCompile(`^ok\s+(\S+)`)
	goPkgFailRe       = regexp.MustCompile(`^FAIL\s+(\S+)`)
	pytestFailRe      = regexp.MustCompile(`^FAILED\s+(\S+)`)
	pytestPassCountRe = regexp.MustCompile(`\b(\d+)\s+passed\b`)
	pytestFailCountRe = regexp.MustCompile(`\b(\d+)\s+(?:failed|errors?)\b`)
	unittestPassRe          = regexp.MustCompile(`^(\S+.*?)\s+\.\.\.\s+ok$`)
	unittestFailRe          = regexp.MustCompile(`^(\S+.*?)\s+\.\.\.\s+(?:FAIL|ERROR)$`)
	unittestRanRe           = regexp.MustCompile(`^Ran\s+(\d+)\s+tests?\s+in\b`)
	unittestFailedSummaryRe = regexp.MustCompile(`^FAILED\s+\(([^)]+)\)`)
	unittestFailureCountRe  = regexp.MustCompile(`\b(?:failures|errors)=(\d+)`)
	cargoFailRe       = regexp.MustCompile(`^test\s+(\S+)\s+\.\.\.\s+FAILED`)
	cargoPassRe       = regexp.MustCompile(`^test\s+(\S+)\s+\.\.\.\s+ok`)
	genericPassRe     = regexp.MustCompile(`(?i)\b(\d+)\s+(?:passed|passing)\b`)
	genericFailRe     = regexp.MustCompile(`(?i)\b(\d+)\s+(?:failed|failing)\b`)
	nodeTestPassRe    = regexp.MustCompile(`^(?:ℹ|#)\s*pass\s+(\d+)\b`)
	nodeTestFailRe    = regexp.MustCompile(`^(?:ℹ|#)\s*fail\s+(\d+)\b`)
)

// RunTests auto-detects (or runs a custom) project test command and returns parsed pass/fail output.
func RunTests(ctx context.Context, workspaceRoot string, opts TestRunOptions) (TestRunResult, error) {
	rel := strings.TrimSpace(opts.RepoPath)
	if rel == "" {
		rel = "."
	}
	dir, err := hostpath.Resolve(workspaceRoot, rel, opts.HostMode)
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

	var (
		runner   string
		cmdLine  string
		bin      string
		cmdArgs  []string
		isCustom bool
	)

	if custom := strings.TrimSpace(opts.Command); custom != "" {
		runner = "custom"
		cmdLine = custom
		isCustom = true
	} else {
		runner = strings.ToLower(strings.TrimSpace(opts.Runner))
		if runner == "" || runner == "auto" {
			runner = detectTestRunner(ctx, dir)
			if runner == "" {
				return TestRunResult{}, fmt.Errorf("test_run: could not detect test runner in %q (pass command=... or runner=go|pytest|unittest|cargo|npm)", rel)
			}
		}
		var buildErr error
		bin, cmdArgs, buildErr = buildTestCommand(ctx, dir, runner, opts.Target, opts.Filter)
		if buildErr != nil {
			return TestRunResult{}, buildErr
		}
		parts := make([]string, 0, len(cmdArgs)+1)
		parts = append(parts, quoteShellArg(bin))
		for _, a := range cmdArgs {
			parts = append(parts, quoteShellArg(a))
		}
		cmdLine = strings.Join(parts, " ")
	}

	start := time.Now()
	stopProgress := gateway.StartProgressHeartbeat(ctx, 0, "test_run ("+runner+")")
	defer stopProgress("")
	var (
		exitCode int
		raw      string
	)
	if opts.Executor != nil {
		var execErr error
		exitCode, raw, execErr = opts.Executor(ctx, rel, cmdLine, timeoutSec)
		if execErr != nil {
			return TestRunResult{}, fmt.Errorf("test_run: %w", execErr)
		}
	} else {
		runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		if isCustom {
			cmd = exec.CommandContext(runCtx, "sh", "-c", cmdLine)
		} else {
			cmd = exec.CommandContext(runCtx, bin, cmdArgs...)
		}
		cmd.Dir = dir
		var combined bytes.Buffer
		cmd.Stdout = &combined
		cmd.Stderr = &combined
		runErr := cmd.Run()
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				return TestRunResult{}, fmt.Errorf("test_run: %w", runErr)
			}
		}
		raw = combined.String()
	}
	dur := time.Since(start).Seconds()

	passed, failed, failedTests := parseTestOutput(runner, raw, exitCode == 0)
	res := TestRunResult{
		OK:          exitCode == 0,
		Runner:      runner,
		Command:     cmdLine,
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
	stopProgress(fmt.Sprintf("finished (%d passed, %d failed)", passed, failed))
	return res, nil
}

func quoteShellArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '-' || r == '_' || r == '=' || r == ':' || r == '+' || r == ',') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func findPytest(ctx context.Context) (string, []string, bool) {
	if bin, err := exec.LookPath("pytest"); err == nil {
		return bin, nil, true
	}
	if pyBin, err := exec.LookPath("python3"); err == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := exec.CommandContext(checkCtx, pyBin, "-m", "pytest", "--version").Run(); err == nil {
			return pyBin, []string{"-m", "pytest"}, true
		}
	}
	return "", nil, false
}

func detectTestRunner(ctx context.Context, dir string) string {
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
				if _, _, ok := findPytest(ctx); !ok {
					return "unittest"
				}
			}
			return c.runner
		}
	}
	for _, checkDir := range []string{dir, filepath.Join(dir, "tests")} {
		if entries, err := os.ReadDir(checkDir); err == nil {
			for _, e := range entries {
				n := e.Name()
				if strings.HasPrefix(n, "test_") && strings.HasSuffix(n, ".py") || strings.HasSuffix(n, "_test.py") {
					if _, _, ok := findPytest(ctx); ok {
						return "pytest"
					}
					return "unittest"
				}
			}
		}
	}
	return ""
}

func shouldDiscoverTestsDir(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "tests"))
	if err != nil || !info.IsDir() {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "tests", "__init__.py"))
	return errors.Is(err, os.ErrNotExist)
}

func buildUnittestArgs(dir, target, filter string) []string {
	var args []string
	if target != "" {
		args = []string{"-m", "unittest", "-v", target}
	} else {
		args = []string{"-m", "unittest", "discover"}
		if shouldDiscoverTestsDir(dir) {
			args = append(args, "-s", "tests")
		}
		args = append(args, "-v")
	}
	if filter != "" {
		args = append(args, "-k", filter)
	}
	return args
}

func buildTestCommand(ctx context.Context, dir, runner, target, filter string) (string, []string, error) {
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
		bin, prefixArgs, ok := findPytest(ctx)
		if !ok {
			return "", nil, errors.New("pytest not installed (neither pytest binary nor python3 -m pytest is available)")
		}
		args := append([]string(nil), prefixArgs...)
		args = append(args, "-q", "--tb=short")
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
		return pyBin, buildUnittestArgs(dir, target, filter), nil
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
		args := []string{"test"}
		if filter != "" || target != "" {
			args = append(args, "--")
			if filter != "" {
				args = append(args, filter)
			}
			if target != "" {
				args = append(args, target)
			}
		}
		return bin, args, nil
	default:
		return "", nil, fmt.Errorf("unsupported test runner %q (use command=... for arbitrary runners)", runner)
	}
}

func parseTestOutput(runner, raw string, ok bool) (passed, failed int, failedTests []string) {
	ranTotal := 0
	unittestPassed := 0
	unittestFailed := 0
	summaryPassed := 0
	summaryFailed := 0
	goVerbosePassed := 0
	goVerboseFailed := 0
	goPkgPassed := 0
	goPkgFailed := 0
	var goPkgFailedNames []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		switch runner {
		case "go":
			if m := goPassRe.FindStringSubmatch(line); len(m) == 2 {
				passed++
			} else if m := goFailRe.FindStringSubmatch(line); len(m) == 2 {
				failed++
				failedTests = append(failedTests, m[1])
			} else if m := goPkgPassRe.FindStringSubmatch(line); len(m) == 2 {
				goPkgPassed++
			} else if m := goPkgFailRe.FindStringSubmatch(line); len(m) == 2 {
				goPkgFailed++
				goPkgFailedNames = append(goPkgFailedNames, m[1])
			}
		case "pytest":
			if m := pytestFailRe.FindStringSubmatch(line); len(m) == 2 {
				failedTests = append(failedTests, m[1])
			}
			if m := pytestPassCountRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > passed {
					passed = n
				}
			}
			if m := pytestFailCountRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > failed {
					failed = n
				}
			}
		case "unittest":
			if unittestPassRe.MatchString(line) {
				passed++
			} else if m := unittestFailRe.FindStringSubmatch(line); len(m) == 2 {
				failed++
				failedTests = append(failedTests, strings.TrimSpace(m[1]))
			} else if m := unittestRanRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil {
					ranTotal = n
				}
			} else if m := unittestFailedSummaryRe.FindStringSubmatch(line); len(m) == 2 {
				if n := parseUnittestFailureSummary(m[1]); n > summaryFailed {
					summaryFailed = n
				}
			}
		case "cargo":
			if cargoPassRe.MatchString(line) {
				passed++
			} else if m := cargoFailRe.FindStringSubmatch(line); len(m) == 2 {
				failed++
				failedTests = append(failedTests, m[1])
			}
		default: // npm, custom
			if m := goPassRe.FindStringSubmatch(line); len(m) == 2 {
				goVerbosePassed++
			} else if m := goFailRe.FindStringSubmatch(line); len(m) == 2 {
				goVerboseFailed++
				failedTests = append(failedTests, m[1])
			} else if m := goPkgPassRe.FindStringSubmatch(line); len(m) == 2 {
				goPkgPassed++
			} else if m := goPkgFailRe.FindStringSubmatch(line); len(m) == 2 {
				goPkgFailed++
				goPkgFailedNames = append(goPkgFailedNames, m[1])
			}
			if unittestPassRe.MatchString(line) {
				unittestPassed++
			} else if m := unittestFailRe.FindStringSubmatch(line); len(m) == 2 {
				unittestFailed++
				failedTests = append(failedTests, strings.TrimSpace(m[1]))
			} else if m := unittestRanRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil {
					ranTotal = n
				}
			} else if m := unittestFailedSummaryRe.FindStringSubmatch(line); len(m) == 2 {
				if n := parseUnittestFailureSummary(m[1]); n > summaryFailed {
					summaryFailed = n
				}
			} else if m := pytestFailRe.FindStringSubmatch(line); len(m) == 2 && !strings.HasPrefix(m[1], "(") {
				failedTests = append(failedTests, m[1])
			}
			if m := pytestPassCountRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryPassed {
					summaryPassed = n
				}
			}
			if m := pytestFailCountRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryFailed {
					summaryFailed = n
				}
			}
			if m := genericPassRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryPassed {
					summaryPassed = n
				}
			}
			if m := nodeTestPassRe.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryPassed {
					summaryPassed = n
				}
			}
			if m := nodeTestFailRe.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryFailed {
					summaryFailed = n
				}
			}
			if m := genericFailRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryFailed {
					summaryFailed = n
				}
			}
		}
	}
	if runner == "go" {
		if passed == 0 && goPkgPassed > 0 {
			passed = goPkgPassed
		}
		if failed == 0 && goPkgFailed > 0 {
			failed = goPkgFailed
			failedTests = append(failedTests, goPkgFailedNames...)
		}
	}
	if runner != "go" && runner != "pytest" && runner != "unittest" && runner != "cargo" {
		passed = max(unittestPassed, max(summaryPassed, goVerbosePassed))
		failed = max(unittestFailed, max(summaryFailed, goVerboseFailed))
		if passed == 0 && goPkgPassed > 0 {
			passed = goPkgPassed
		}
		if failed == 0 && goPkgFailed > 0 {
			failed = goPkgFailed
			failedTests = append(failedTests, goPkgFailedNames...)
		}
	}
	if runner == "unittest" && summaryFailed > failed {
		failed = summaryFailed
	}
	if (runner == "pytest" || (runner != "go" && runner != "unittest" && runner != "cargo")) && failed == 0 && len(failedTests) > 0 {
		failed = len(failedTests)
	}
	if (runner == "unittest" || (runner != "go" && runner != "pytest" && runner != "cargo")) && passed == 0 && ranTotal > 0 {
		if ok && failed == 0 {
			passed = ranTotal
		} else if !ok && failed == 0 {
			failed = ranTotal
		} else if !ok && failed > 0 && ranTotal > failed {
			passed = ranTotal - failed
		}
	}
	return passed, failed, failedTests
}

func parseUnittestFailureSummary(details string) int {
	total := 0
	for _, m := range unittestFailureCountRe.FindAllStringSubmatch(details, -1) {
		if len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				total += n
			}
		}
	}
	return total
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
	start := len(s) - maxChars
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "...[truncated]\n" + s[start:]
}
