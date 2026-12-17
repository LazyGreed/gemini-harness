//go:build linux

package pty

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"golang.org/x/sys/unix"
)

const (
	defaultMaxSessions = 8
	// MaxExitedSessions is the maximum number of exited PTY sessions retained for inspection.
	MaxExitedSessions = 16
	defaultBufBytes   = 256 << 10
	defaultReadBytes  = 16 << 10
	maxReadBytes      = 64 << 10
)

var ansiPattern = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

// SessionInfo summarizes a PTY session for MCP responses and the dashboard.
type SessionInfo struct {
	ID          string    `json:"session_id"`
	Name        string    `json:"name,omitempty"`
	Command     string    `json:"command"`
	CWD         string    `json:"cwd"`
	PID         int       `json:"pid"`
	Cols        int       `json:"cols"`
	Rows        int       `json:"rows"`
	Running     bool      `json:"running"`
	ExitCode    *int      `json:"exit_code,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	OutputBytes int64     `json:"output_bytes"`
}

type session struct {
	id        string
	name      string
	command   string
	cwd       string
	cmd       *exec.Cmd
	master    *os.File
	cols      int
	rows      int
	createdAt time.Time

	mu           sync.Mutex
	buf          []byte
	dropped      int64
	total        int64
	running      bool
	exitCode     *int
	exitedAt     time.Time
	closed       bool
	masterClosed bool
	killTimer    *time.Timer
	readDone     chan struct{}
	notify       chan struct{}
}

// Manager manages interactive Linux PTY sessions confined to a workspace root (or host paths in host mode).
type Manager struct {
	root        string
	maxSessions int
	hostMode    func() bool
	mu          sync.Mutex
	sessions    map[string]*session
	closed      bool
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (m *Manager) SetHostMode(fn func() bool) {
	m.mu.Lock()
	m.hostMode = fn
	m.mu.Unlock()
}

// New creates a PTY manager rooted at workspaceRoot.
func New(workspaceRoot string) (*Manager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return &Manager{
		root:        abs,
		maxSessions: defaultMaxSessions,
		sessions:    make(map[string]*session),
	}, nil
}

// Call dispatches pty_session tool actions.
func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "pty_session" {
		return nil, fmt.Errorf("unknown pty tool %q", name)
	}
	action := argutil.Str(args, "action", "list")
	switch action {
	case "open":
		return m.open(ctx, args)
	case "attach":
		return m.attachSession(argutil.Str(args, "session_id", ""))
	case "write":
		return m.write(args)
	case "exec":
		return m.exec(ctx, args)
	case "read":
		return m.read(ctx, args)
	case "resize":
		return m.resize(args)
	case "list":
		return map[string]any{"ok": true, "sessions": m.Snapshot()}, nil
	case "close":
		return m.closeSession(argutil.Str(args, "session_id", ""))
	default:
		return nil, fmt.Errorf("unsupported pty_session action %q", action)
	}
}

// Snapshot returns sorted metadata for all active and recently exited sessions.
func (m *Manager) Snapshot() []SessionInfo {
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	out := make([]SessionInfo, 0, len(list))
	for _, s := range list {
		out = append(out, s.info())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// ReadTail returns the latest output slice for dashboard viewing without advancing any external cursor.
func (m *Manager) ReadTail(id string, maxBytes int, stripANSI bool) (string, SessionInfo, error) {
	s, err := m.get(id)
	if err != nil {
		return "", SessionInfo{}, err
	}
	if maxBytes <= 0 || maxBytes > maxReadBytes {
		maxBytes = defaultReadBytes
	}
	s.mu.Lock()
	data := append([]byte(nil), s.buf...)
	s.mu.Unlock()
	if len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	text := string(data)
	if stripANSI {
		text = ansiPattern.ReplaceAllString(text, "")
	}
	return text, s.info(), nil
}

// Stop terminates all running PTY sessions (used by emergency stop).
func (m *Manager) Stop() {
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		s.terminate()
	}
}

// Close terminates all PTY sessions and prevents new ones from opening.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.sessions = make(map[string]*session)
	m.mu.Unlock()
	for _, s := range list {
		s.terminate()
	}
	return nil
}

func (m *Manager) isHostMode() bool {
	m.mu.Lock()
	fn := m.hostMode
	m.mu.Unlock()
	return fn != nil && fn()
}

// ResolveCWD resolves a working directory relative to the workspace (or host in host mode),
// ensuring it is an existing directory and does not enter protected .harness/.git/.wt paths.
func (m *Manager) ResolveCWD(raw string) (string, string, error) {
	isHost := m.isHostMode()
	resolved, err := hostpath.Resolve(m.root, raw, isHost)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", "", errors.New("cwd must be an existing directory")
	}
	if isHost {
		return resolved, resolved, nil
	}
	rel, err := filepath.Rel(m.root, resolved)
	if err != nil || rel == "" {
		rel = "."
	}
	return resolved, rel, nil
}

func (m *Manager) open(ctx context.Context, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !m.isHostMode() {
		return nil, errors.New(`pty_session executes an unsandboxed host PTY and requires execution_mode = "host" (RFC-0008)`)
	}
	// Reattaching is idempotent: a client that lost its response after a tunnel
	// drop can open with the saved session_id and receive the live session.
	if id := strings.TrimSpace(argutil.Str(args, "session_id", "")); id != "" {
		return m.attachSession(id)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("pty manager is closed")
	}
	runningCount := 0
	for _, s := range m.sessions {
		if s.isRunning() {
			runningCount++
		}
	}
	if runningCount >= m.maxSessions {
		m.mu.Unlock()
		return nil, fmt.Errorf("maximum active PTY sessions (%d) reached; close an existing session first", m.maxSessions)
	}
	m.mu.Unlock()

	command := strings.TrimSpace(argutil.Str(args, "command", ""))
	if command == "" {
		command = "/bin/bash"
		if _, err := os.Stat(command); err != nil {
			command = "/bin/sh"
		}
	}
	cwdFull, cwdRel, err := m.ResolveCWD(argutil.Str(args, "cwd", "."))
	if err != nil {
		return nil, err
	}
	cols := argutil.Int(args, "cols", 120, 20, 400)
	rows := argutil.Int(args, "rows", 36, 5, 200)
	name := strings.TrimSpace(argutil.Str(args, "name", ""))
	customEnv, err := parsePTYEnvArg(args["env"])
	if err != nil {
		return nil, err
	}

	master, slave, err := openPTY(cols, rows)
	if err != nil {
		return nil, fmt.Errorf("allocate pty: %w", err)
	}

	var cmd *exec.Cmd
	if strings.ContainsAny(command, " \t\n;|&><$`\"'") {
		cmd = exec.Command("/bin/bash", "-c", command)
	} else {
		cmd = exec.Command(command)
	}
	cmd.Dir = cwdFull
	env := defaultPTYEnv(os.Environ())
	env = append(env, "TERM=xterm-256color", fmt.Sprintf("COLUMNS=%d", cols), fmt.Sprintf("LINES=%d", rows))
	if len(customEnv) > 0 {
		env = mergePTYEnv(env, customEnv)
	}
	cmd.Env = env
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:    true,
		Setctty:   true,
		Ctty:      0,
		Pdeathsig: syscall.SIGKILL,
	}

	if err := cmd.Start(); err != nil {
		slave.Close()
		master.Close()
		return nil, fmt.Errorf("start pty process: %w", err)
	}
	slave.Close()
	if err := ctx.Err(); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = master.Close()
		_ = cmd.Wait()
		return nil, err
	}

	id := newID()
	s := &session{
		id:        id,
		name:      name,
		command:   command,
		cwd:       cwdRel,
		cmd:       cmd,
		master:    master,
		cols:      cols,
		rows:      rows,
		createdAt: time.Now().UTC(),
		running:   true,
		readDone:  make(chan struct{}),
		notify:    make(chan struct{}),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = master.Close()
		_ = cmd.Wait()
		return nil, errors.New("pty manager is closed")
	}
	runningCount = 0
	for _, existing := range m.sessions {
		if existing.isRunning() {
			runningCount++
		}
	}
	if runningCount >= m.maxSessions {
		m.mu.Unlock()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = master.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("maximum active PTY sessions (%d) reached; close an existing session first", m.maxSessions)
	}
	m.sessions[id] = s
	m.mu.Unlock()

	go s.readLoop()
	go s.waitLoop(m.PruneExited)

	return map[string]any{"ok": true, "session": s.info()}, nil
}

