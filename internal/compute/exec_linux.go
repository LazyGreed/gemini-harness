package compute

import (
	"bytes"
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
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	maxProgramSize = 96 << 10
	maxInputSize   = 1 << 20
	// MaxInputSize is the maximum stdin byte size accepted by code_run.
	MaxInputSize = maxInputSize
	// defaultSpillCapBytes is the hard per-stream capture cap (4 MiB) before
	// bytes are permanently dropped. Output between max_output_chars and this
	// cap is spilled to disk without data loss so output middleware can index
	// the complete output.
	defaultSpillCapBytes = 4 << 20
	spillFilePrefix      = "gemini-harness-spill-"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)
var ansiEscape = regexp.MustCompile("\x1b(?:\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[@-Z\\\\-_])")

// Command builds a native Linux command for trusted callers such as verification
// and job management. Canceling ctx kills the command's entire process group.
// Use Detached and an independent context when a job manager owns cancellation
// and the process must survive the launching process.
func (e *Engine) Command(ctx context.Context, request Request) (*exec.Cmd, error) {
	if strings.TrimSpace(request.Command) == "" {
		return nil, errors.New("command must not be empty")
	}
	return e.command(ctx, request, shellProgram(request.Command, request.LoginShell))
}

func shellProgram(script string, login bool) []string {
	if login {
		return []string{"/bin/bash", "-l", "-c", script}
	}
	if _, err := os.Stat("/bin/bash"); err == nil {
		return []string{"/bin/bash", "-c", script}
	}
	return []string{"/bin/sh", "-c", script}
}

func (e *Engine) command(ctx context.Context, request Request, program []string) (*exec.Cmd, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.scoped && request.EnvProfile != "" {
		return nil, errors.New("scoped checkouts cannot use credential profiles")
	}
	if request.TimeoutSec < 0 {
		return nil, errors.New("timeout_sec must be nonnegative")
	}
	size := 0
	for _, arg := range program {
		size += len(arg)
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("program contains a NUL byte")
		}
	}
	if size > maxProgramSize {
		return nil, fmt.Errorf("program exceeds %d bytes", maxProgramSize)
	}
	if err := e.checkSubmounts(); err != nil {
		return nil, err
	}
	if !e.scoped {
		mask, err := e.openDir(".harness", false)
		if err != nil {
			return nil, fmt.Errorf("invalid control-plane directory: %w", err)
		}
		mask.Close()
		for path := range e.worktreeDirs {
			if err := e.checkWorktreeDir(path); err != nil {
				return nil, fmt.Errorf("invalid worktree directory %s: %w", path, err)
			}
		}
	}

	cwd := request.CWD
	if cwd == "" {
		cwd = "."
	}
	var cmdDir string
	if !e.scoped && e.isOutsideWorkspace(cwd) {
		absDir, err := e.resolveHostPath(cwd)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(absDir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("invalid working directory: %q", cwd)
		}
		cmdDir = absDir
	} else {
		rel, err := e.relative(cwd)
		if err != nil {
			return nil, err
		}
		dir, err := e.openDir(rel, false)
		if err != nil {
			return nil, fmt.Errorf("invalid working directory: %w", err)
		}
		dir.Close()
		cmdDir = filepath.Join(e.cfg.Root, rel)
	}

	argv := program
	if request.TimeoutSec > 0 {
		seconds := min(request.TimeoutSec, e.cfg.MaxTimeoutSec)
		timeout := trustedTool("gnutimeout")
		if timeout == "" {
			timeout = "/usr/bin/timeout"
		}
		argv = append([]string{timeout, "--kill-after=2s", "--signal=TERM", strconv.Itoa(seconds)}, program...)
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = cmdDir
	env := defaultCommandEnv(os.Environ())
	if request.EnvProfile != "" {
		profile, err := e.loadProfile(request.EnvProfile)
		if err != nil {
			return nil, err
		}
		for key, value := range profile {
			env = append(env, key+"="+value)
		}
	}
	cmd.Env = env
	attr := &syscall.SysProcAttr{Setpgid: true}
	if !request.Detached {
		attr.Pdeathsig = syscall.SIGKILL
	}
	cmd.SysProcAttr = attr
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd, nil
}

