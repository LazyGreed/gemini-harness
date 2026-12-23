// Package desktop manages the isolated graphical desktop and its curated Cua tools.
package desktop

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const (
	controlName = "go-desktop-ctl.sock"
	controlKey  = "desktop-control.key"
)

var (
	displayPattern = regexp.MustCompile(`^:[0-9]{1,5}$`)
	socketPattern  = regexp.MustCompile(`^[a-zA-Z0-9._-]+\.sock$`)
	errStopped     = errors.New("isolated desktop is stopped")
)

type Config struct {
	Root, Display, Resolution, ImageMode, SocketPath string
	JPEGQuality, MaxImageWidth                       int
}

type Manager struct {
	cfg            Config
	private        string
	session        string
	gate           chan struct{}
	closed         bool
	child          *desktopProcess
	cdpPortMu      sync.Mutex
	blockedCDPPort uint16
}

func (m *Manager) syncBlockedCDPPort(port uint16) {
	m.cdpPortMu.Lock()
	defer m.cdpPortMu.Unlock()
	if port == 0 {
		if m.blockedCDPPort != 0 {
			netguard.UnregisterBlockedLoopbackPort(m.blockedCDPPort)
			m.blockedCDPPort = 0
		}
		return
	}
	if m.blockedCDPPort != 0 && m.blockedCDPPort != port {
		netguard.UnregisterBlockedLoopbackPort(m.blockedCDPPort)
	}
	netguard.RegisterBlockedLoopbackPort(port)
	m.blockedCDPPort = port
}

func (m *Manager) clearBlockedCDPPort() {
	m.syncBlockedCDPPort(0)
}

func extractCDPPort(v any) uint16 {
	switch n := v.(type) {
	case float64:
		if n > 0 && n <= 65535 && n == float64(uint16(n)) {
			return uint16(n)
		}
	case int:
		if n > 0 && n <= 65535 {
			return uint16(n)
		}
	case int64:
		if n > 0 && n <= 65535 {
			return uint16(n)
		}
	case uint16:
		return n
	case json.Number:
		if parsed, err := n.Int64(); err == nil && parsed > 0 && parsed <= 65535 {
			return uint16(parsed)
		}
	}
	return 0
}