func (m *Manager) write(args map[string]any) (any, error) {
	s, err := m.get(argutil.Str(args, "session_id", ""))
	if err != nil {
		return nil, err
	}
	if sig := strings.ToUpper(strings.TrimSpace(argutil.Str(args, "signal", ""))); sig != "" {
		if err := s.sendSignal(sig); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "session_id": s.id, "signal": sig, "running": s.isRunning()}, nil
	}
	input := argutil.Str(args, "input", "")
	if argutil.Bool(args, "append_newline", false) {
		input += "\n"
	}
	if input == "" {
		return nil, errors.New("input or signal is required")
	}
	n, err := s.writeInput([]byte(input))
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "session_id": s.id, "bytes_written": n, "running": s.isRunning()}, nil
}

func (m *Manager) exec(ctx context.Context, args map[string]any) (any, error) {
	s, err := m.get(argutil.Str(args, "session_id", ""))
	if err != nil {
		return nil, err
	}
	data := argutil.Str(args, "data", "")
	if data == "" {
		data = argutil.Str(args, "command", "")
	}
	if data == "" {
		data = argutil.Str(args, "input", "")
	}
	if data == "" {
		return nil, errors.New("data or command is required")
	}
	if !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	maxBytes := argutil.Int(args, "max_bytes", defaultReadBytes, 256, maxReadBytes)
	stripANSI := argutil.Bool(args, "strip_ansi", true)
	waitMS := argutil.Int(args, "wait_ms", 500, 0, 10000)
	settleMS := argutil.Int(args, "settle_ms", 150, 0, 2000)
	expectRaw := strings.TrimSpace(argutil.Str(args, "expect_regex", ""))
	var expectRe *regexp.Regexp
	if expectRaw != "" {
		var rErr error
		expectRe, rErr = regexp.Compile(expectRaw)
		if rErr != nil {
			return nil, fmt.Errorf("invalid expect_regex: %w", rErr)
		}
	}

	s.mu.Lock()
	cursor := s.total
	s.mu.Unlock()

	n, err := s.writeInput([]byte(data))
	if err != nil {
		return nil, err
	}

	if expectRe != nil {
		s.waitForPattern(ctx, cursor, expectRe, stripANSI, time.Duration(waitMS)*time.Millisecond)
	} else if settleMS > 0 {
		s.waitForSettle(ctx, cursor, time.Duration(waitMS)*time.Millisecond, time.Duration(settleMS)*time.Millisecond)
	} else if waitMS > 0 {
		s.waitForData(ctx, cursor, time.Duration(waitMS)*time.Millisecond)
	}

	chunk, nextCursor, dropped, info := s.readFrom(cursor, maxBytes)
	text := string(chunk)
	if stripANSI {
		text = ansiPattern.ReplaceAllString(text, "")
	}
	matched := expectRe == nil || expectRe.MatchString(text)
	return map[string]any{
		"ok":            true,
		"session_id":    s.id,
		"bytes_written": n,
		"output":        text,
		"cursor":        cursor,
		"next_cursor":   nextCursor,
		"dropped":       dropped,
		"matched":       matched,
		"running":       info.Running,
		"exit_code":     info.ExitCode,
	}, nil
}

