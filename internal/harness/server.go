package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/routing"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

// WorkspaceResources lists the MCP resources exposed by the harness.
var WorkspaceResources = []gateway.Resource{
	{URI: "harness://workspace/agents", Name: "Workspace instructions", MIMEType: "text/markdown"},
	{URI: "harness://workflow/v2", Name: "Quintet Workflow v2 contract (adaptive low-ceremony)", MIMEType: "text/markdown"},
	{URI: "harness://tasks", Name: "Workspace projects, tasks and jobs", MIMEType: "application/json"},
}

// WorkspaceResourceTemplates lists the parameterized MCP resource URI templates exposed by the harness.
var WorkspaceResourceTemplates = []gateway.ResourceTemplate{
	{
		URITemplate: "harness://project/{project}/agents",
		Name:        "Project instructions",
		Description: "Read a registered project's AGENTS.md instructions",
		MIMEType:    "text/markdown",
	},
	{
		URITemplate: "harness://skill/{name}",
		Name:        "Workspace or project skill",
		Description: "Read a discovered skill's SKILL.md content",
		MIMEType:    "text/markdown",
	},
}

// ListPrompts exposes discovered workspace and project skills as native MCP prompts.
func (app *Application) ListPrompts(ctx context.Context) ([]gateway.Prompt, error) {
	res, err := app.workflow.Call(ctx, "skill_manage", map[string]any{"action": "list"})
	if err != nil {
		return nil, err
	}
	payload, _ := res.(map[string]any)
	rawSkills, _ := payload["skills"].([]any)
	prompts := make([]gateway.Prompt, 0, len(rawSkills))
	for _, item := range rawSkills {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if qState, _ := m["quarantine_state"].(string); quarantine.ApprovalState(qState).IsQuarantined() {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			name, _ = m["dir_name"].(string)
		}
		if name == "" {
			continue
		}
		desc, _ := m["description"].(string)
		prompts = append(prompts, gateway.Prompt{
			Name:        name,
			Description: app.maskText(desc),
			Arguments: []gateway.PromptArgument{
				{Name: "project_id", Description: "Optional registered project ID to scope skill resolution", Required: false},
			},
		})
	}
	slices.SortFunc(prompts, func(a, b gateway.Prompt) int { return strings.Compare(a.Name, b.Name) })
	return prompts, nil
}

// GetPrompt loads a discovered skill via skill_manage(read) as an MCP prompt result.
func (app *Application) GetPrompt(ctx context.Context, name string, args map[string]string) (*gateway.PromptResult, error) {
	callArgs := map[string]any{"action": "read", "name": name}
	if pid := strings.TrimSpace(args["project_id"]); pid != "" {
		callArgs["project_id"] = pid
	}
	res, err := app.workflow.Call(ctx, "skill_manage", callArgs)
	if err != nil {
		return nil, err
	}
	payload, _ := res.(map[string]any)
	desc, _ := payload["description"].(string)
	content, _ := payload["content"].(string)
	return &gateway.PromptResult{
		Description: app.maskText(desc),
		Messages: []gateway.PromptMessage{
			{
				Role:    "user",
				Content: gateway.TextContent{Type: "text", Text: app.maskText(content)},
			},
		},
	}, nil
}

func (app *Application) maskText(s string) string {
	if s != "" && app.secretVault != nil && app.SecretMaskingEnabled() {
		masked, _ := app.secretVault.MaskString(s)
		return masked
	}
	return s
}

// ReadResource reads one of the built-in or parameterized MCP workspace resources.
func (app *Application) ReadResource(ctx context.Context, uri string) (string, error) {
	content, err := app.readResourceRaw(ctx, uri)
	if err != nil {
		return "", err
	}
	return app.maskText(content), nil
}

