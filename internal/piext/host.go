package piext

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxRPCBody     = 8 << 20
	maxRPCOutput   = 4 << 20
	maxExecOutput  = 1 << 20
	maxLogLines    = 400
	readyPrefix    = "PIEXT_READY "
	tokenHeader    = "X-Piext-Token"
	hostScriptName = "host.cjs"
	shimScriptName = "shim.mjs"
)

type sidecar struct {
	ext        discoveredExtension
	perms      Permissions
	cmd        *exec.Cmd
	client     *http.Client
	baseURL    string
	socketPath string
	token      string
	tools      []ToolSpec
	commands   []CommandSpec
	hooks      []string
	warnings   []HookWarning
	logs       *logRing
	done       chan struct{}
	exitErr    error
	gen        uint64
	mu         sync.Mutex
	closed     bool
}

type readyInfo struct {
	Port     int           `json:"port"`
	Tools    []ToolSpec    `json:"tools"`
	Commands []CommandSpec `json:"commands"`
	Hooks    []string      `json:"hooks"`
	Warnings []hookWarning `json:"warnings"`
}

type hookWarning struct {
	Event   string `json:"event"`
	Tier    int    `json:"tier"`
	Message string `json:"message"`
}

type logRing struct {
	mu    sync.Mutex
	lines []string
	max   int
}

func newLogRing(max int) *logRing {
	return &logRing{max: max}
}

func (l *logRing) add(line string) {
	if line == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > l.max {
		l.lines = l.lines[len(l.lines)-l.max:]
	}
}

func (l *logRing) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (m *Manager) startSidecar(ctx context.Context, ext discoveredExtension, perms Permissions, index int) (*sidecar, error) {
	runtime, err := m.runtimeCommand()
	if err != nil {
		return nil, err
	}
	socketPath := ""
	hostSocket := ""
	rpcURL := m.tcpURL
	rpcSocket := ""
	if m.cfg.ExecutionMode == ExecutionSandbox {
		seq := m.sidecarSeq.Add(1)
		hostSocket = filepath.Join(m.runtimeDir, fmt.Sprintf("host-%d-%d.sock", seq, index))
		socketPath = hostSocket
		rpcSocket = m.unixPath
		rpcURL = ""
	}
	token, err := newSidecarToken()
	if err != nil {
		return nil, err
	}
	s := &sidecar{
		ext:        ext,
		perms:      perms,
		token:      token,
		baseURL:    rpcURL,
		socketPath: socketPath,
		logs:       newLogRing(maxLogLines),
		done:       make(chan struct{}),
	}
	if socketPath != "" {
		s.client = &http.Client{Transport: unixTransport(socketPath), Timeout: 0}
	} else {
		s.client = &http.Client{Timeout: 0}
	}

	command, err := m.sidecarCommand(runtime, ext, token, hostSocket, rpcURL, rpcSocket)
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("attach extension stdout: %w", err)
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("attach extension stderr: %w", err)
	}
	s.cmd = command
	m.bindToken(s.token, ext.Name)
	if err := command.Start(); err != nil {
		m.unbindToken(s.token)
		return nil, fmt.Errorf("start extension host: %w", err)
	}
	go func() {
		err := command.Wait()
		s.mu.Lock()
		s.exitErr = err
		s.mu.Unlock()
		close(s.done)
	}()
	lines := make(chan string, 128)
	go scanLines(stdout, lines, s.logs)
	go scanLines(stderr, nil, s.logs)

	startTimeout := m.cfg.StartTimeout
	if startTimeout <= 0 {
		startTimeout = 10 * time.Second
	}
	timer := time.NewTimer(startTimeout)
	defer timer.Stop()
	var ready readyInfo
	for {
		select {
		case <-ctx.Done():
			s.shutdown()
			m.unbindToken(s.token)
			return nil, ctx.Err()
		case <-timer.C:
			s.shutdown()
			m.unbindToken(s.token)
			return nil, fmt.Errorf("extension host did not become ready in %s: %s", startTimeout, s.logs.String())
		case <-s.done:
			m.unbindToken(s.token)
			return nil, fmt.Errorf("extension host exited before ready: %v: %s", s.getExitErr(), s.logs.String())
		case line, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			if !strings.HasPrefix(line, readyPrefix) {
				continue
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, readyPrefix)), &ready); err != nil {
				s.shutdown()
				m.unbindToken(s.token)
				return nil, fmt.Errorf("invalid extension ready payload: %w", err)
			}
			goto ready
		}
	}

