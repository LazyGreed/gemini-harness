package desktop

import (
	"sync"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

// RunInternal dispatches the native desktop supervisor before normal CLI initialization.
// Pass os.Args[1:] and exit after handling a recognized command.
func RunInternal(args []string) (bool, error) {
	if len(args) == 0 || args[0] != innerEntry {
		return false, nil
	}
	if len(args) != 4 || !displayPattern.MatchString(args[1]) || !socketPattern.MatchString(args[3]) || args[3] == controlName {
		return true, errors.New("invalid desktop supervisor invocation")
	}
	width, height, err := resolution(args[2])
	if err != nil {
		return true, err
	}
	runtimeDir := os.Getenv(envRuntimeDir)
	ipcDir := os.Getenv(envIPCDir)
	driverPath := os.Getenv(envDriverPath)
	tokenPath := os.Getenv(envControlKeyPath)
	fixturesDir := os.Getenv(envFixturesDir)
	for _, p := range []string{runtimeDir, ipcDir, driverPath, tokenPath, fixturesDir} {
		if !filepath.IsAbs(p) {
			return true, errors.New("desktop supervisor paths must be absolute")
		}
	}
	token, err := os.ReadFile(tokenPath)
	if err != nil || len(token) != 32 {
		return true, errors.New("desktop control key unavailable")
	}
	s := &supervisor{
		display:     args[1],
		width:       width,
		height:      height,
		token:       string(token),
		runtimeDir:  runtimeDir,
		ipcDir:      ipcDir,
		driverPath:  driverPath,
		fixturesDir: fixturesDir,
		socket:      filepath.Join(ipcDir, args[3]),
		services:    make(map[string]*desktopProcess),
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	return true, s.run(ctx)
}

// SupervisorSpec holds the display, geometry, and private runtime directory
// parameters used to build hardened Xvfb and browser launch specifications.
type SupervisorSpec struct {
	Display    string
	Width      int
	Height     int
	RuntimeDir string
}

// XauthPath returns the private Xauthority file path for this supervisor spec.
func (spec SupervisorSpec) XauthPath() string {
	return (&supervisor{runtimeDir: spec.RuntimeDir}).xauthPath()
}

// Env returns the isolated environment variables for desktop child services.
func (spec SupervisorSpec) Env() []string {
	return (&supervisor{display: spec.Display, width: spec.Width, height: spec.Height, runtimeDir: spec.RuntimeDir}).env()
}

// XvfbArgs returns the hardened Xvfb launch argument vector.
func (spec SupervisorSpec) XvfbArgs(xvfbBin string) []string {
	return (&supervisor{display: spec.Display, width: spec.Width, height: spec.Height, runtimeDir: spec.RuntimeDir}).xvfbArgs(xvfbBin)
}

// BrowserArgs returns the hardened browser launch argument vector.
func (spec SupervisorSpec) BrowserArgs(browserBin, target string, cdpPort int) []string {
	return (&supervisor{display: spec.Display, width: spec.Width, height: spec.Height, runtimeDir: spec.RuntimeDir}).browserArgs(browserBin, target, cdpPort)
}

// PickEphemeralLoopbackPort allocates an unused ephemeral TCP port on 127.0.0.1.
func PickEphemeralLoopbackPort() (int, error) {
	return pickEphemeralLoopbackPort()
}

type supervisor struct {
	display        string
	width, height  int
	token          string
	runtimeDir     string
	ipcDir         string
	driverPath     string
	fixturesDir    string
	socket         string
	services       map[string]*desktopProcess
	wmDone         chan error
	listener       *net.UnixListener
	xauthCookie    []byte
	browserURL     string
	browserCDPPort int
}

func (s *supervisor) xauthPath() string {
	return filepath.Join(s.runtimeDir, xauthFileName)
}

func (s *supervisor) dbusSocket() string {
	return filepath.Join(s.runtimeDir, "dbus.sock")
}

func (s *supervisor) pidFile() string {
	return filepath.Join(s.runtimeDir, "cua.pid")
}

func (s *supervisor) env() []string {
	return []string{
		"HOME=" + filepath.Join(s.runtimeDir, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(s.runtimeDir, "config"),
		"XDG_DATA_HOME=" + filepath.Join(s.runtimeDir, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(s.runtimeDir, "cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(s.runtimeDir, "xdg-runtime"),
		"XDG_DATA_DIRS=/usr/share",
		"DISPLAY=" + s.display,
		"XAUTHORITY=" + s.xauthPath(),
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + s.dbusSocket(),
		"ATSPI_DBUS_IMPLEMENTATION=dbus-daemon",
		"CUA_DRIVER_RS_HOME=" + filepath.Join(s.runtimeDir, "cua-driver"),
		"GTK_A11Y=atk",
		"ACCESSIBILITY_ENABLED=1",
		"NO_AT_BRIDGE=0",
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"TMPDIR=" + filepath.Join(s.runtimeDir, "tmp"),
		"LANG=C.UTF-8",
	}
}

func (s *supervisor) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		s.shutdown()
	}()
	for _, sub := range []string{"xdg-runtime", "tmp", "home", "config", "data", "cache", "browser-profile", "cua-driver"} {
		dir, err := privateDir(filepath.Join(s.runtimeDir, sub), true)
		if err != nil {
			return err
		}
		dir.Close()
	}
	fixtures, err := serveFixtures(s.fixturesDir)
	if err != nil {
		return err
	}
	defer fixtures.Close()
	start, stopStart := context.WithTimeout(ctx, 25*time.Second)
	defer stopStart()
	if err := s.startServices(start, ctx); err != nil {
		return err
	}
	controlPath := filepath.Join(s.ipcDir, controlName)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: controlPath, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	s.listener = listener
	if err := os.Chmod(controlPath, 0600); err != nil {
		return err
	}
	for _, service := range s.services {
		go func() {
			select {
			case <-service.done:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	go func() {
		select {
		case err := <-s.wmDone:
			if ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "window manager exited:", err)
			}
			cancel()
		case <-ctx.Done():
		}
	}()
	return ServeControlConnections(ctx, listener, 8, s.handle, cancel)
}

// ServeControlConnections accepts desktop supervisor control connections on listener
// with up to maxConcurrent active handlers until ctx is canceled.
func ServeControlConnections(
	ctx context.Context,
	listener *net.UnixListener,
	maxConcurrent int,
	handle func(context.Context, *net.UnixConn) bool,
	onStop func(),
) error {
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	defer wg.Wait()
	for ctx.Err() == nil {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			_ = conn.Close()
			return nil
		}
		wg.Add(1)
		go func(c *net.UnixConn) {
			defer wg.Done()
			defer func() { <-sem }()
			if handle(ctx, c) {
				onStop()
			}
		}(conn)
	}
	return nil
}

func (s *supervisor) xvfbArgs(xvfbBin string) []string {
	dimensions := fmt.Sprintf("%dx%dx24", s.width, s.height)
	return []string{
		xvfbBin, s.display,
		"-screen", "0", dimensions,
		"-auth", s.xauthPath(),
		"-nolisten", "tcp",
		"+extension", "XTEST",
		"+extension", "RANDR",
		"+extension", "COMPOSITE",
		"-extension", "GLX",
	}
}

func (s *supervisor) startServices(start, run context.Context) error {
	xvfb, err := systemFile("/usr/bin/Xvfb", "/bin/Xvfb")
	if err != nil {
		return err
	}
	if _, cookie, err := createXauthority(s.runtimeDir, s.display); err != nil {
		return err
	} else {
		s.xauthCookie = cookie
	}
	if err := s.startService(start, "xvfb", s.xvfbArgs(xvfb), func(ctx context.Context) error {
		return socketReady(ctx, xSocket(s.display))
	}); err != nil {
		return err
	}
	wmReady := make(chan error, 1)
	s.wmDone = make(chan error, 1)
	go func() { s.wmDone <- runWM(run, s.display, s.xauthCookie, wmReady) }()
	select {
	case err := <-wmReady:
		if err != nil {
			return fmt.Errorf("window manager: %w", err)
		}
	case <-start.Done():
		return start.Err()
	}
	dbus, err := systemFile("/usr/bin/dbus-daemon", "/bin/dbus-daemon")
	if err != nil {
		return err
	}
	bus := s.dbusSocket()
	if err := s.startService(start, "dbus", []string{dbus, "--session", "--address=unix:path=" + bus, "--nofork", "--nopidfile"}, func(ctx context.Context) error {
		return socketReady(ctx, bus)
	}); err != nil {
		return err
	}
	atspi, err := systemFile("/usr/lib/at-spi-bus-launcher", "/usr/libexec/at-spi-bus-launcher", "/usr/lib/at-spi2-core/at-spi-bus-launcher")
	if err != nil {
		return err
	}
	gdbus, err := systemFile("/usr/bin/gdbus", "/bin/gdbus")
	if err != nil {
		return err
	}
	if err := s.startService(start, "atspi", []string{atspi, "--launch-immediately"}, func(ctx context.Context) error {
		cmd := exec.CommandContext(ctx, gdbus, "call", "--session", "--dest", "org.a11y.Bus", "--object-path", "/org/a11y/bus", "--method", "org.a11y.Bus.GetAddress")
		cmd.Env = s.env()
		return cmd.Run()
	}); err != nil {
		return err
	}
	err = s.startService(start, "cua_driver", []string{s.driverPath, "serve", "--embedded", "--socket", s.socket, "--pid-file", s.pidFile(), "--no-overlay", "--grant", "existing-profile"}, func(ctx context.Context) error {
		var metadata struct {
			Version  string `json:"driver_version"`
			Embedded bool   `json:"embedded"`
		}
		if err := driverRPC(ctx, s.socket, driverRequest{Method: "metadata"}, &metadata); err != nil {
			return err
		}
		if strings.TrimSpace(metadata.Version) == "" || !metadata.Embedded {
			return fmt.Errorf("expected embedded cua-driver metadata with a version, got embedded=%t and version=%q", metadata.Embedded, metadata.Version)
		}
		return os.Chmod(s.socket, 0600)
	})
	if err != nil {
		return fmt.Errorf("start cua-driver with the embedded CLI and Unix socket protocol: %w", err)
	}
	return nil
}

func socketReady(ctx context.Context, path string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (s *supervisor) startService(ctx context.Context, name string, argv []string, ready func(context.Context) error) error {
	if err := s.spawnService(name, argv); err != nil {
		return err
	}
	return waitReady(ctx, s.services[name], name, ready)
}

func (s *supervisor) spawnService(name string, argv []string) error {
	dir, err := privateDir(s.runtimeDir, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	log, err := openAt(dir, name+".log", os.O_WRONLY|os.O_CREATE|os.O_APPEND)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = s.env()
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p, err := spawn(cmd)
	if err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	s.services[name] = p
	return nil
}

func (s *supervisor) handle(ctx context.Context, conn *net.UnixConn) bool {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(25 * time.Second))
	line, err := readLine(conn, maxRequest)
	if err != nil {
		return false
	}
	var req controlRequest
	res := map[string]any{"ok": false, "error": "invalid desktop control request"}
	stopRequested := false
	if json.Unmarshal(line, &req) == nil && subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token)) == 1 {
		switch req.Op {
		case "ping":
			res = s.status()
		case "stop":
			res, stopRequested = map[string]any{"ok": true}, true
		case "browser":
			res, err = s.browser(ctx, req.URL)
		case "doctor":
			res, err = s.doctor(ctx)
		}
	}
	if err != nil {
		res = map[string]any{"ok": false, "error": err.Error()}
	}
	if encoded, err := marshalLine(res, maxResponse); err == nil {
		_, _ = conn.Write(encoded)
	}
	return stopRequested
}

func (s *supervisor) status() map[string]any {
	pids := map[string]int{"ewmh_wm": os.Getpid()}
	for name, service := range s.services {
		if service.running() {
			pids[name] = service.cmd.Process.Pid
		}
	}
	browser := map[string]any{"running": false, "pid": nil}
	if pid, ok := pids["chromium"]; ok {
		browser = map[string]any{"running": true, "pid": pid, "cdp_port": s.browserCDPPort, "url": s.browserURL}
	}
	return map[string]any{"ok": true, "pids": pids, "browser": browser}
}

func (s *supervisor) doctor(ctx context.Context) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.driverPath, "doctor", "--json")
	cmd.Env = s.env()
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	var report any
	if json.Unmarshal(out.Bytes(), &report) != nil {
		report = out.String()
	}
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, err
		}
		code = exit.ExitCode()
	}
	healthy := code == 0
	if fields, ok := report.(map[string]any); ok {
		s.normalizeDoctorReport(fields)
		healthy = healthy && fields["ok"] != false
	}
	return map[string]any{"ok": true, "healthy": healthy, "returncode": code, "report": report, "stderr": strings.TrimSpace(stderr.String())}, nil
}

