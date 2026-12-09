package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	maxProgramSize = 96 << 10
	maxInputSize   = 1 << 20
	// MaxInputSize is the maximum stdin byte size accepted by code_run.
	MaxInputSize   = maxInputSize
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)
var ansiEscape = regexp.MustCompile("\x1b(?:\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[@-Z\\\\-_])")

func validateQuota(quota string) error {
	amount, ok := strings.CutSuffix(quota, "%")
	number, err := strconv.ParseFloat(amount, 64)
	if !ok || err != nil || number <= 0 || math.IsNaN(number) || math.IsInf(number, 0) {
		return errors.New("CPUQuota must be a positive percentage")
	}
	return nil
}

func memoryBytes(spec string) (uint64, error) {
	spec = strings.ToUpper(strings.TrimSpace(spec))
	var shift uint
	if len(spec) > 0 {
		if unit := strings.IndexByte("KMGT", spec[len(spec)-1]); unit >= 0 {
			shift = uint(unit+1) * 10
			spec = spec[:len(spec)-1]
		}
	}
	value, err := strconv.ParseUint(spec, 10, 64)
	if err != nil || value == 0 || value > math.MaxUint64>>shift {
		return 0, errors.New("MemoryMax must be a positive byte count or use K, M, G, T")
	}
	return value << shift, nil
}

func (e *Engine) probeSystemd() string {
	tool := trustedTool("systemd-run")
	if tool == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, "--user", "--scope", "--quiet", "--expand-environment=no", "--", "/usr/bin/true")
	cmd.Env = e.hostEnv
	if cmd.Run() != nil {
		return ""
	}
	return tool
}

// Command builds a Bubblewrap command for trusted callers such as verification
// and job management. Preserve ExtraFiles through Start, then call
// ReleaseCommandFiles. Canceling ctx kills the Bubblewrap supervisor. Use
// Detached and an independent context when a job manager owns cancellation and
// the sandbox must survive the launching process. TimeoutSec, if set, runs a
// timer inside the PID namespace.
func (e *Engine) Command(ctx context.Context, request Request) (*exec.Cmd, error) {
	if strings.TrimSpace(request.Command) == "" {
		return nil, errors.New("command must not be empty")
	}
	return e.command(ctx, request, shellProgram(request.Command, request.LoginShell), e.memory)
}

// ReleaseCommandFiles closes descriptors allocated for cmd by compute, leaving
// the engine's root and any caller-owned files open. Call after Start returns,
// including on failure, or when discarding a command that will never start.
func ReleaseCommandFiles(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	for _, file := range cmd.ExtraFiles {
		if file != nil && file.Name() == commandFileName {
			file.Close()
		}
	}
}

func shellProgram(script string, login bool) []string {
	if login {
		return []string{"/bin/bash", "-l", "-c", script}
	}
	return []string{"/bin/sh", "-c", script}
}