func New(cfg Config) (*Manager, error) {
	if cfg.Root == "" {
		return nil, errors.New("desktop workspace root is required")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	cfg.Root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve desktop workspace: %w", err)
	}
	if cfg.Root == "/" {
		return nil, errors.New("the filesystem root cannot be a desktop workspace")
	}
	info, err := os.Stat(cfg.Root)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("desktop workspace %q must be a directory", cfg.Root)
	}
	if cfg.Display == "" {
		cfg.Display = ":99"
	}
	if !displayPattern.MatchString(cfg.Display) {
		return nil, errors.New("desktop display must be a local X11 display such as :99")
	}
	display, _ := strconv.Atoi(cfg.Display[1:])
	if display > 65535 {
		return nil, errors.New("desktop display exceeds 65535")
	}
	cfg.Display = ":" + strconv.Itoa(display)
	if cfg.Resolution == "" {
		cfg.Resolution = "1280x800"
	}
	width, height, err := resolution(cfg.Resolution)
	if err != nil {
		return nil, err
	}
	cfg.Resolution = fmt.Sprintf("%dx%d", width, height)
	if cfg.ImageMode == "" {
		cfg.ImageMode = "multimodal"
	}
	if cfg.ImageMode != "multimodal" && cfg.ImageMode != "text_only" {
		return nil, errors.New("desktop image mode must be multimodal or text_only")
	}
	if cfg.JPEGQuality == 0 {
		cfg.JPEGQuality = 75
	}
	if cfg.JPEGQuality < 1 || cfg.JPEGQuality > 100 {
		return nil, errors.New("desktop JPEG quality must be between 1 and 100")
	}
	if cfg.MaxImageWidth == 0 {
		cfg.MaxImageWidth = 1280
	}
	if cfg.MaxImageWidth < 1 || cfg.MaxImageWidth > 8192 {
		return nil, errors.New("desktop maximum image width must be between 1 and 8192")
	}
	private := filepath.Join(cfg.Root, ".harness", "private")
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(private, "desktop-ipc", "cua-driver.sock")
	} else if !filepath.IsAbs(cfg.SocketPath) {
		cfg.SocketPath = filepath.Join(cfg.Root, cfg.SocketPath)
	}
	cfg.SocketPath = filepath.Clean(cfg.SocketPath)
	socketDir, socketName := filepath.Split(cfg.SocketPath)
	socketDir = filepath.Clean(socketDir)
	if socketDir == "/" || socketDir == cfg.Root || socketDir == private || !socketPattern.MatchString(socketName) || socketName == controlName {
		return nil, errors.New("desktop socket requires a dedicated directory and a .sock basename")
	}
	if within(cfg.Root, socketDir) && !within(private, socketDir) {
		return nil, errors.New("workspace desktop sockets must be under .harness/private")
	}
	if len(cfg.SocketPath) >= 108 || len(filepath.Join(socketDir, controlName)) >= 108 {
		return nil, errors.New("desktop socket path exceeds the Linux Unix socket path limit")
	}
	fixtures := filepath.Join(private, fixtureDir)
	if socketDir == fixtures || within(socketDir, fixtures) || within(fixtures, socketDir) {
		return nil, errors.New("desktop IPC directory overlaps desktop fixtures")
	}
	// Match the no-symlink directory opens used for the bind mounts at startup.
	for _, path := range []string{socketDir, fixtures} {
		dir, err := openDir(path, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("desktop mount directory %s: %w", path, err)
		}
		dir.Close()
	}
	return &Manager{cfg: cfg, private: private, session: "gemini-" + randomID(), gate: make(chan struct{}, 1)}, nil
}

func within(root, candidate string) bool {
	return strings.HasPrefix(candidate, root+string(os.PathSeparator))
}

func resolution(value string) (int, int, error) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(value)), "x")
	width, we := strconv.Atoi(w)
	height, he := strconv.Atoi(h)
	if !ok || we != nil || he != nil || width < 320 || height < 240 || width > 8192 || height > 8192 || width*height > 25_000_000 {
		return 0, 0, errors.New("desktop resolution must be WxH, at least 320x240, and at most 25 million pixels")
	}
	return width, height, nil
}

func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	base := strings.TrimPrefix(name, "cua_")
	if _, ok := tools[base]; name != "desktop_manage" && (base == name || !ok) {
		return nil, fmt.Errorf("desktop tool %q is outside the allowlist", name)
	}
	args, err := copyArgs(args)
	if err != nil {
		return nil, err
	}
	if name != "desktop_manage" {
		if err := validateArgs(base, args); err != nil {
			return nil, err
		}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case m.gate <- struct{}{}:
		defer func() { <-m.gate }()
	}
	if m.closed {
		return nil, errors.New("desktop manager is closed")
	}
	if name == "desktop_manage" {
		return m.manage(ctx, args)
	}
	lock, err := m.lifecycleLock(ctx, syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if _, err := m.control(ctx, controlRequest{Op: "ping"}); err != nil {
		return nil, err
	}
	driverArgs := args
	if _, hasIntent := args["intent"]; hasIntent {
		driverArgs = make(map[string]any, len(args))
		for k, v := range args {
			if k == "intent" {
				continue
			}
			driverArgs[k] = v
		}
	}
	result, err := driverCall(ctx, m.cfg.SocketPath, m.session, base, driverArgs)
	if err != nil {
		return nil, err
	}
	return m.capture(ctx, name, args, result)
}

func copyArgs(args map[string]any) (map[string]any, error) {
	if args == nil {
		return map[string]any{}, nil
	}
	encoded, err := marshalLine(args, maxRequest-1024)
	if err != nil {
		return nil, err
	}
	var copied map[string]any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&copied); err != nil {
		return nil, err
	}
	return copied, nil
}