ready:
	s.baseURL = rpcURL
	for i := range ready.Tools {
		ready.Tools[i].Extension = ext.Name
	}
	for i := range ready.Commands {
		ready.Commands[i].Extension = ext.Name
	}
	s.tools = ready.Tools
	s.commands = ready.Commands
	s.hooks = ready.Hooks
	for _, warning := range ready.Warnings {
		s.warnings = append(s.warnings, HookWarning{
			Extension: ext.Name,
			Event:     warning.Event,
			Tier:      warning.Tier,
			Message:   warning.Message,
		})
	}
	if ready.Port > 0 && socketPath == "" {
		s.baseURL = fmt.Sprintf("http://127.0.0.1:%d/rpc", ready.Port)
	}
	if socketPath != "" {
		s.socketPath = hostSocket
		s.baseURL = ""
	}
	return s, nil
}

func newSidecarToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("piext: token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// bindToken maps a per-extension bearer token to its server-side identity.
func (m *Manager) bindToken(token, extName string) {
	m.mu.Lock()
	if m.tokens == nil {
		m.tokens = map[string]string{}
	}
	m.tokens[token] = extName
	m.mu.Unlock()
}

func (m *Manager) unbindToken(token string) {
	m.mu.Lock()
	delete(m.tokens, token)
	m.mu.Unlock()
}

// identityForToken resolves a bearer token to the extension name bound by the
// harness. Client-supplied extension headers are never trusted.
func (m *Manager) identityForToken(token string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	name := ""
	matched := 0
	for candidate, extName := range m.tokens {
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(token)) == 1 {
			name = extName
			matched = 1
		}
	}
	return name, matched == 1
}

// sidecarEnv builds a minimal allowlisted environment so extension sidecars
// never inherit harness API keys or other host secrets.
func (m *Manager) sidecarEnv(ext discoveredExtension, token, hostSocket, rpcURL, rpcSocket string) []string {
	env := make([]string, 0, 6+9)
	for _, key := range []string{"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return append(env,
		"PIEXT_ENTRY="+ext.Path,
		"PIEXT_NAME="+ext.Name,
		"PIEXT_TOKEN="+token,
		"PIEXT_RPC_URL="+rpcURL,
		"PIEXT_RPC_SOCKET="+rpcSocket,
		"PIEXT_HOST_SOCKET="+hostSocket,
		"PIEXT_WORKSPACE="+m.cfg.WorkspaceRoot,
		"PIEXT_RUNTIME_DIR="+m.runtimeDir,
		"PIEXT_PERMISSIONS="+permissionsJSON(m.resolvePermissions(ext)),
	)
}

func (m *Manager) sidecarCommand(runtime string, ext discoveredExtension, token, hostSocket, rpcURL, rpcSocket string) (*exec.Cmd, error) {
	hostPath := filepath.Join(m.runtimeDir, hostScriptName)
	env := m.sidecarEnv(ext, token, hostSocket, rpcURL, rpcSocket)
	if m.cfg.ExecutionMode == ExecutionSandbox {
		args := m.bwrapArgs(m.cfg.WorkspaceRoot, ext.Path, m.runtimeDir, m.resolvePermissions(ext).Network)
		args = append(args, runtime, hostPath)
		cmd := exec.Command(m.bwrapPath, args...)
		cmd.Dir = m.cfg.WorkspaceRoot
		cmd.Env = env
		return cmd, nil
	}
	cmd := exec.Command(runtime, hostPath)
	cmd.Dir = m.cfg.WorkspaceRoot
	cmd.Env = env
	return cmd, nil
}