// killProcessGroup unconditionally sends SIGKILL to process group pgid.
// Because every command is started with Setpgid: true, its process group ID
// equals the leader PID even after the leader exits or becomes a zombie.
func killProcessGroup(pgid int) error {
	if pgid <= 1 {
		return nil
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// killProcessTree terminates a command and every descendant in its process group.
func killProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pgErr := killProcessGroup(cmd.Process.Pid)
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if pgErr != nil {
		return pgErr
	}
	return os.ErrProcessDone
}

func (e *Engine) loadProfile(name string) (map[string]string, error) {
	file, info, err := e.openPath(".harness/private/scoped_env.json")
	if err != nil {
		return nil, errors.New("scoped environment store is unavailable")
	}
	defer file.Close()
	if !info.Mode().IsRegular() {
		return nil, errors.New("invalid scoped environment store")
	}
	raw, err := readBounded(file, 64<<10)
	if err != nil {
		return nil, errors.New("cannot read scoped environment store")
	}
	var profiles map[string]map[string]string
	if err := json.Unmarshal(raw, &profiles); err != nil {
		return nil, errors.New("invalid scoped environment store")
	}
	profile, exists := profiles[name]
	if !exists || profile == nil {
		return nil, errors.New("unknown scoped environment profile")
	}
	for key, value := range profile {
		if !envName.MatchString(key) || strings.ContainsRune(value, 0) || reservedEnv(key) {
			return nil, errors.New("scoped environment profile contains a forbidden variable")
		}
	}
	return profile, nil
}

func defaultCommandEnv(base []string) []string {
	home, _ := os.UserHomeDir()
	pathCandidates := []string{"/opt/cuda/bin", "/usr/local/cuda/bin"}
	if home != "" {
		pathCandidates = append(pathCandidates,
			filepath.Join(home, "miniforge3", "bin"),
			filepath.Join(home, "mambaforge", "bin"),
			filepath.Join(home, "miniconda3", "bin"),
			filepath.Join(home, "anaconda3", "bin"),
		)
	}
	pathCandidates = append(pathCandidates, "/opt/conda/bin", "/opt/miniconda3/bin")
	ldCandidates := []string{"/opt/cuda/lib64", "/usr/local/cuda/lib64", "/usr/local/cuda/targets/x86_64-linux/lib"}

	out := append([]string(nil), base...)
	out = appendEnvDirs(out, "PATH", pathCandidates)
	out = appendEnvDirs(out, "LD_LIBRARY_PATH", ldCandidates)
	return out
}

func appendEnvDirs(env []string, key string, candidates []string) []string {
	prefix := key + "="
	idx := -1
	current := ""
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			idx = i
			current = strings.TrimPrefix(entry, prefix)
			break
		}
	}
	seen := make(map[string]bool)
	var parts []string
	for _, p := range strings.Split(current, string(os.PathListSeparator)) {
		if p != "" {
			seen[p] = true
			parts = append(parts, p)
		}
	}
	added := false
	for _, dir := range candidates {
		if dir == "" || seen[dir] {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			seen[dir] = true
			parts = append(parts, dir)
			added = true
		}
	}
	if !added {
		return env
	}
	val := prefix + strings.Join(parts, string(os.PathListSeparator))
	if idx >= 0 {
		env[idx] = val
		return env
	}
	return append(env, val)
}