// Root returns the canonical desktop workspace root.
func (m *Manager) Root() string { return m.cfg.Root }

// SocketPath returns the configured cua-driver Unix socket path.
func (m *Manager) SocketPath() string { return m.cfg.SocketPath }

// ControlPath returns the desktop supervisor control Unix socket path.
func (m *Manager) ControlPath() string { return m.controlPath() }

// PrivateDir returns the .harness/private directory path for this workspace.
func (m *Manager) PrivateDir() string { return m.private }

// EnsureControlToken ensures the desktop control key exists and returns it.
func (m *Manager) EnsureControlToken() (string, error) { return m.token(true) }

// WaitChild waits for the managed desktop supervisor child to exit or ctx to expire.
func (m *Manager) WaitChild(ctx context.Context) error {
	select {
	case m.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	child := m.child
	<-m.gate
	if child == nil {
		return nil
	}
	select {
	case <-child.done:
		return child.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) manage(ctx context.Context, args map[string]any) (any, error) {
	action, err := argutil.ParseStr(args, "action", "status")
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "status":
		lock, err := m.lifecycleLock(ctx, syscall.LOCK_SH)
		if err != nil {
			return nil, err
		}
		defer lock.Close()
		return m.status(ctx, true)
	case "list_evidence":
		taskID, err := argutil.ParseStr(args, "task_id", "")
		if err != nil {
			return nil, err
		}
		limit, err := argutil.ParseInt(args, "limit", 20, 1, 200)
		if err != nil {
			return nil, errors.New("evidence limit must be an integer between 1 and 200")
		}
		rows, err := m.listEvidence(taskID, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "count": len(rows), "evidence": rows}, nil
	case "start", "stop", "restart", "launch_browser":
		return m.change(ctx, strings.ToLower(strings.TrimSpace(action)), args)
	default:
		return nil, fmt.Errorf("unsupported desktop_manage action %q", action)
	}
}

func browserURL(raw string) (string, error) {
	if raw == "" || raw == "about:blank" {
		return "about:blank", nil
	}
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || u.User != nil {
		return "", errors.New("invalid desktop browser URL")
	}
	if (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" || u.Scheme == "data" {
		return raw, nil
	}
	return "", errors.New("desktop browser URL must use http, https, data or about:blank")
}

func (m *Manager) change(ctx context.Context, action string, args map[string]any) (any, error) {
	var target string
	if action == "launch_browser" {
		var err error
		target, err = argutil.ParseStr(args, "url", "about:blank")
		if err != nil {
			return nil, err
		}
		if target, err = browserURL(target); err != nil {
			return nil, err
		}
	}
	lock, err := m.lifecycleLock(ctx, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if action == "stop" || action == "restart" {
		if err := m.stop(ctx); err != nil {
			return nil, err
		}
		if action == "stop" {
			return map[string]any{"ok": true, "running": false, "display": m.cfg.Display}, nil
		}
	}
	if err := m.start(ctx); err != nil {
		return nil, err
	}
	if action == "launch_browser" {
		return m.control(ctx, controlRequest{Op: "browser", URL: target})
	}
	return m.status(ctx, false)
}

// Close shuts down the desktop supervisor started by this Manager and releases its session.
// A short-lived CLI can skip Close after start so the terminal can exit.
func (m *Manager) Close() error {
	m.gate <- struct{}{}
	defer func() { <-m.gate }()
	if m.closed {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lock, err := m.lifecycleLock(ctx, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	if m.child != nil && m.child.running() {
		if err := m.stop(ctx); err != nil {
			return err
		}
	} else if _, err := m.control(ctx, controlRequest{Op: "ping"}); err == nil {
		var result map[string]any
		_ = driverRPC(ctx, m.cfg.SocketPath, driverRequest{Method: "session_end", SessionID: m.session, ClientKind: "cli"}, &result)
	}
	m.clearBlockedCDPPort()
	m.closed = true
	return nil
}

func (m *Manager) lifecycleLock(ctx context.Context, mode int) (*os.File, error) {
	dir, err := privateDir(m.private, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	f, err := openAt(dir, "desktop-lifecycle.lock", os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		if err = pause(ctx, 40*time.Millisecond); err != nil {
			f.Close()
			return nil, err
		}
	}
}

func (m *Manager) token(create bool) (string, error) {
	dir, err := privateDir(m.private, create)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	f, err := openAt(dir, controlKey, os.O_RDONLY)
	if os.IsNotExist(err) && create {
		token := randomID()
		return token, writeNew(dir, controlKey, []byte(token))
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return "", err
	}
	if _, err = hex.DecodeString(string(b)); len(b) != 32 || err != nil {
		return "", errors.New("invalid desktop control key")
	}
	return string(b), nil
}

type controlRequest struct {
	Op    string `json:"op"`
	Token string `json:"token"`
	URL   string `json:"url,omitempty"`
}

func (m *Manager) controlPath() string {
	return filepath.Join(filepath.Dir(m.cfg.SocketPath), controlName)
}

func (m *Manager) control(ctx context.Context, req controlRequest) (map[string]any, error) {
	if _, err := os.Lstat(m.controlPath()); os.IsNotExist(err) {
		m.clearBlockedCDPPort()
		return nil, errStopped
	} else if err != nil {
		return nil, err
	}
	dir, err := privateDir(filepath.Dir(m.cfg.SocketPath), false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if req.Token, err = m.token(false); err != nil {
		return nil, err
	}
	var result map[string]any
	if err := exchange(ctx, m.controlPath(), req, &result); err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) {
			m.clearBlockedCDPPort()
			return nil, errStopped
		}
		return nil, err
	}
	if result["ok"] != true {
		if errVal, ok := result["error"].(error); ok {
			return nil, fmt.Errorf("desktop control %s: %w", req.Op, errVal)
		}
		return nil, fmt.Errorf("desktop control %s: %v", req.Op, result["error"])
	}
	switch req.Op {
	case "browser":
		m.syncBlockedCDPPort(extractCDPPort(result["cdp_port"]))
	case "ping":
		if browser, ok := result["browser"].(map[string]any); ok && browser["running"] == true {
			m.syncBlockedCDPPort(extractCDPPort(browser["cdp_port"]))
		} else {
			m.clearBlockedCDPPort()
		}
	case "stop":
		m.clearBlockedCDPPort()
	}
	return result, nil
}

func (m *Manager) status(ctx context.Context, doctor bool) (map[string]any, error) {
	result := map[string]any{
		"ok": false, "running": false, "pid": nil, "display": m.cfg.Display, "resolution": m.cfg.Resolution,
		"cua_socket_path": m.cfg.SocketPath, "socket_ready": false, "inner_pids": map[string]int{},
		"browser": map[string]any{"running": false, "pid": nil}, "windows": []any{}, "doctor": nil,
	}
	ping, err := m.control(ctx, controlRequest{Op: "ping"})
	if errors.Is(err, errStopped) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	result["ok"], result["running"], result["socket_ready"] = true, true, true
	result["inner_pids"], result["browser"] = ping["pids"], ping["browser"]
	if m.child != nil && m.child.running() {
		result["pid"] = m.child.cmd.Process.Pid
	}
	windows, err := driverCall(ctx, m.cfg.SocketPath, m.session, "list_windows", map[string]any{})
	if err != nil {
		return nil, err
	}
	if value, ok := structuredPayload(windows)["windows"].([]any); ok {
		result["windows"] = value
	}
	if doctor {
		result["doctor"], err = m.control(ctx, controlRequest{Op: "doctor"})
	}
	return result, err
}

func (m *Manager) start(ctx context.Context) error {
	if _, err := m.control(ctx, controlRequest{Op: "ping"}); !errors.Is(err, errStopped) {
		return err
	}
	driver, err := m.openDriver()
	if err != nil {
		return err
	}
	defer driver.Close()
	ipc, err := privateDir(filepath.Dir(m.cfg.SocketPath), true)
	if err != nil {
		return err
	}
	defer ipc.Close()
	if err := m.clearStaleSockets(ctx, ipc); err != nil {
		return err
	}
	runtimeDir, err := privateDir(filepath.Join(m.private, "desktop"), true)
	if err != nil {
		return err
	}
	defer runtimeDir.Close()
	if _, err := m.token(true); err != nil {
		return err
	}
	tokenPath := filepath.Join(m.private, controlKey)
	fixturesPath := filepath.Join(m.private, fixtureDir)
	fixtures, err := privateDir(fixturesPath, true)
	if err != nil {
		return err
	}
	fixtures.Close()
	runtimePath := filepath.Join(m.private, "desktop")
	cmd, err := m.command(runtimePath, filepath.Dir(m.cfg.SocketPath), driver.Name(), tokenPath, fixturesPath)
	if err != nil {
		return err
	}
	log, err := openAt(runtimeDir, "supervisor.log", os.O_WRONLY|os.O_CREATE|os.O_APPEND)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	process, err := spawn(cmd)
	if err != nil {
		return err
	}
	m.child = process
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err = waitReady(ready, process, "desktop supervisor", func(ctx context.Context) error {
		_, err := m.control(ctx, controlRequest{Op: "ping"})
		return err
	})
	if err == nil {
		return nil
	}
	terminate(process)
	for _, name := range []string{filepath.Base(m.cfg.SocketPath), controlName} {
		_ = syscall.Unlinkat(int(ipc.Fd()), name)
	}
	return fmt.Errorf("%w (see %s)", err, filepath.Join(runtimePath, "supervisor.log"))
}

func (m *Manager) clearStaleSockets(ctx context.Context, ipc *os.File) error {
	entries, err := ipc.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range entries {
		if name != controlName && name != filepath.Base(m.cfg.SocketPath) {
			return errors.New("desktop IPC directory contains an unexpected entry")
		}
		conn, err := dialSocket(ctx, filepath.Join(ipc.Name(), name))
		if err == nil {
			conn.Close()
			return errors.New("desktop IPC directory contains an active socket")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := syscall.Unlinkat(int(ipc.Fd()), name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (m *Manager) stop(ctx context.Context) error {
	_, err := m.control(ctx, controlRequest{Op: "stop"})
	if errors.Is(err, errStopped) {
		ipc, err := privateDir(filepath.Dir(m.cfg.SocketPath), false)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer ipc.Close()
		return m.clearStaleSockets(ctx, ipc)
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for {
		if _, err := os.Lstat(m.controlPath()); os.IsNotExist(err) {
			if m.child != nil {
				select {
				case <-m.child.done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		} else if err != nil {
			return err
		}
		if err := pause(ctx, 40*time.Millisecond); err != nil {
			return fmt.Errorf("wait for desktop to exit: %w", err)
		}
	}
}

func pause(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type desktopProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func spawn(cmd *exec.Cmd) (*desktopProcess, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &desktopProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *desktopProcess) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func waitReady(ctx context.Context, proc *desktopProcess, name string, probe func(context.Context) error) error {
	var last error
	for {
		select {
		case <-proc.done:
			switch {
			case proc.err != nil && last != nil:
				return fmt.Errorf("%s exited before becoming ready (%w; last probe: %w)", name, proc.err, last)
			case proc.err != nil:
				return fmt.Errorf("%s exited before becoming ready (%w)", name, proc.err)
			case last != nil:
				return fmt.Errorf("%s exited before becoming ready (last probe: %w)", name, last)
			default:
				return fmt.Errorf("%s exited before becoming ready", name)
			}
		default:
		}
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		last = probe(probeCtx)
		cancel()
		if last == nil {
			return nil
		}
		if err := pause(ctx, 65*time.Millisecond); err != nil {
			if last != nil {
				return fmt.Errorf("wait for %s: %w (last probe: %w)", name, err, last)
			}
			return fmt.Errorf("wait for %s: %w", name, err)
		}
	}
}