func permissionsJSON(perms Permissions) string {
	data, _ := json.Marshal(perms)
	return string(data)
}

func scanLines(reader io.Reader, lines chan<- string, logs *logRing) {
	defer func() {
		if lines != nil {
			close(lines)
		}
	}()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if logs != nil {
			logs.add(line)
		}
		if lines != nil {
			select {
			case lines <- line:
			default:
			}
		}
	}
}

func (s *sidecar) call(ctx context.Context, action string, payload map[string]any) (json.RawMessage, []HookWarning, error) {
	body, err := json.Marshal(map[string]any{"action": action, "payload": payload})
	if err != nil {
		return nil, nil, err
	}
	url := s.baseURL
	if s.socketPath != "" {
		url = "http://unix/rpc"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(tokenHeader, s.token)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("extension rpc %s: %w", action, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRPCBody))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("extension rpc %s: status %d: %s", action, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var rpc rpcResponse
	if err := json.Unmarshal(data, &rpc); err != nil {
		return nil, nil, fmt.Errorf("decode extension rpc %s: %w", action, err)
	}
	if !rpc.OK {
		if rpc.Error == "" {
			rpc.Error = "extension rpc failed"
		}
		return nil, rpc.Warnings, errors.New(rpc.Error)
	}
	return rpc.Result, rpc.Warnings, nil
}

func (s *sidecar) callInto(ctx context.Context, action string, payload map[string]any, out any) ([]HookWarning, error) {
	result, warnings, err := s.call(ctx, action, payload)
	if err != nil {
		return warnings, err
	}
	if out != nil && len(result) > 0 && string(result) != "null" {
		if err := json.Unmarshal(result, out); err != nil {
			return warnings, fmt.Errorf("decode %s result: %w", action, err)
		}
	}
	return warnings, nil
}

func (s *sidecar) hasHook(event string) bool {
	for _, hook := range s.hooks {
		if hook == event {
			return true
		}
	}
	return false
}

func (s *sidecar) isDead() bool {
	if s == nil {
		return true
	}
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *sidecar) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *sidecar) getExitErr() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	err := s.exitErr
	s.mu.Unlock()
	return err
}

func isDeadConnErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "eof") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "no such file or directory")
}