func defaultPTYEnv(base []string) []string {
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
	out = appendPTYEnvDirs(out, "PATH", pathCandidates)
	out = appendPTYEnvDirs(out, "LD_LIBRARY_PATH", ldCandidates)
	return out
}

func appendPTYEnvDirs(env []string, key string, candidates []string) []string {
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

func parsePTYEnvArg(raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	out := make(map[string]string)
	switch typed := raw.(type) {
	case map[string]string:
		for k, v := range typed {
			if err := validatePTYEnvKV(k, v); err != nil {
				return nil, err
			}
			out[k] = v
		}
	case map[string]any:
		for k, v := range typed {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("env[%q] must be a string", k)
			}
			if err := validatePTYEnvKV(k, s); err != nil {
				return nil, err
			}
			out[k] = s
		}
	default:
		return nil, errors.New("env must be an object mapping string keys to string values")
	}
	return out, nil
}

func validatePTYEnvKV(k, v string) error {
	if k == "" || strings.ContainsAny(k, "=\x00") {
		return fmt.Errorf("invalid env key %q", k)
	}
	if strings.ContainsRune(v, 0) {
		return fmt.Errorf("invalid env value for %q", k)
	}
	return nil
}

func mergePTYEnv(base []string, overrides map[string]string) []string {
	out := append([]string(nil), base...)
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entry := k + "=" + overrides[k]
		prefix := k + "="
		replaced := false
		for i, existing := range out {
			if strings.HasPrefix(existing, prefix) {
				out[i] = entry
				replaced = true
			}
		}
		if !replaced {
			out = append(out, entry)
		}
	}
	return out
}