func (app *Application) readResourceRaw(ctx context.Context, uri string) (string, error) {
	if uri == "harness://workflow/v2" {
		return workflow.QuintetV2Workflow, nil
	}
	if uri == "harness://tasks" {
		projects, projectErr := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"})
		tasks, taskErr := app.workflow.Call(ctx, "task_manage", map[string]any{"action": "list"})
		jobs, jobErr := app.callJobs(ctx, "job_inspect", map[string]any{"tail_lines": 0})
		if err := errors.Join(projectErr, taskErr, jobErr); err != nil {
			return "", err
		}
		body, err := json.Marshal(map[string]any{
			"projects": routing.FirstRows(projects, "projects", 50),
			"tasks":    routing.FirstRows(tasks, "tasks", 50),
			"jobs":     routing.FirstRows(jobs, "jobs", 30),
		})
		return string(body), err
	}
	if strings.HasPrefix(uri, "harness://project/") && strings.HasSuffix(uri, "/agents") {
		rawProject := strings.TrimSuffix(strings.TrimPrefix(uri, "harness://project/"), "/agents")
		project, err := url.PathUnescape(rawProject)
		if err != nil || project == "" || strings.Contains(project, "/") || strings.Contains(project, "..") {
			return "", fmt.Errorf("invalid project resource %q: %w", uri, os.ErrNotExist)
		}
		projectRoot, err := app.ResolveProjectRoot(ctx, project)
		if err != nil {
			return "", fmt.Errorf("project %q not found: %w", project, os.ErrNotExist)
		}
		return readBoundedRootFile(projectRoot, "AGENTS.md", false)
	}
	if strings.HasPrefix(uri, "harness://skill/") {
		rawName := strings.TrimPrefix(uri, "harness://skill/")
		name, err := url.PathUnescape(rawName)
		if err != nil || name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
			return "", fmt.Errorf("invalid skill resource %q: %w", uri, os.ErrNotExist)
		}
		res, err := app.workflow.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": name})
		if err != nil {
			return "", err
		}
		payload, _ := res.(map[string]any)
		content, _ := payload["content"].(string)
		return content, nil
	}
	filename := map[string]string{
		"harness://workspace/agents": "AGENTS.md",
	}[uri]
	if filename == "" {
		return "", fmt.Errorf("unknown resource %q: %w", uri, os.ErrNotExist)
	}
	return readBoundedRootFile(app.Config().WorkspaceRoot, filename, true)
}

func readBoundedRootFile(rootDir, filename string, emptyOnMissing bool) (string, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	file, err := root.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		if emptyOnMissing {
			return "", nil
		}
		return "", fmt.Errorf("%s: %w", filename, os.ErrNotExist)
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("workspace resource must be a regular file")
	}
	const maxResource = 256 << 10
	content, err := io.ReadAll(io.LimitReader(file, maxResource+1))
	if len(content) > maxResource {
		return "", errors.New("workspace resource exceeds 256 KiB")
	}
	return string(content), err
}

// GatewayHosts returns the allowed Host header patterns for the MCP gateway.
func GatewayHosts(cfg config.Config) []string {
	hosts := []string{"127.0.0.1:*", "localhost:*", "[::1]:*"}
	if cfg.Host != "0.0.0.0" && cfg.Host != "::" {
		hosts = append(hosts, net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port)))
	}
	return hosts
}

// LocalURL returns the local HTTP base URL for the configured MCP listener.
func LocalURL(cfg config.Config) string {
	host := cfg.Host
	switch host {
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, fmt.Sprint(cfg.Port))
}

// Serve starts the MCP gateway and loopback dashboard HTTP servers until ctx is canceled or an HTTP error occurs.
func Serve(ctx context.Context, cfg config.Config, configPath, version string, noDesktop, resetJobStop bool, level string, out io.Writer, ready *os.File) error {
	return ServeWithOverrides(ctx, cfg, configPath, version, noDesktop, resetJobStop, level, nil, out, ready)
}