func (s *sidecar) shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	if !s.isDead() {
		ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
		_, _, _ = s.call(ctx, "shutdown", nil)
		cancel()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		done := false
		select {
		case <-s.done:
			done = true
		case <-time.After(750 * time.Millisecond):
		}
		if !done {
			_ = s.cmd.Process.Kill()
			select {
			case <-s.done:
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if s.socketPath != "" {
		_ = os.Remove(s.socketPath)
	}
}

func unixTransport(path string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", path)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
}

// handleRPC serves extension -> harness requests. The same handler is exposed on
// loopback in host mode and on a private Unix socket in sandbox mode.
func (m *Manager) handleRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	extName, ok := m.identityForToken(r.Header.Get(tokenHeader))
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	perms, ok := m.permissionsFor(extName)
	if !ok {
		writeRPC(w, false, nil, "unknown extension identity")
		return
	}
	var body struct {
		Action string         `json:"action"`
		Args   map[string]any `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRPCBody)).Decode(&body); err != nil {
		writeRPC(w, false, nil, err.Error())
		return
	}
	ctx := r.Context()
	switch body.Action {
	case "exec":
		result, err := m.runExec(ctx, perms, body.Args)
		if err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		writeRPC(w, true, result, "")
	case "fs_read", "fs_write", "fs_list":
		result, err := m.runFS(ctx, extName, perms, body.Action, body.Args)
		if err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		writeRPC(w, true, result, "")
	case "notify", "log":
		message := stringArg(body.Args, "message", "")
		if message != "" {
			m.logf("[piext:%s] %s", extName, message)
		}
		writeRPC(w, true, map[string]any{"ok": true}, "")
	case "event":
		writeRPC(w, true, map[string]any{"ok": true}, "")
	default:
		writeRPC(w, false, nil, "unknown extension rpc action")
	}
}

func writeRPC(w http.ResponseWriter, ok bool, result any, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     ok,
		"result": result,
		"error":  errMsg,
	})
}

func stringArg(args map[string]any, key, fallback string) string {
	if args == nil {
		return fallback
	}
	if value, ok := args[key].(string); ok {
		return value
	}
	return fallback
}

func intArg(args map[string]any, key string, fallback, lo, hi int) int {
	if args == nil {
		return fallback
	}
	value := fallback
	switch n := args[key].(type) {
	case int:
		value = n
	case int64:
		value = int(n)
	case float64:
		value = int(n)
	}
	if value < lo {
		return lo
	}
	if value > hi {
		return hi
	}
	return value
}

func (m *Manager) runtimeCommand() (string, error) {
	if m.cfg.NodePath != "" {
		return m.cfg.NodePath, nil
	}
	if path, err := exec.LookPath("node"); err == nil {
		return path, nil
	}
	if m.cfg.BunPath != "" {
		return m.cfg.BunPath, nil
	}
	if path, err := exec.LookPath("bun"); err == nil {
		return path, nil
	}
	return "", errors.New("a Node.js or Bun runtime is required for Pi extension hosts")
}

// bwrapArgs confines the sidecar to the workspace and a read-only root. The
// runtime directory is writable so authenticated RPC sockets remain usable.
func (m *Manager) bwrapArgs(workspace, entryPath, runtimeDir string, network bool) []string {
	root := m.cfg.WorkspaceRoot
	if root == "" {
		root = workspace
	}
	return m.bwrapArgsForCWD(root, workspace, entryPath, runtimeDir, network)
}

func (m *Manager) bwrapArgsForCWD(workspaceRoot, chdir, entryPath, runtimeDir string, network bool) []string {
	if workspaceRoot == "" {
		workspaceRoot = chdir
	}
	if chdir == "" {
		chdir = workspaceRoot
	}
	args := []string{
		"--die-with-parent",
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
	}
	if !network {
		args = append(args, "--unshare-net")
	}
	args = append(args,
		"--ro-bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
	)
	// A private /tmp avoids leaking host scratch files, but must not mask a
	// workspace or runtime directory that already lives under /tmp.
	if !withinRoot("/tmp", workspaceRoot) && !withinRoot("/tmp", chdir) && (runtimeDir == "" || !withinRoot("/tmp", runtimeDir)) {
		args = append(args, "--tmpfs", "/tmp")
	}
	// Bind after the /tmp tmpfs so a workspace or runtime directory living
	// under /tmp is not hidden by a later mount.
	args = append(args, "--bind", workspaceRoot, workspaceRoot)
	if chdir != workspaceRoot && !withinRoot(workspaceRoot, chdir) {
		args = append(args, "--bind", chdir, chdir)
	}
	if runtimeDir != "" {
		args = append(args, "--bind", runtimeDir, runtimeDir)
	}
	// Mask harness state and Git metadata relative to workspaceRoot (and chdir
	// if distinct) after the workspace bind so untrusted extension code cannot
	// read credentials or manipulate history even when cwd is a subdirectory.
	maskRoots := []string{workspaceRoot}
	if chdir != workspaceRoot {
		maskRoots = append(maskRoots, chdir)
	}
	for _, mr := range maskRoots {
		for _, hidden := range []string{".harness", ".git"} {
			masked := filepath.Join(mr, hidden)
			if _, err := os.Stat(masked); err == nil {
				args = append(args, "--tmpfs", masked)
			}
		}
	}
	args = append(args,
		"--chdir", chdir,
		"--",
	)
	return args
}

// execSandboxEnv returns a minimal allowlisted environment for sandboxed
// extension exec calls so host secrets in os.Environ() are never leaked.
func execSandboxEnv() []string {
	allow := []string{"PATH", "HOME", "TERM", "LANG", "LC_ALL", "TZ", "TMPDIR"}
	env := make([]string, 0, len(allow))
	hasPath := false
	for _, key := range allow {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
			if key == "PATH" {
				hasPath = true
			}
		}
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	return env
}

func (m *Manager) runExec(ctx context.Context, perms Permissions, args map[string]any) (any, error) {
	if !perms.Exec {
		return nil, errors.New("extension lacks exec permission")
	}
	cwd := stringArg(args, "cwd", ".")
	resolved, err := m.resolvePath("", cwd, false)
	if err != nil {
		return nil, err
	}
	timeout := intArg(args, "timeout_sec", 30, 1, 300)
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	argv, err := execArgv(args)
	if err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	if m.cfg.ExecutionMode == ExecutionSandbox {
		if m.bwrapPath == "" {
			return nil, errors.New("Bubblewrap is required for sandboxed extension exec")
		}
		sandboxEnv := execSandboxEnv()
		wrapped := m.bwrapArgsForCWD(m.cfg.WorkspaceRoot, resolved, "", "", perms.Network)
		// Strip trailing "--" to inject --clearenv and explicit allowlisted --setenv flags.
		if len(wrapped) > 0 && wrapped[len(wrapped)-1] == "--" {
			wrapped = wrapped[:len(wrapped)-1]
		}
		wrapped = append(wrapped, "--clearenv")
		for _, kv := range sandboxEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				wrapped = append(wrapped, "--setenv", k, v)
			}
		}
		wrapped = append(wrapped, "--")
		wrapped = append(wrapped, argv...)
		cmd = exec.CommandContext(runCtx, m.bwrapPath, wrapped...)
		cmd.Env = sandboxEnv
	} else {
		cmd = exec.CommandContext(runCtx, argv[0], argv[1:]...)
		cmd.Env = os.Environ()
	}
	cmd.Dir = resolved
	cmd.Stdin = strings.NewReader(stringArg(args, "stdin", ""))
	var stdout, stderr strings.Builder
	cmd.Stdout = &limitedWriter{builder: &stdout, limit: maxExecOutput}
	cmd.Stderr = &limitedWriter{builder: &stderr, limit: maxExecOutput}
	runErr := cmd.Run()
	code := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code = exitErr.ExitCode()
		} else if runCtx.Err() != nil {
			return nil, runCtx.Err()
		} else {
			return nil, runErr
		}
	}
	return map[string]any{
		"code":   code,
		"stdout": stdout.String(),
		"stderr": stderr.String(),
	}, nil
}

func execArgv(args map[string]any) ([]string, error) {
	switch command := args["command"].(type) {
	case string:
		command = strings.TrimSpace(command)
		if command == "" {
			return nil, errors.New("exec command is required")
		}
		extra := stringSliceArg(args, "args")
		if len(extra) == 0 {
			return []string{"/bin/sh", "-c", command}, nil
		}
		return append([]string{command}, extra...), nil
	case []any:
		argv := make([]string, 0, len(command))
		for _, item := range command {
			value, ok := item.(string)
			if !ok {
				return nil, errors.New("exec command array must contain strings")
			}
			argv = append(argv, value)
		}
		if len(argv) == 0 {
			return nil, errors.New("exec command is required")
		}
		return append(argv, stringSliceArg(args, "args")...), nil
	case []string:
		if len(command) == 0 {
			return nil, errors.New("exec command is required")
		}
		return append(command, stringSliceArg(args, "args")...), nil
	default:
		return nil, errors.New("exec command must be a string or string array")
	}
}

func stringSliceArg(args map[string]any, key string) []string {
	switch value := args[key].(type) {
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

type limitedWriter struct {
	builder *strings.Builder
	limit   int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.builder.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = w.builder.Write(p[:remaining])
		} else {
			_, _ = w.builder.Write(p)
		}
	}
	return len(p), nil
}

func (m *Manager) runFS(ctx context.Context, extName string, perms Permissions, action string, args map[string]any) (any, error) {
	if !perms.FS {
		return nil, errors.New("extension lacks fs permission")
	}
	_ = ctx
	path := stringArg(args, "path", "")
	switch action {
	case "fs_read":
		resolved, err := m.resolvePath(extName, path, false)
		if err != nil {
			return nil, err
		}
		// Open without following a final symlink and stat the same descriptor
		// so a path swap between check and read cannot escape the workspace.
		file, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("fs_read requires a regular file")
		}
		if info.Size() > maxRPCBody {
			return nil, errors.New("file exceeds fs_read limit")
		}
		data, err := io.ReadAll(io.LimitReader(file, maxRPCBody+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxRPCBody {
			return nil, errors.New("file exceeds fs_read limit")
		}
		return map[string]any{"path": resolved, "content": string(data), "size": len(data)}, nil
	case "fs_write":
		resolved, err := m.resolvePath(extName, path, true)
		if err != nil {
			return nil, err
		}
		content := stringArg(args, "content", "")
		if len(content) > maxRPCBody {
			return nil, errors.New("content exceeds fs_write limit")
		}
		if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
			return nil, err
		}
		file, err := openWriteNoFollow(resolved)
		if err != nil {
			return nil, err
		}
		if _, err := file.WriteString(content); err != nil {
			_ = file.Close()
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		return map[string]any{"path": resolved, "size": len(content)}, nil
	case "fs_list":
		resolved, err := m.resolvePath(extName, path, false)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(resolved)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			items = append(items, map[string]any{
				"name": entry.Name(),
				"dir":  entry.IsDir(),
				"size": entrySize(entry),
				"path": filepath.Join(resolved, entry.Name()),
			})
		}
		return map[string]any{"path": resolved, "entries": items}, nil
	default:
		return nil, errors.New("unknown fs action")
	}
}

// openWriteNoFollow rejects a symlink at the final path component and opens the
// file itself with O_NOFOLLOW so a workspace symlink can never redirect a write
// outside the permitted roots.
func openWriteNoFollow(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("refusing to write through symlink")
		}
		if info.IsDir() {
			return nil, errors.New("fs_write target is a directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644)
}

func entrySize(entry os.DirEntry) int64 {
	info, err := entry.Info()
	if err != nil {
		return 0
	}
	return info.Size()
}

// resolvePath confines extension filesystem access to the workspace and the
// extension's own directory. Relative paths resolve against the workspace.
func (m *Manager) resolvePath(extName, raw string, forWrite bool) (string, error) {
	if strings.TrimSpace(raw) == "" {
		raw = "."
	}
	path := raw
	if !filepath.IsAbs(path) {
		path = filepath.Join(m.cfg.WorkspaceRoot, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if forWrite {
		ancestor := filepath.Dir(absolute)
		var resolvedAncestor string
		for {
			resolved, err := filepath.EvalSymlinks(ancestor)
			if err == nil {
				resolvedAncestor = resolved
				break
			}
			parent := filepath.Dir(ancestor)
			if parent == ancestor {
				return "", fmt.Errorf("cannot resolve path: %s", raw)
			}
			ancestor = parent
		}
		// Preserve the full unresolved tail when re-anchoring onto the deepest existing ancestor.
		rel, err := filepath.Rel(ancestor, absolute)
		if err != nil {
			return "", err
		}
		absolute = filepath.Join(resolvedAncestor, rel)
	} else {
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = resolved
		}
		if resolved, err := filepath.EvalSymlinks(filepath.Dir(absolute)); err == nil {
			absolute = filepath.Join(resolved, filepath.Base(absolute))
		}
	}
	roots := []string{m.cfg.WorkspaceRoot}
	if extName != "" {
		m.mu.RLock()
		s, ok := m.sides[extName]
		m.mu.RUnlock()
		if ok {
			roots = append(roots, filepath.Dir(s.ext.Path))
		}
	}
	for _, root := range roots {
		if withinRoot(root, absolute) {
			rel, err := filepath.Rel(m.cfg.WorkspaceRoot, absolute)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return absolute, nil
			}
			if protectedWorkspacePath(rel) {
				return "", errors.New("path is inside a protected harness directory")
			}
			return absolute, nil
		}
	}
	return "", fmt.Errorf("path escapes permitted roots: %s", raw)
}

func protectedWorkspacePath(rel string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if part == ".harness" || part == ".git" {
			return true
		}
	}
	return false
}