func (s *supervisor) normalizeDoctorReport(fields map[string]any) {
	xvfbRunning := s.services["xvfb"] != nil && s.services["xvfb"].running()
	NormalizeDoctorReport(fields, xvfbRunning)
}

// NormalizeDoctorReport normalizes expected desktop doctor probe statuses.
func NormalizeDoctorReport(fields map[string]any, xvfbRunning bool) {
	probes, ok := fields["probes"].([]any)
	if !ok {
		return
	}
	for _, raw := range probes {
		probe, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		label, _ := probe["label"].(string)
		switch label {
		case "X11 connection":
			status, _ := probe["status"].(string)
			msg, _ := probe["message"].(string)
			if xvfbRunning && status == "warn" && strings.Contains(msg, "no top-level windows returned") {
				probe["status"] = "ok"
				probe["message"] = "X11 display active (no top-level windows open)"
			}
		case "install dir":
			if msg, ok := probe["message"].(string); ok {
				probe["message"] = strings.TrimSuffix(msg, " (deleted)")
			}
			if detail, ok := probe["detail"].(string); ok {
				probe["detail"] = strings.TrimSuffix(detail, " (deleted)")
			}
		}
	}
}

func pickEphemeralLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate loopback CDP port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

func (s *supervisor) browserArgs(browserBin, target string, cdpPort int) []string {
	argv := []string{
		browserBin,
		"--user-data-dir=" + filepath.Join(s.runtimeDir, "browser-profile"),
		"--disable-dev-shm-usage",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--password-store=basic",
		"--disable-background-networking",
		"--force-renderer-accessibility",
	}
	if cdpPort > 0 {
		argv = append(argv,
			"--remote-debugging-address=127.0.0.1",
			fmt.Sprintf("--remote-debugging-port=%d", cdpPort),
		)
	}
	argv = append(argv,
		fmt.Sprintf("--window-size=%d,%d", s.width, s.height),
		"--", target,
	)
	return argv
}