// ServeWithOverrides starts the MCP gateway and loopback dashboard HTTP servers while recording startup CLI overrides.
func ServeWithOverrides(ctx context.Context, cfg config.Config, configPath, version string, noDesktop, resetJobStop bool, level string, cliOverrides map[string]config.CLIOverride, out io.Writer, ready *os.File) (err error) {
	gatewayListener, cleanupGateway, err := ListenMCP(cfg)
	if err != nil {
		return err
	}
	if cleanupGateway != nil {
		defer cleanupGateway()
	}
	defer gatewayListener.Close()

	dashboardListener, cleanupDashboard, err := ListenDashboard(cfg)
	if err != nil {
		return err
	}
	if cleanupDashboard != nil {
		defer cleanupDashboard()
	}
	if dashboardListener != nil {
		defer dashboardListener.Close()
	}

	if noDesktop {
		cfg.DisableDesktop = true
	}
	app, err := New(cfg, noDesktop)
	if err != nil {
		return err
	}
	app.SetConfigPath(configPath)
	app.SetCLIOverrides(cliOverrides)
	if version != "" {
		app.SetVersion(version)
	}
	defer func() { err = errors.Join(err, app.Close()) }()

	var (
		dashboardAddr string
		localHTTP     *http.Server
	)
	if dashboardListener != nil {
		dashboardAddr = dashboardListener.Addr().String()
		dash, dashErr := app.NewDashboard(dashboardAddr, true)
		if dashErr != nil {
			return dashErr
		}
		localHTTP = httpServer(context.Background(), dash)
	}
	if resetJobStop {
		if err := app.jobs.ResetStop(); err != nil {
			return fmt.Errorf("reset job admission: %w", err)
		}
	}

	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopWatch := watchSIGHUP(base, app, level)
	defer stopWatch()

	mcpHTTP := httpServer(base, app.gateway)
	mcpHTTP.ConnContext = gateway.ConnContext
	if localHTTP != nil {
		localHTTP.BaseContext = func(net.Listener) context.Context { return base }
	}
	errs := make(chan error, 2)
	go func() { errs <- mcpHTTP.Serve(gatewayListener) }()
	if dashboardListener != nil && localHTTP != nil {
		go func() { errs <- localHTTP.Serve(dashboardListener) }()
	}

	if err := notifySupervisorReady(ready); err != nil {
		var closeErr error
		if localHTTP != nil {
			closeErr = localHTTP.Close()
		}
		return errors.Join(err, mcpHTTP.Close(), closeErr)
	}
	app.Dispatch().Record("server_start", "", true, app.started)
	if level == "info" || level == "debug" {
		if dashboardAddr != "" {
			fmt.Fprintf(out, "MCP %s/mcp\nDashboard http://%s/\n", LocalURL(cfg), dashboardAddr)
		} else if cfg.UnixSocket != "" {
			fmt.Fprintf(out, "MCP unix://%s\n", cfg.UnixSocket)
		} else {
			fmt.Fprintf(out, "MCP %s/mcp\n", LocalURL(cfg))
		}
	}

	desktopStartup := startDesktopAsync(base, app, level)
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	cancel()
	<-desktopStartup
	shutdown, release := context.WithTimeout(context.Background(), 10*time.Second)
	defer release()
	app.Dispatch().Record("server_shutdown", "", true, time.Now())
	var dashShutdownErr error
	if localHTTP != nil {
		dashShutdownErr = localHTTP.Shutdown(shutdown)
	}
	return errors.Join(err, mcpHTTP.Shutdown(shutdown), dashShutdownErr)
}

// ListenMCP binds the MCP TCP or Unix-socket listener and registers loopback port protection.
func ListenMCP(cfg config.Config) (net.Listener, func(), error) {
	if cfg.UnixSocket == "" {
		l, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
		if err != nil {
			return nil, nil, fmt.Errorf("listen for MCP: %w", err)
		}
		return l, registerLoopbackListener(l), nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.UnixSocket), 0o750); err != nil {
		return nil, nil, fmt.Errorf("create unix socket dir: %w", err)
	}
	_ = os.Remove(cfg.UnixSocket)
	l, err := net.Listen("unix", cfg.UnixSocket)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for MCP on unix socket: %w", err)
	}
	if chmodErr := os.Chmod(cfg.UnixSocket, 0o660); chmodErr != nil {
		l.Close()
		_ = os.Remove(cfg.UnixSocket)
		return nil, nil, fmt.Errorf("chmod unix socket: %w", chmodErr)
	}
	return l, func() { _ = os.Remove(cfg.UnixSocket) }, nil
}

