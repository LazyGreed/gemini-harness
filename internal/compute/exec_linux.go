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
	"sort"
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

// Command builds a Bubblewrap or native Linux command for trusted callers such
// as verification and job management. Preserve ExtraFiles through Start, then
// call ReleaseCommandFiles. Canceling ctx kills the command or Bubblewrap
// supervisor. Use Detached and an independent context when a job manager owns
// cancellation and the process must survive the launching process.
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
	if _, err := os.Stat("/bin/bash"); err == nil {
		return []string{"/bin/bash", "-c", script}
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
	e.mu.Lock()
	bwrapPath := e.bwrap
	systemdPath := e.systemd
	e.mu.Unlock()

	rel, err := e.validateSandboxRequest(request, program, bwrapPath, systemdPath)
	if err != nil {
		return nil, err
	}
	args, files, err := e.buildSandboxArgs(ctx, request, rel, program, bwrapPath, allowNetwork, allowGPU)
	if err != nil {
		return nil, err
	}
	args, err = e.wrapResourceLimits(args, memory, systemdPath)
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
	if !request.Detached {
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	}
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd, nil
}

func (e *Engine) validateSandboxRequest(request Request, program []string, bwrapPath, systemdPath string) (string, error) {
	if bwrapPath == "" {
		return "", errors.New("Bubblewrap is required for sandbox execution; install bwrap or set execution_mode = \"host\"")
	}
	if e.scoped && request.EnvProfile != "" {
		return "", errors.New("scoped checkouts cannot use credential profiles")
	}
	if e.cfg.RequireAggregateLimits && systemdPath == "" {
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

func (e *Engine) buildSandboxArgs(ctx context.Context, request Request, rel string, program []string, bwrapPath string, allowNetwork, allowGPU bool) ([]string, []*os.File, error) {
	args := []string{bwrapPath,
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
	envFD := 0
	if request.EnvProfile != "" {
		profile, err := e.loadProfile(request.EnvProfile)
		if err != nil {
			return nil, nil, err
		}
		if len(profile) > 0 {
			envFile, err := openEnvProfileFile(profile)
			if err != nil {
				return nil, nil, fmt.Errorf("prepare scoped environment: %w", err)
			}
			envFD = 3 + len(files)
			files = append(files, envFile)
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
	wrapperScript := `
cd -P -- "$1" || exit 125
actual=$(pwd -P) || exit 125
[ "$actual" = "$1" ] || exit 125
shift
exec "$@"
`
	if envFD > 0 {
		wrapperScript = fmt.Sprintf(`
while IFS= read -r -d '' __k && IFS= read -r -d '' __v; do
printf -v "$__k" '%%s' "$__v"
export "$__k"
done <&%d
exec %d<&-
unset __k __v
`, envFD, envFD) + wrapperScript
	}
	args = append(args, "/bin/bash", "--noprofile", "--norc", "-p", "-c", wrapperScript, "compute", filepath.Join(root, rel))
	args = append(args, program...)
	built = true
	return args, files, nil
}

func (e *Engine) wrapResourceLimits(args []string, memory uint64, systemdPath string) ([]string, error) {
	if systemdPath != "" {
		return append([]string{systemdPath, "--user", "--scope", "--quiet", "--expand-environment=no",
			"-p", fmt.Sprintf("MemoryMax=%d", memory), "-p", "CPUQuota=" + e.cfg.CPUQuota,
			"-p", fmt.Sprintf("TasksMax=%d", e.cfg.TasksMax), "--"}, args...), nil
	}
	if e.prlimit != "" {
		return append([]string{e.prlimit, fmt.Sprintf("--as=%d:%d", memory, memory), "--"}, args...), nil
	}
	return nil, errors.New("compute resource limits require systemd-run or prlimit")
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
	treeMarker := computeTreeEnvKey + "=" + newTreeToken()
	env = append(env, treeMarker)
	cmd.Env = env
	attr := &syscall.SysProcAttr{Setpgid: true}
	if !request.Detached {
		attr.Pdeathsig = syscall.SIGKILL
	}
	cmd.SysProcAttr = attr
	cmd.Cancel = func() error { return killProcessTreeWithMarker(cmd, treeMarker) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd, nil
}

// killProcessGroup unconditionally sends SIGKILL to process group pgid.
// Because every host command is started with Setpgid: true, its process group ID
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

// killProcessTree terminates a command and, when it leads its own process
// group (host mode Setpgid or Bubblewrap --new-session), every descendant in
// that group as well as any setsid()-detached descendants.
func killProcessTree(cmd *exec.Cmd) error {
	return killProcessTreeWithMarker(cmd, "")
}

func killProcessTreeWithMarker(cmd *exec.Cmd, treeMarker string) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	// Reap /proc descendants and env-tagged setsid() orphans before killing the leader
	// so parent-child chains are still intact, then follow with group + leader kill.
	_ = reapProcessTree(pid, treeMarker)
	var pgErr error
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		pgErr = killProcessGroup(pid)
	} else if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
		pgErr = killProcessGroup(pid)
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	// Final sweep to catch any child forked between the first sweep and leader SIGKILL.
	_ = reapProcessTree(pid, treeMarker)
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
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("scoped environment store must not be group- or world-accessible")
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

func openEnvProfileFile(profile map[string]string) (*os.File, error) {
	keys := make([]string, 0, len(profile))
	for k := range profile {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buf bytes.Buffer
	for _, k := range keys {
		buf.WriteString(k)
		buf.WriteByte(0)
		buf.WriteString(profile[k])
		buf.WriteByte(0)
	}

	tmp, err := os.CreateTemp("", "compute-env-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(tmp.Name()); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	reopened, err := openCommandFile(tmp)
	_ = tmp.Close()
	if err != nil {
		return nil, err
	}
	return reopened, nil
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
	execMode, allowNetwork, allowGPU, _ := e.Policy()
	hostMode := execMode == "host" && !e.scoped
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
	spillCap := max(limit, defaultSpillCapBytes)
	stdout, stderr := boundedOutput{max: spillCap}, boundedOutput{max: spillCap}
	cmd.Stdin = strings.NewReader(stdin)
	if mergeStderr {
		cmd.Stdout, cmd.Stderr = &stdout, &stdout
	} else {
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
	}
	startErr := cmd.Start()
	ReleaseCommandFiles(cmd)
	if startErr != nil {
		if hostMode {
			return nil, fmt.Errorf("start host execution: %w", startErr)
		}
		return nil, fmt.Errorf("start Bubblewrap execution: %w", startErr)
	}
	pgid := cmd.Process.Pid
	treeMarker := extractTreeMarker(cmd.Env)
	err = cmd.Wait()
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	canceled := errors.Is(runCtx.Err(), context.Canceled)
	if hostMode && (timedOut || canceled || ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay)) {
		_ = reapProcessTree(pgid, treeMarker)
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
		spillOut := e.maskSpillText(out)
		spillErrOut := e.maskSpillText(errOut)
		if path, spillErr := writeSpillFile(spillOut, spillErrOut, stdoutTruncated, stderrTruncated); spillErr == nil {
			spillPath = path
		} else {
			truncated = true
		}
	}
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
		"truncated": truncated, "spill_path": spillPath, "cwd": cwd,
		"read_only": request.ReadOnly && !hostMode,
		"allow_network": hostMode || allowNetwork, "allow_gpu": hostMode || (allowGPU && request.AllowGPU),
		"used_systemd_scope": !hostMode && e.UsesSystemdScope(),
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