func (e *Engine) command(ctx context.Context, request Request, program []string, memory uint64) (*exec.Cmd, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	execMode, allowNetwork, allowGPU, _ := e.Policy()
	if execMode == "host" && !e.scoped {
		return e.hostCommand(ctx, request, program)
	}
	rel, err := e.validateSandboxRequest(request, program)
	if err != nil {
		return nil, err
	}
	args, files, err := e.buildSandboxArgs(ctx, request, rel, program, allowNetwork, allowGPU)
	if err != nil {
		return nil, err
	}
	args, err = e.wrapResourceLimits(args, memory)
	if err != nil {
		for _, file := range files[1:] {
			if file != e.tmpHost {
				file.Close()
			}
		}
		return nil, err
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append([]string(nil), e.hostEnv...)
	cmd.ExtraFiles = files
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd, nil
}

func (e *Engine) validateSandboxRequest(request Request, program []string) (string, error) {
	if e.bwrap == "" {
		return "", errors.New("Bubblewrap is required for compute execution")
	}
	if e.scoped && request.EnvProfile != "" {
		return "", errors.New("scoped checkouts cannot use credential profiles")
	}
	if e.cfg.RequireAggregateLimits && e.systemd == "" {
		return "", errors.New("aggregate compute limits require a systemd user scope")
	}
	if request.TimeoutSec < 0 {
		return "", errors.New("timeout_sec must be nonnegative")
	}
	size := 0
	for _, arg := range program {
		size += len(arg)
		if strings.ContainsRune(arg, 0) {
			return "", errors.New("program contains a NUL byte")
		}
	}
	if size > maxProgramSize {
		return "", fmt.Errorf("program exceeds %d bytes", maxProgramSize)
	}
	cwd := request.CWD
	if cwd == "" {
		cwd = "."
	}
	rel, err := e.relative(cwd)
	if err != nil {
		return "", err
	}
	dir, err := e.openDir(rel, false)
	if err != nil {
		return "", fmt.Errorf("invalid working directory: %w", err)
	}
	dir.Close()
	if err := e.checkSubmounts(); err != nil {
		return "", err
	}
	if !e.scoped {
		mask, err := e.openDir(".harness", false)
		if err != nil {
			return "", fmt.Errorf("invalid control-plane mountpoint: %w", err)
		}
		mask.Close()
		for path := range e.worktreeDirs {
			if err := e.checkWorktreeDir(path); err != nil {
				return "", fmt.Errorf("invalid worktree mountpoint %s: %w", path, err)
			}
		}
	}
	return rel, nil
}

func (e *Engine) buildSandboxArgs(ctx context.Context, request Request, rel string, program []string, allowNetwork, allowGPU bool) ([]string, []*os.File, error) {
	args := []string{e.bwrap,
		"--unshare-all", "--unshare-user", "--disable-userns", "--cap-drop", "ALL",
		"--new-session", "--clearenv",
		"--ro-bind", "/usr", "/usr", "--ro-bind", "/bin", "/bin", "--ro-bind", "/lib", "/lib",
		"--ro-bind-try", "/lib64", "/lib64", "--ro-bind-try", "/opt/cuda", "/opt/cuda",
		"--proc", "/proc", "--dev", "/dev",
		"--size", "67108864", "--tmpfs", "/var/tmp",
		"--size", "67108864", "--tmpfs", "/dev/shm",
	}
	if !request.Detached {
		args = append(args, "--die-with-parent")
	}
	for _, public := range []string{"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ssl/certs", "/etc/ca-certificates", "/etc/passwd", "/etc/group", "/etc/localtime"} {
		args = append(args, "--ro-bind-try", public, public)
	}
	if allowNetwork {
		args = append(args, "--share-net")
		for _, path := range []string{"/etc/resolv.conf", "/etc/hosts"} {
			args = append(args, "--ro-bind-try", path, path)
		}
	}
	bind := "--bind-fd"
	if request.ReadOnly {
		bind = "--ro-bind-fd"
	}
	filterFile := e.socketFilterOffline
	if allowNetwork {
		filterFile = e.socketFilterOnline
	}
	socketFilter, err := openCommandFile(filterFile)
	if err != nil {
		return nil, nil, fmt.Errorf("open sandbox socket filter: %w", err)
	}
	files := []*os.File{e.root, socketFilter}
	built := false
	defer func() {
		if !built {
			for _, file := range files[1:] {
				if file != e.tmpHost {
					file.Close()
				}
			}
		}
	}()
	if e.tmpHost != nil {
		tmpFD := strconv.Itoa(3 + len(files))
		files = append(files, e.tmpHost)
		args = append(args, "--bind-fd", tmpFD, "/tmp", "--dir", "/tmp/compute-home")
	} else {
		args = append(args, "--size", strconv.FormatUint(e.tmpSize, 10), "--tmpfs", "/tmp", "--dir", "/tmp/compute-home")
	}
	root := e.cfg.Root
	args = append(args, bind, "3", root, "--seccomp", "4")
	if !e.scoped {
		protectedDir := filepath.Join(root, ".harness")
		args = append(args, "--tmpfs", protectedDir, "--remount-ro", protectedDir)
	}
	args, files, err = e.appendMetadataMounts(ctx, args, files, bind)
	if err != nil {
		return nil, nil, err
	}
	if allowGPU && request.AllowGPU {
		args = append(args, "--ro-bind", "/sys", "/sys")
		for _, dev := range []string{"/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools", "/dev/nvidia-modeset", "/dev/nvidia-caps", "/dev/dri"} {
			args = append(args, "--dev-bind-try", dev, dev)
		}
	}
	args = append(args,
		"--setenv", "HOME", "/tmp/compute-home", "--setenv", "TMPDIR", "/tmp",
		"--setenv", "PATH", "/usr/local/bin:/usr/bin:/bin:/opt/cuda/bin", "--setenv", "TERM", "dumb",
		"--setenv", "UV_CACHE_DIR", "/tmp/compute-home/.cache/uv", "--setenv", "HF_HOME", "/tmp/compute-home/.cache/hf",
	)
	if request.EnvProfile != "" {
		profile, err := e.loadProfile(request.EnvProfile)
		if err != nil {
			return nil, nil, err
		}
		for key, value := range profile {
			args = append(args, "--setenv", key, value)
		}
	}

	args = append(args, "--chdir", root, "--")
	if request.TimeoutSec > 0 {
		seconds := min(request.TimeoutSec, e.cfg.MaxTimeoutSec)
		// Ubuntu ships GNU timeout as gnutimeout alongside uutils timeout,
		// which spawns with a SOCK_SEQPACKET socket pair blocked by seccomp.
		timeout := trustedTool("gnutimeout")
		if timeout == "" {
			timeout = "/usr/bin/timeout"
		}
		args = append(args, timeout, "--foreground", "--signal=KILL", strconv.Itoa(seconds))
	}
	// Check the physical working directory inside the sandbox, where it cannot
	// resolve into the host. The shell retains that directory through exec.
	args = append(args, "/bin/bash", "--noprofile", "--norc", "-p", "-c", `
cd -P -- "$1" || exit 125
actual=$(pwd -P) || exit 125
[ "$actual" = "$1" ] || exit 125
shift
exec "$@"
`, "compute", filepath.Join(root, rel))
	args = append(args, program...)
	built = true
	return args, files, nil
}

func (e *Engine) wrapResourceLimits(args []string, memory uint64) ([]string, error) {
	if e.systemd != "" {
		return append([]string{e.systemd, "--user", "--scope", "--quiet", "--expand-environment=no",
			"-p", fmt.Sprintf("MemoryMax=%d", memory), "-p", "CPUQuota=" + e.cfg.CPUQuota,
			"-p", fmt.Sprintf("TasksMax=%d", e.cfg.TasksMax), "--"}, args...), nil
	}
	if e.prlimit != "" {
		return append([]string{e.prlimit, fmt.Sprintf("--as=%d:%d", memory, memory), "--"}, args...), nil
	}
	return nil, errors.New("compute resource limits require systemd-run or prlimit")
}

// killProcessTree terminates a command and, when it leads its own process
// group (host mode Setpgid or Bubblewrap --new-session), every descendant in
// that group. The process kill remains the fallback for wrapper supervisors
// such as systemd-run and prlimit.
func killProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return os.ErrProcessDone
}