func (m *Manager) read(ctx context.Context, args map[string]any) (any, error) {
	s, err := m.get(argutil.Str(args, "session_id", ""))
	if err != nil {
		return nil, err
	}
	cursor := int64(argutil.Int(args, "cursor", 0, 0, 1<<30))
	maxBytes := argutil.Int(args, "max_bytes", defaultReadBytes, 256, maxReadBytes)
	stripANSI := argutil.Bool(args, "strip_ansi", true)
	waitMS := argutil.Int(args, "wait_ms", 200, 0, 10000)
	settleMS := argutil.Int(args, "settle_ms", 0, 0, 2000)
	expectRaw := strings.TrimSpace(argutil.Str(args, "expect_regex", ""))
	var expectRe *regexp.Regexp
	if expectRaw != "" {
		var rErr error
		expectRe, rErr = regexp.Compile(expectRaw)
		if rErr != nil {
			return nil, fmt.Errorf("invalid expect_regex: %w", rErr)
		}
	}

	if expectRe != nil {
		s.waitForPattern(ctx, cursor, expectRe, stripANSI, time.Duration(waitMS)*time.Millisecond)
	} else if settleMS > 0 {
		s.waitForSettle(ctx, cursor, time.Duration(waitMS)*time.Millisecond, time.Duration(settleMS)*time.Millisecond)
	} else if waitMS > 0 {
		s.waitForData(ctx, cursor, time.Duration(waitMS)*time.Millisecond)
	}
	chunk, nextCursor, dropped, info := s.readFrom(cursor, maxBytes)
	text := string(chunk)
	if stripANSI {
		text = ansiPattern.ReplaceAllString(text, "")
	}
	matched := expectRe == nil || expectRe.MatchString(text)
	return map[string]any{
		"ok":          true,
		"session_id":  s.id,
		"output":      text,
		"cursor":      cursor,
		"next_cursor": nextCursor,
		"dropped":     dropped,
		"matched":     matched,
		"running":     info.Running,
		"exit_code":   info.ExitCode,
	}, nil
}

func (m *Manager) resize(args map[string]any) (any, error) {
	s, err := m.get(argutil.Str(args, "session_id", ""))
	if err != nil {
		return nil, err
	}
	cols := argutil.Int(args, "cols", 120, 20, 400)
	rows := argutil.Int(args, "rows", 36, 5, 200)
	if err := s.resize(cols, rows); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "session_id": s.id, "cols": cols, "rows": rows}, nil
}

func (m *Manager) attachSession(id string) (any, error) {
	s, err := m.get(id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "session": s.info(), "reattached": true}, nil
}

func (m *Manager) closeSession(id string) (any, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("session_id is required")
	}
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown pty session %q", id)
	}
	s.terminate()
	return map[string]any{"ok": true, "session_id": id, "closed": true}, nil
}

func (m *Manager) get(id string) (*session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("session_id is required")
	}
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown pty session %q", id)
	}
	return s, nil
}

// PruneExited evicts oldest exited sessions beyond MaxExitedSessions.
func (m *Manager) PruneExited() {
	m.mu.Lock()
	defer m.mu.Unlock()
	var exited []*session
	for _, s := range m.sessions {
		if !s.isRunning() {
			exited = append(exited, s)
		}
	}
	if len(exited) <= MaxExitedSessions {
		return
	}
	sort.Slice(exited, func(i, j int) bool {
		ei, ej := exited[i].exitTime(), exited[j].exitTime()
		if !ei.Equal(ej) {
			return ei.Before(ej)
		}
		if !exited[i].createdAt.Equal(exited[j].createdAt) {
			return exited[i].createdAt.Before(exited[j].createdAt)
		}
		return exited[i].id < exited[j].id
	})
	excess := len(exited) - MaxExitedSessions
	for i := 0; i < excess; i++ {
		delete(m.sessions, exited[i].id)
	}
}