func reservedEnv(key string) bool {
	for _, prefix := range []string{"GEMINI_", "MCP_", "CUA_", "DBUS_", "XDG_", "LD_", "DYLD_", "BASH_"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	switch key {
	case "HOME", "PATH", "TMPDIR", "TERM", "UV_CACHE_DIR", "HF_HOME", "ENV", "DISPLAY", "XAUTHORITY", "CDPATH":
		return true
	}
	return false
}

func codeProgram(language, source string) ([]string, error) {
	if strings.TrimSpace(source) == "" {
		return nil, errors.New("code must not be empty")
	}
	switch strings.ToLower(language) {
	case "", "sh", "shell", "shellscript", "shell-script", "posix-sh":
		return shellProgram(source, false), nil
	case "bash":
		return []string{"/bin/bash", "--noprofile", "--norc", "-c", source}, nil
	case "python", "python3", "py":
		return []string{"python3", "-c", source}, nil
	case "javascript", "js", "node", "nodejs":
		return []string{"node", "-e", source}, nil
	case "ruby", "perl":
		return []string{strings.ToLower(language), "-e", source}, nil
	case "lua":
		return []string{"lua", "-e", source}, nil
	default:
		return nil, errors.New("unsupported code language")
	}
}

func (e *Engine) run(ctx context.Context, name string, a *arguments) (any, error) {
	if _, provided := a.values["detached"]; provided {
		return nil, errors.New("detached mode is reserved for the jobs manager")
	}
	_, _, allowGPU, _ := e.Policy()
	request := Request{
		CWD:        a.str("cwd", "."),
		EnvProfile: a.str("env_profile", a.str("credential_profile", "")),
		ReadOnly:   a.boolean("read_only", false),
		AllowGPU:   a.boolean("allow_gpu", name == "shell_exec" && allowGPU),
		LoginShell: a.boolean("login_shell", false),
	}
	seconds := a.integer("timeout_sec", e.cfg.DefaultTimeoutSec, 1, e.cfg.MaxTimeoutSec)
	limit := a.integer("max_output_chars", e.cfg.MaxOutputChars, 1, e.cfg.MaxOutputChars)
	mergeStderr := a.boolean("merge_stderr", false)
	stdin := a.str("stdin", "")
	var program []string
	var err error
	if name == "code_run" {
		language := a.str("language", a.str("interpreter", ""))
		source := a.str("code", a.str("script", a.str("command", "")))
		if request.EnvProfile != "" || request.LoginShell {
			return nil, errors.New("code_run uses a clean environment without a login shell")
		}
		program, err = codeProgram(language, source)
	} else {
		script := a.required("command")
		if strings.TrimSpace(script) == "" {
			err = errors.New("command must not be empty")
		}
		program = shellProgram(script, request.LoginShell)
	}
	if a.err != nil {
		return nil, a.err
	}
	if err != nil {
		return nil, err
	}
	if len(stdin) > maxInputSize {
		return nil, fmt.Errorf("stdin exceeds %d bytes", maxInputSize)
	}
	started := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	e.mu.Lock()
	e.active[&cancel] = struct{}{}
	e.mu.Unlock()
	defer func() {
		cancel()
		e.mu.Lock()
		delete(e.active, &cancel)
		e.mu.Unlock()
	}()
	cmd, err := e.command(runCtx, request, program)
	if err != nil {
		return nil, err
	}
	spillCap := max(limit, defaultSpillCapBytes)
	stdout, stderr := boundedOutput{max: spillCap}, boundedOutput{max: spillCap}
	cmd.Stdin = strings.NewReader(stdin)
	if mergeStderr {
		cmd.Stdout, cmd.Stderr = &stdout, &stdout
	} else {
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start command execution: %w", err)
	}
	pgid := cmd.Process.Pid
	err = cmd.Wait()
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	canceled := errors.Is(runCtx.Err(), context.Canceled)
	if timedOut || canceled || ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		_ = killProcessGroup(pgid)
	}
	exitCode := 0
	if timedOut {
		exitCode = 124
	} else if canceled {
		exitCode = 130
	} else if err != nil {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) && !errors.Is(err, exec.ErrWaitDelay) {
			return nil, err
		}
		exitCode = cmd.ProcessState.ExitCode()
		if errors.Is(err, exec.ErrWaitDelay) && exitCode == 0 {
			exitCode = 125
		}
	}
	out, errOut := cleanOutput(stdout.String()), cleanOutput(stderr.String())
	stdoutTruncated, stderrTruncated := stdout.isTruncated(), stderr.isTruncated()
	truncated := stdoutTruncated || stderrTruncated
	var spillPath any
	if len(out) > limit || len(errOut) > limit {
		if path, spillErr := writeSpillFile(out, errOut, stdoutTruncated, stderrTruncated); spillErr == nil {
			spillPath = path
		} else {
			truncated = true
		}
	}
	cwd := "."
	if request.CWD != "" {
		if !e.scoped && e.isOutsideWorkspace(request.CWD) {
			if resolved, err := e.resolveHostPath(request.CWD); err == nil {
				cwd = resolved
			}
		} else {
			cwd, _ = e.relative(request.CWD)
		}
	}
	return map[string]any{
		"ok": exitCode == 0, "exit_code": exitCode, "timed_out": timedOut, "canceled": canceled,
		"duration_sec": time.Since(started).Seconds(), "stdout": clip(out, limit), "stderr": clip(errOut, limit),
		"truncated": truncated, "spill_path": spillPath, "cwd": cwd,
		"allow_network": true, "allow_gpu": true,
	}, nil
}

type spillPayload struct {
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

func writeSpillFile(stdout, stderr string, stdoutTruncated, stderrTruncated bool) (string, error) {
	raw, err := json.Marshal(spillPayload{
		Stdout:          stdout,
		Stderr:          stderr,
		StdoutTruncated: stdoutTruncated,
		StderrTruncated: stderrTruncated,
	})
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", spillFilePrefix+"*.json")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

type boundedOutput struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	max       int
	truncated bool
}

func (out *boundedOutput) Write(p []byte) (int, error) {
	out.mu.Lock()
	defer out.mu.Unlock()
	n := min(len(p), out.max-out.buffer.Len())
	out.truncated = out.truncated || n < len(p)
	out.buffer.Write(p[:n])
	return len(p), nil
}

func (out *boundedOutput) String() string {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.buffer.String()
}

func (out *boundedOutput) isTruncated() bool {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.truncated
}

func cleanOutput(value string) string {
	if strings.IndexByte(value, 0x1b) >= 0 {
		value = ansiEscape.ReplaceAllString(value, "")
	}
	value = strings.ToValidUTF8(value, "\uFFFD")
	var lines []string
	for part := range strings.SplitSeq(value, "\n") {
		lines = append(lines, part)
	}
	var result []string
	for len(lines) > 0 {
		line := lines[0]
		next := 1
		for next < len(lines) && lines[next] == line {
			next++
		}
		if next >= 3 {
			result = append(result, line, fmt.Sprintf("[repeated x%d]", next-1))
		} else {
			result = append(result, lines[:next]...)
		}
		lines = lines[next:]
	}
	return strings.Join(result, "\n")
}

func clip(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}