func (e *Engine) hostCommand(ctx context.Context, request Request, program []string) (*exec.Cmd, error) {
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
	cwd := request.CWD
	if cwd == "" {
		cwd = "."
	}
	var cmdDir string
	if e.isOutsideWorkspace(cwd) {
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
		argv = append([]string{timeout, "--foreground", "--signal=KILL", strconv.Itoa(seconds)}, program...)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = cmdDir
	env := os.Environ()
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd, nil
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
	execMode, allowNetwork, allowGPU, _ := e.Policy()
	hostMode := execMode == "host" && !e.scoped
	request := Request{
		CWD: a.str("cwd", "."), EnvProfile: a.str("env_profile", a.str("credential_profile", "")),
		ReadOnly: a.boolean("read_only", false), AllowGPU: a.boolean("allow_gpu", name == "shell_exec" && allowGPU),
		LoginShell: a.boolean("login_shell", false),
	}
	seconds := a.integer("timeout_sec", e.cfg.DefaultTimeoutSec, 1, e.cfg.MaxTimeoutSec)
	limit := a.integer("max_output_chars", e.cfg.MaxOutputChars, 1, e.cfg.MaxOutputChars)
	stdin := a.str("stdin", "")
	memory := e.memory
	memorySpec := a.str("memory_max", "")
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
	if memorySpec != "" {
		requested, err := memoryBytes(memorySpec)
		if err != nil {
			return nil, err
		}
		memory = min(memory, requested)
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
	cmd, err := e.command(runCtx, request, program, memory)
	if err != nil {
		return nil, err
	}
	stdout, stderr := boundedOutput{max: limit}, boundedOutput{max: limit}
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Start()
	ReleaseCommandFiles(cmd)
	if err != nil {
		if hostMode {
			return nil, fmt.Errorf("start host execution: %w", err)
		}
		return nil, fmt.Errorf("start Bubblewrap execution: %w", err)
	}
	err = cmd.Wait()
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	canceled := errors.Is(runCtx.Err(), context.Canceled)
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
	truncated := stdout.truncated || stderr.truncated
	cwd := "."
	if request.CWD != "" {
		if hostMode && e.isOutsideWorkspace(request.CWD) {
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
		"truncated": truncated, "spill_path": nil, "cwd": cwd,
		"read_only": request.ReadOnly && !hostMode, "allow_network": hostMode || allowNetwork, "allow_gpu": hostMode || (allowGPU && request.AllowGPU),
		"used_systemd_scope": !hostMode && e.systemd != "",
	}, nil
}

type boundedOutput struct {
	buffer    bytes.Buffer
	max       int
	truncated bool
}

func (out *boundedOutput) Write(p []byte) (int, error) {
	n := min(len(p), out.max-out.buffer.Len())
	out.truncated = out.truncated || n < len(p)
	out.buffer.Write(p[:n])
	return len(p), nil
}

func (out *boundedOutput) String() string {
	return out.buffer.String()
}

func cleanOutput(value string) string {
	value = ansiEscape.ReplaceAllString(value, "")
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