func (s *session) readLoop() {
	defer close(s.readDone)
	tmp := make([]byte, 4096)
	for {
		n, err := s.master.Read(tmp)
		if n > 0 {
			s.appendOutput(tmp[:n])
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, syscall.EIO) {
				s.appendOutput([]byte(fmt.Sprintf("\n[pty read error: %v]\n", err)))
			}
			return
		}
	}
}

func (s *session) waitLoop(onExit func()) {
	err := s.cmd.Wait()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	s.mu.Lock()
	if s.killTimer != nil {
		s.killTimer.Stop()
		s.killTimer = nil
	}
	s.running = false
	s.exitCode = &code
	s.exitedAt = time.Now().UTC()
	ch := s.notify
	s.notify = make(chan struct{})
	s.mu.Unlock()
	close(ch)
	if s.readDone != nil {
		select {
		case <-s.readDone:
		case <-time.After(100 * time.Millisecond):
		}
	}
	s.closeMaster()
	if onExit != nil {
		onExit()
	}
}

func (s *session) appendOutput(data []byte) {
	s.mu.Lock()
	s.buf = append(s.buf, data...)
	s.total += int64(len(data))
	if len(s.buf) > defaultBufBytes {
		excess := len(s.buf) - defaultBufBytes
		s.buf = append([]byte(nil), s.buf[excess:]...)
		s.dropped += int64(excess)
	}
	ch := s.notify
	s.notify = make(chan struct{})
	s.mu.Unlock()
	close(ch)
}

