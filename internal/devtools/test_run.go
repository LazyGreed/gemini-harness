package devtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const maxFallbackTestOutputBytes = 4 << 20

// ShellExecutor runs a shell command inside the active execution boundary (Bubblewrap in sandbox mode, host in host mode).
type ShellExecutor func(ctx context.Context, cwd, command string, timeoutSec int) (exitCode int, combined string, err error)

// TestRunOptions configures structured test execution.
type TestRunOptions struct {
	RepoPath   string
	Runner     string // auto, go, pytest, unittest, cargo, npm, vitest, jest, bun, custom
	Command    string // optional explicit test command overriding runner auto-detection
	Target     string // optional package/file/test target
	Filter     string // optional test name filter (-run / -k / -t)
	Verbose    bool   // when true, enables verbose runner flags (e.g. go test -v)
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
	goFailRe                = regexp.MustCompile(`^---\s+FAIL:\s+(\S+)`)
	goPassRe                = regexp.MustCompile(`^---\s+PASS:\s+(\S+)`)
	goPkgPassRe             = regexp.MustCompile(`^ok\s+(\S+)`)
	goPkgFailRe             = regexp.MustCompile(`^FAIL\s+(\S+)`)
	pytestFailRe            = regexp.MustCompile(`^FAILED\s+(\S+)`)
	pytestPassCountRe       = regexp.MustCompile(`\b(\d+)\s+passed\b`)
	pytestFailCountRe       = regexp.MustCompile(`\b(\d+)\s+(?:failed|errors?)\b`)
	unittestPassRe          = regexp.MustCompile(`^(\S+.*?)\s+\.\.\.\s+ok$`)
	unittestFailRe          = regexp.MustCompile(`^(\S+.*?)\s+\.\.\.\s+(?:FAIL|ERROR)$`)
	unittestRanRe           = regexp.MustCompile(`^Ran\s+(\d+)\s+tests?\s+in\b`)
	unittestFailedSummaryRe = regexp.MustCompile(`^FAILED\s+\(([^)]+)\)`)
	unittestFailureCountRe  = regexp.MustCompile(`\b(?:failures|errors)=(\d+)`)
	cargoFailRe             = regexp.MustCompile(`^test\s+(\S+)\s+\.\.\.\s+FAILED`)
	cargoPassRe             = regexp.MustCompile(`^test\s+(\S+)\s+\.\.\.\s+ok`)
	genericPassRe           = regexp.MustCompile(`(?i)\b(\d+)\s+(?:passed|passing)\b`)
	genericFailRe           = regexp.MustCompile(`(?i)\b(\d+)\s+(?:failed|failing)\b`)
	nodeTestPassRe          = regexp.MustCompile(`^(?:ℹ|#)\s*pass\s+(\d+)\b`)
	nodeTestFailRe          = regexp.MustCompile(`^(?:ℹ|#)\s*fail\s+(\d+)\b`)
	bunPassCountRe          = regexp.MustCompile(`^(\d+)\s+pass$`)
	bunFailCountRe          = regexp.MustCompile(`^(\d+)\s+fail$`)
	bunFailNameRe           = regexp.MustCompile(`^\(fail\)\s+(.+?)(?:\s+\[[^\]]+\])?$`)
	jestFailNameRe          = regexp.MustCompile(`^●\s+(.+)$`)
	vitestFailNameRe        = regexp.MustCompile(`^(?:FAIL|×)\s+(.+)$`)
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
				return TestRunResult{}, fmt.Errorf("test_run: could not detect test runner in %q (pass command=... or runner=go|pytest|unittest|cargo|npm|vitest|jest|bun)", rel)
			}
		}
		var buildErr error
		bin, cmdArgs, buildErr = buildTestCommand(ctx, dir, runner, opts.Target, opts.Filter, opts.Verbose, opts.Executor != nil)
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
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
			return os.ErrProcessDone
		}
		cmd.WaitDelay = 500 * time.Millisecond
		combined := safefs.NewLimitedBuffer(maxFallbackTestOutputBytes)
		cmd.Stdout = combined
		cmd.Stderr = combined
		runErr := cmd.Run()
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				return TestRunResult{}, fmt.Errorf("test_run: %w", runErr)
			}
		}
		raw = combined.StringUTF8()
	}
	dur := time.Since(start).Seconds()

	displayRaw := raw
	var (
		passed      int
		failed      int
		failedTests []string
	)
	if runner == "go" {
		if jp, jf, jft, compact, okJSON := parseGoTestJSON(raw); okJSON {
			passed, failed, failedTests = jp, jf, jft
			if compact != "" {
				displayRaw = compact
			}
		} else {
			passed, failed, failedTests = parseTestOutput(runner, raw, exitCode == 0)
		}
	} else {
		passed, failed, failedTests = parseTestOutput(runner, raw, exitCode == 0)
	}

	res := TestRunResult{
		OK:          exitCode == 0,
		Runner:      runner,
		Command:     cmdLine,
		ExitCode:    exitCode,
		DurationSec: dur,
		Passed:      passed,
		Failed:      failed,
		FailedTests: failedTests,
		Summary:     summarizeTestLines(displayRaw, exitCode == 0),
	}
	if exitCode != 0 {
		res.FailureTail = tailChars(displayRaw, 4000)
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
	if jsRunner := detectJSTestRunner(dir); jsRunner != "" {
		return jsRunner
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

func detectJSTestRunner(dir string) string {
	pkgPath := filepath.Join(dir, "package.json")
	hasPkg := false
	if raw, err := os.ReadFile(pkgPath); err == nil {
		hasPkg = true
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			testScript := strings.ToLower(strings.TrimSpace(pkg.Scripts["test"]))
			switch {
			case strings.Contains(testScript, "vitest"):
				return "vitest"
			case strings.Contains(testScript, "jest"):
				return "jest"
			case strings.Contains(testScript, "bun test"):
				return "bun"
			}
		}
	}
	if hasAnyGlob(dir, "vitest.config.*") {
		return "vitest"
	}
	if hasAnyGlob(dir, "jest.config.*") {
		return "jest"
	}
	for _, bunMarker := range []string{"bunfig.toml", "bun.lock", "bun.lockb"} {
		if _, err := os.Stat(filepath.Join(dir, bunMarker)); err == nil {
			return "bun"
		}
	}
	if hasPkg {
		return "npm"
	}
	return ""
}

func hasAnyGlob(dir, pattern string) bool {
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	return err == nil && len(matches) > 0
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

func resolveCargoPackageTarget(dir, target string) (string, bool) {
	if strings.HasPrefix(target, "-p ") {
		if pkg := strings.TrimSpace(strings.TrimPrefix(target, "-p ")); pkg != "" {
			return pkg, true
		}
	}
	for _, prefix := range []string{"package:", "pkg:"} {
		if strings.HasPrefix(target, prefix) {
			if pkg := strings.TrimSpace(strings.TrimPrefix(target, prefix)); pkg != "" {
				return pkg, true
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tests", target+".rs")); err == nil {
		return "", false
	}
	cargoPath := filepath.Join(dir, "Cargo.toml")
	raw, err := os.ReadFile(cargoPath)
	if err != nil {
		return "", false
	}
	var manifest struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
		Workspace struct {
			Members []string `toml:"members"`
		} `toml:"workspace"`
	}
	if err := toml.Unmarshal(raw, &manifest); err != nil {
		return "", false
	}
	if manifest.Package.Name == target {
		return target, true
	}
	for _, memberPattern := range manifest.Workspace.Members {
		memberPaths, err := filepath.Glob(filepath.Join(dir, memberPattern))
		if err != nil {
			continue
		}
		for _, memberDir := range memberPaths {
			if filepath.Base(memberDir) == target {
				return target, true
			}
			memberRaw, err := os.ReadFile(filepath.Join(memberDir, "Cargo.toml"))
			if err != nil {
				continue
			}
			var memberManifest struct {
				Package struct {
					Name string `toml:"name"`
				} `toml:"package"`
			}
			if toml.Unmarshal(memberRaw, &memberManifest) == nil && memberManifest.Package.Name == target {
				return target, true
			}
		}
	}
	return "", false
}

func resolveRunnerBin(name string, hasExecutor bool) (string, error) {
	if bin, err := exec.LookPath(name); err == nil {
		return bin, nil
	}
	if hasExecutor {
		return name, nil
	}
	return "", fmt.Errorf("%s binary not found in PATH", name)
}

func buildTestCommand(ctx context.Context, dir, runner, target, filter string, verbose, hasExecutor bool) (string, []string, error) {
	target = strings.TrimSpace(target)
	filter = strings.TrimSpace(filter)
	switch runner {
	case "go":
		bin, err := resolveRunnerBin("go", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		args := []string{"test"}
		if verbose {
			args = append(args, "-v")
		} else {
			args = append(args, "-json")
		}
		args = append(args, "-count=1")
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
		pyBin, err := resolveRunnerBin("python3", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		return pyBin, buildUnittestArgs(dir, target, filter), nil
	case "cargo":
		bin, err := resolveRunnerBin("cargo", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		args := []string{"test"}
		if target != "" {
			if pkg, ok := resolveCargoPackageTarget(dir, target); ok {
				args = append(args, "-p", pkg)
			} else {
				args = append(args, "--test", target)
			}
		}
		if filter != "" {
			args = append(args, filter)
		}
		return bin, args, nil
	case "bun":
		bin, err := resolveRunnerBin("bun", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		args := []string{"test"}
		if filter != "" {
			args = append(args, "-t", filter)
		}
		if target != "" {
			args = append(args, target)
		}
		return bin, args, nil
	case "vitest":
		bin, err := resolveRunnerBin("npx", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		args := []string{"vitest", "run"}
		if filter != "" {
			args = append(args, "-t", filter)
		}
		if target != "" {
			args = append(args, target)
		}
		return bin, args, nil
	case "jest":
		bin, err := resolveRunnerBin("npx", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		args := []string{"jest"}
		if filter != "" {
			args = append(args, "-t", filter)
		}
		if target != "" {
			args = append(args, target)
		}
		return bin, args, nil
	case "npm":
		bin, err := resolveRunnerBin("npm", hasExecutor)
		if err != nil {
			return "", nil, err
		}
		args := []string{"test"}
		if target != "" || filter != "" {
			args = append(args, "--")
			if target != "" {
				args = append(args, target)
			}
			if filter != "" {
				args = append(args, filter)
			}
		}
		return bin, args, nil
	default:
		return "", nil, fmt.Errorf("unsupported test runner %q (use command=... for arbitrary runners)", runner)
	}
}

type goTestJSONEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

func parseGoTestJSON(raw string) (passed, failed int, failedTests []string, compact string, ok bool) {
	type testKey struct {
		pkg  string
		test string
	}
	testOutputs := make(map[testKey][]string)
	var pkgLines []string
	var nonJSONLines []string
	failedKeys := make(map[testKey]bool)
	var failedOrder []testKey
	goPkgPassed := 0
	goPkgFailed := 0
	var goPkgFailedNames []string
	jsonEvents := 0

	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "{") {
			nonJSONLines = append(nonJSONLines, line)
			continue
		}
		var ev goTestJSONEvent
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || ev.Action == "" {
			nonJSONLines = append(nonJSONLines, line)
			continue
		}
		jsonEvents++
		switch ev.Action {
		case "output":
			if ev.Test != "" {
				k := testKey{pkg: ev.Package, test: ev.Test}
				testOutputs[k] = append(testOutputs[k], strings.TrimRight(ev.Output, "\r\n"))
			} else if out := strings.TrimRight(ev.Output, "\r\n"); out != "" {
				pkgLines = append(pkgLines, out)
			}
		case "pass":
			if ev.Test != "" {
				passed++
			} else if ev.Package != "" {
				goPkgPassed++
			}
		case "fail":
			if ev.Test != "" {
				failed++
				failedTests = append(failedTests, ev.Test)
				k := testKey{pkg: ev.Package, test: ev.Test}
				if !failedKeys[k] {
					failedKeys[k] = true
					failedOrder = append(failedOrder, k)
				}
			} else if ev.Package != "" {
				goPkgFailed++
				goPkgFailedNames = append(goPkgFailedNames, ev.Package)
			}
		}
	}
	if jsonEvents == 0 {
		return 0, 0, nil, "", false
	}
	if passed == 0 && goPkgPassed > 0 {
		passed = goPkgPassed
	}
	if failed == 0 && goPkgFailed > 0 {
		failed = goPkgFailed
		failedTests = append(failedTests, goPkgFailedNames...)
	}

	var outLines []string
	outLines = append(outLines, nonJSONLines...)
	for _, k := range failedOrder {
		outLines = append(outLines, testOutputs[k]...)
	}
	for _, l := range pkgLines {
		t := strings.TrimSpace(l)
		if t == "PASS" || t == "FAIL" {
			continue
		}
		outLines = append(outLines, l)
	}
	return passed, failed, failedTests, strings.Join(outLines, "\n"), true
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
		default: // npm, vitest, jest, bun, custom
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
			} else if m := bunFailNameRe.FindStringSubmatch(line); len(m) == 2 {
				failedTests = append(failedTests, strings.TrimSpace(m[1]))
			} else if m := jestFailNameRe.FindStringSubmatch(line); len(m) == 2 {
				failedTests = append(failedTests, strings.TrimSpace(m[1]))
			} else if (runner == "vitest") && vitestFailNameRe.MatchString(line) {
				if m := vitestFailNameRe.FindStringSubmatch(line); len(m) == 2 {
					failedTests = append(failedTests, strings.TrimSpace(m[1]))
				}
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
			if m := nodeTestPassRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryPassed {
					summaryPassed = n
				}
			}
			if m := nodeTestFailRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryFailed {
					summaryFailed = n
				}
			}
			if m := bunPassCountRe.FindStringSubmatch(line); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n > summaryPassed {
					summaryPassed = n
				}
			}
			if m := bunFailCountRe.FindStringSubmatch(line); len(m) == 2 {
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