func (s *supervisor) browser(ctx context.Context, target string) (map[string]any, error) {
	target, err := browserURL(target)
	if err != nil {
		return nil, err
	}
	proc := s.services["chromium"]
	alreadyRunning := proc != nil && proc.running()
	if !alreadyRunning {
		browserBin, err := findBrowser()
		if err != nil {
			return nil, err
		}
		cdpPort, err := pickEphemeralLoopbackPort()
		if err != nil {
			return nil, err
		}
		netguard.RegisterBlockedLoopbackPort(uint16(cdpPort))
		argv := s.browserArgs(browserBin, target, cdpPort)
		if err := s.spawnService("chromium", argv); err != nil {
			netguard.UnregisterBlockedLoopbackPort(uint16(cdpPort))
			return nil, err
		}
		proc, s.browserURL, s.browserCDPPort = s.services["chromium"], target, cdpPort
	}
	var windowID any
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cdp := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer cdp.CloseIdleConnections()
	pid := proc.cmd.Process.Pid
	cdpPort := s.browserCDPPort
	cdpURL := fmt.Sprintf("http://127.0.0.1:%d/json/version", cdpPort)
	err = waitReady(ctx, proc, "Chromium CDP and X11 window", func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cdpURL, nil)
		if err != nil {
			return err
		}
		resp, err := cdp.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("Chromium CDP returned %d", resp.StatusCode)
		}
		result, err := driverCall(ctx, s.socket, "supervisor", "list_windows", map[string]any{})
		if err != nil {
			return err
		}
		windows, _ := structuredPayload(result)["windows"].([]any)
		for _, window := range windows {
			fields, _ := window.(map[string]any)
			if fields["pid"] == float64(pid) && fields["window_id"] != nil {
				windowID = fields["window_id"]
				return nil
			}
		}
		return errors.New("Chromium has not mapped its X11 window")
	})
	if err != nil {
		if !alreadyRunning {
			terminate(proc)
			if s.browserCDPPort > 0 && s.browserCDPPort <= 65535 {
				netguard.UnregisterBlockedLoopbackPort(uint16(s.browserCDPPort))
			}
			s.browserCDPPort = 0
		}
		return nil, err
	}
	return map[string]any{"ok": true, "already_running": alreadyRunning, "pid": pid, "cdp_port": cdpPort, "url": s.browserURL, "window_id": windowID}, nil
}

func terminate(p *desktopProcess) {
	if p.running() {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	}
}

func (s *supervisor) shutdown() {
	if s.browserCDPPort > 0 && s.browserCDPPort <= 65535 {
		netguard.UnregisterBlockedLoopbackPort(uint16(s.browserCDPPort))
		s.browserCDPPort = 0
	}
	if s.listener != nil {
		s.listener.Close()
	}
	for _, service := range s.services {
		if service.running() {
			_ = syscall.Kill(-service.cmd.Process.Pid, syscall.SIGTERM)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for _, service := range s.services {
		select {
		case <-service.done:
		case <-time.After(max(0, time.Until(deadline))):
			_ = syscall.Kill(-service.cmd.Process.Pid, syscall.SIGKILL)
			<-service.done
		}
	}
	_ = os.Remove(s.socket)
	_ = os.Remove(s.dbusSocket())
	_ = os.Remove(s.pidFile())
	_ = os.Remove(s.xauthPath())
	if s.listener != nil {
		_ = os.Remove(filepath.Join(s.ipcDir, controlName))
	}
}