func (s *session) waitForData(ctx context.Context, cursor int64, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		hasNew := s.total > cursor || !s.running
		ch := s.notify
		s.mu.Unlock()
		if hasNew {
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *session) waitForPattern(ctx context.Context, cursor int64, re *regexp.Regexp, stripANSI bool, timeout time.Duration) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		ch := s.notify
		s.mu.Unlock()
		chunk, _, _, info := s.readFrom(cursor, maxReadBytes)
		text := string(chunk)
		if stripANSI {
			text = ansiPattern.ReplaceAllString(text, "")
		}
		if re.MatchString(text) || !info.Running {
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *session) waitForSettle(ctx context.Context, cursor int64, maxWait, settle time.Duration) {
	if maxWait <= 0 {
		maxWait = 2 * time.Second
	}
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	lastTotal := cursor
	var quiet *time.Timer
	var quietC <-chan time.Time
	defer func() {
		if quiet != nil {
			quiet.Stop()
		}
	}()
	for {
		s.mu.Lock()
		total := s.total
		running := s.running
		ch := s.notify
		s.mu.Unlock()
		if !running {
			return
		}
		if total > lastTotal {
			lastTotal = total
			if quiet == nil {
				quiet = time.NewTimer(settle)
				quietC = quiet.C
			} else {
				if !quiet.Stop() {
					select {
					case <-quiet.C:
					default:
					}
				}
				quiet.Reset(settle)
			}
		}
		select {
		case <-ch:
		case <-quietC:
			return
		case <-deadline.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *session) readFrom(cursor int64, maxBytes int) ([]byte, int64, bool, SessionInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := false
	start := cursor
	if start < s.dropped {
		start = s.dropped
		dropped = true
	}
	if start >= s.total {
		return nil, s.total, dropped, s.infoLocked()
	}
	offset := int(start - s.dropped)
	if offset < 0 || offset > len(s.buf) {
		return nil, s.total, dropped, s.infoLocked()
	}
	avail := s.buf[offset:]
	if len(avail) > maxBytes {
		avail = avail[:maxBytes]
	}
	out := append([]byte(nil), avail...)
	next := start + int64(len(out))
	return out, next, dropped, s.infoLocked()
}

func (s *session) closeMaster() {
	s.mu.Lock()
	master := s.master
	if master == nil || s.masterClosed {
		s.mu.Unlock()
		return
	}
	s.masterClosed = true
	s.mu.Unlock()
	_ = master.Close()
}

func (s *session) writeMaster(data []byte) (int, error) {
	s.mu.Lock()
	if s.closed || !s.running || s.master == nil || s.masterClosed {
		s.mu.Unlock()
		return 0, errors.New("pty session is not running")
	}
	raw, err := s.master.SyscallConn()
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	written := 0
	var writeErr error
	ctrlErr := raw.Write(func(fd uintptr) bool {
		for written < len(data) {
			n, err := unix.Write(int(fd), data[written:])
			if n > 0 {
				written += n
			}
			if err != nil {
				if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
					return false
				}
				writeErr = err
				return true
			}
		}
		return true
	})
	if ctrlErr != nil && writeErr == nil {
		return written, ctrlErr
	}
	return written, writeErr
}

func (s *session) writeInput(data []byte) (int, error) {
	return s.writeMaster(data)
}

func (s *session) sendSignal(sig string) error {
	switch sig {
	case "SIGINT", "INT", "CTRL-C":
		_, err := s.writeMaster([]byte{0x03})
		return err
	case "EOF", "CTRL-D":
		_, err := s.writeMaster([]byte{0x04})
		return err
	case "SIGTERM", "TERM",
		"SIGKILL", "KILL",
		"SIGTSTP", "TSTP", "CTRL-Z",
		"SIGQUIT", "QUIT",
		"SIGHUP", "HUP",
		"SIGUSR1", "USR1",
		"SIGUSR2", "USR2":
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || !s.running || s.cmd == nil || s.cmd.Process == nil || s.cmd.Process.Pid <= 0 {
			return errors.New("pty session is not running")
		}
		var target syscall.Signal
		switch sig {
		case "SIGTERM", "TERM":
			target = syscall.SIGTERM
		case "SIGKILL", "KILL":
			target = syscall.SIGKILL
		case "SIGTSTP", "TSTP", "CTRL-Z":
			target = syscall.SIGTSTP
		case "SIGQUIT", "QUIT":
			target = syscall.SIGQUIT
		case "SIGHUP", "HUP":
			target = syscall.SIGHUP
		case "SIGUSR1", "USR1":
			target = syscall.SIGUSR1
		case "SIGUSR2", "USR2":
			target = syscall.SIGUSR2
		}
		return syscall.Kill(-s.cmd.Process.Pid, target)
	default:
		return fmt.Errorf("unsupported signal %q (use SIGINT, SIGTERM, SIGKILL, SIGTSTP, SIGQUIT, SIGHUP, SIGUSR1, SIGUSR2, EOF)", sig)
	}
}

func (s *session) resize(cols, rows int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.running || s.master == nil || s.masterClosed {
		return errors.New("pty session is closed")
	}
	raw, err := s.master.SyscallConn()
	if err != nil {
		return err
	}
	ws := &unix.Winsize{Col: uint16(cols), Row: uint16(rows)}
	var ioctlErr error
	if err := raw.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	}); err != nil {
		return err
	}
	if ioctlErr != nil {
		return ioctlErr
	}
	s.cols, s.rows = cols, rows
	return nil
}

func (s *session) terminate() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	running := s.running
	pid := 0
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	if running && pid > 0 {
		s.killTimer = time.AfterFunc(300*time.Millisecond, func() {
			s.mu.Lock()
			stillRunning := s.running
			s.mu.Unlock()
			if stillRunning {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		})
	}
	s.mu.Unlock()
	if running && pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
	s.closeMaster()
}

func (s *session) exitTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitedAt
}

func (s *session) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *session) info() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *session) infoLocked() SessionInfo {
	pid := 0
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	var code *int
	if s.exitCode != nil {
		v := *s.exitCode
		code = &v
	}
	return SessionInfo{
		ID:          s.id,
		Name:        s.name,
		Command:     s.command,
		CWD:         s.cwd,
		PID:         pid,
		Cols:        s.cols,
		Rows:        s.rows,
		Running:     s.running,
		ExitCode:    code,
		CreatedAt:   s.createdAt,
		OutputBytes: s.total,
	}
}

func openPTY(cols, rows int) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	unlock := int32(0)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), uintptr(unix.TIOCSPTLCK), uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		master.Close()
		return nil, nil, errno
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), uintptr(unix.TIOCGPTN), uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		master.Close()
		return nil, nil, errno
	}
	ws := &unix.Winsize{Col: uint16(cols), Row: uint16(rows)}
	_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws)

	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "pty_" + hex.EncodeToString(b[:])
}