// dashboardEnabled reports whether the unauthenticated loopback Control Center
// may be started. In multi-user Hub mode (UnixSocket or TrustedProxy), loopback
// TCP is shared across host OS users, so the loopback dashboard is disabled.
func dashboardEnabled(cfg config.Config) bool {
	return strings.TrimSpace(cfg.UnixSocket) == "" && !cfg.TrustedProxy
}

// ListenDashboard binds the loopback Control Center listener unless disabled in Hub mode.
func ListenDashboard(cfg config.Config) (net.Listener, func(), error) {
	if !dashboardEnabled(cfg) {
		return nil, nil, nil
	}
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.DashboardPort)))
	if err != nil {
		return nil, nil, fmt.Errorf("listen for loopback dashboard: %w", err)
	}
	return l, registerLoopbackListener(l), nil
}

func registerLoopbackListener(l net.Listener) func() {
	if l == nil {
		return nil
	}
	tcpAddr, ok := l.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 || tcpAddr.Port > 65535 {
		return nil
	}
	if tcpAddr.IP != nil && !tcpAddr.IP.IsLoopback() && !tcpAddr.IP.IsUnspecified() {
		return nil
	}
	port := uint16(tcpAddr.Port)
	netguard.RegisterBlockedLoopbackPort(port)
	return func() { netguard.UnregisterBlockedLoopbackPort(port) }
}

func watchSIGHUP(base context.Context, app *Application, level string) func() {
	sighup := make(chan os.Signal, 2)
	signal.Notify(sighup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-base.Done():
				return
			case <-sighup:
				if rErr := app.ReloadConfig(); rErr != nil && (level == "debug" || level == "info" || level == "warning") {
					log.Printf("config reload failed: %v", rErr)
				} else if level == "debug" || level == "info" {
					log.Printf("reloaded config live (runtime=native)")
				}
			}
		}
	}()
	return func() { signal.Stop(sighup) }
}

func notifySupervisorReady(ready *os.File) error {
	if ready == nil {
		return nil
	}
	_, writeErr := io.WriteString(ready, "ready\n")
	if err := errors.Join(writeErr, ready.Close()); err != nil {
		return fmt.Errorf("notify supervisor: %w", err)
	}
	return nil
}

func startDesktopAsync(base context.Context, app *Application, level string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if app.desktop == nil {
			return
		}
		started := time.Now()
		d := app.Dispatch()
		call, err := d.Prepare("desktop_manage", map[string]any{"action": "start"})
		if err == nil {
			var value any
			value, err = d.Execute(base, call, false)
			if !errors.Is(err, desktop.ErrDriverUnavailable) {
				d.Record("operation", call.Op.Name, dispatch.CallSucceeded(value, err), started)
			}
		}
		if err != nil && base.Err() == nil && !app.Dispatch().IsStopped() {
			logEnabled := level == "debug" || level == "info" || level == "warning"
			if errors.Is(err, desktop.ErrDriverUnavailable) {
				if logEnabled {
					log.Printf("optional desktop skipped: %v", err)
				}
				return
			}
			app.Dispatch().Record("desktop_unavailable", "", false, started)
			if logEnabled {
				log.Printf("desktop startup failed: %v", err)
			}
		}
	}()
	return done
}

func (app *Application) notifyToolsListChanged() {
	if app.gateway != nil {
		app.gateway.NotifyToolsListChanged()
	}
}

func httpServer(base context.Context, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return base },
	}
}
