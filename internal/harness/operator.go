package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/routing"
)

// GoogleConnectedAppsPath is the well-known endpoint verified by Doctor.
const GoogleConnectedAppsPath = "/.well-known/google-connected-apps"

// HTTPCheck represents the outcome of one Doctor HTTP probe.
type HTTPCheck struct {
	OK     bool   `json:"ok"`
	Status int    `json:"status_code,omitempty"`
	Error  string `json:"error,omitempty"`
}

// PrintJSON writes value as indented JSON to out.
func PrintJSON(out io.Writer, value any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

// CommandResult converts err into a CLI exit code (0 or 1).
func CommandResult(err error) (int, error) {
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// InitWorkspace initializes the workspace state directory, config file, and operator OAuth credentials.
func InitWorkspace(cfg config.Config, configPath string, overwrite bool, out io.Writer) (int, error) {
	if err := config.EnsureStateDir(cfg); err != nil {
		return 1, err
	}
	if err := config.Write(cfg, configPath, overwrite); err != nil {
		return 1, err
	}
	creds, err := operatorCredentials(cfg)
	if err != nil {
		return 1, err
	}
	return CommandResult(PrintJSON(out, map[string]any{
		"ok": true, "workspace_root": cfg.WorkspaceRoot, "config_path": configPath, "runtime_dir": cfg.AppStateDir(),
		"auth": credentialSummary(creds, false),
	}))
}

func operatorCredentials(cfg config.Config) (map[string]string, error) {
	s, err := gateway.New(gateway.Config{
		Root:               cfg.WorkspaceRoot,
		PublicURL:          cfg.PublicURL,
		Hosts:              GatewayHosts(cfg),
		StaticRedirectURIs: cfg.StaticRedirectURIs,
	})
	if err != nil {
		return nil, err
	}
	creds, err := s.Credentials()
	return creds, errors.Join(err, s.Close())
}

func credentialSummary(creds map[string]string, reveal bool) map[string]any {
	selected := map[string]any{"ok": true}
	for _, key := range []string{"credentials_path", "oauth_state_path", "public_url", "mcp_url", "client_id", "created_at"} {
		if value, present := creds[key]; present {
			selected[key] = value
		}
	}
	for _, key := range []string{"client_secret", "operator_passphrase", "operator_bearer_token"} {
		if value, present := creds[key]; present {
			if reveal {
				selected[key] = value
			} else {
				selected[key] = "[redacted]"
			}
		}
	}
	return selected
}

// ShowCredentials prints operator credential metadata (redacting secrets unless reveal is true).
func ShowCredentials(cfg config.Config, reveal bool, out io.Writer) error {
	if err := config.EnsureStateDir(cfg); err != nil {
		return err
	}
	creds, err := operatorCredentials(cfg)
	if err != nil {
		return err
	}
	return PrintJSON(out, credentialSummary(creds, reveal))
}

// Doctor checks desktop and HTTP/OAuth health and prints a JSON diagnostic report.
func Doctor(ctx context.Context, cfg config.Config, public, noDesktop bool, out io.Writer) (int, error) {
	local := LocalURL(cfg)
	var bearer string
	if address, err := url.Parse(local); err == nil && config.IsLoopback(address.Hostname()) {
		if info, err := os.Stat(filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "go-oauth", "credentials.json")); err == nil && info.Mode().IsRegular() {
			if creds, err := operatorCredentials(cfg); err == nil {
				bearer = creds["operator_bearer_token"]
			}
		}
	}
	localChecks, localOK := probeHTTP(ctx, local, bearer)
	var publicHTTP any
	publicOK := true
	if public {
		var checks map[string]HTTPCheck
		checks, publicOK = probeHTTP(ctx, cfg.PublicURL, "")
		publicHTTP = map[string]any{"base_url": cfg.PublicURL, "checks": checks}
	}
	skipDesktop := noDesktop || cfg.DisableDesktop
	desktopOK := skipDesktop
	driver := map[string]any{"ok": false, "path": "", "skipped": true}
	var desk any = map[string]any{"skipped": true}
	if !skipDesktop {
		manager, err := NewDesktop(cfg)
		var path string
		if err == nil {
			path, err = manager.DriverPath()
		}
		driver = map[string]any{"ok": err == nil, "path": path}
		switch {
		case errors.Is(err, desktop.ErrDriverUnavailable) && localOK:
			desktopOK = true
			driver["skipped"], driver["reason"] = true, err.Error()
			desk = map[string]any{"skipped": true, "reason": "cua-driver is unavailable"}
		case err != nil:
			driver["error"] = err.Error()
			desk = map[string]any{"ok": false, "error": err.Error()}
		default:
			desk, err = manager.Call(ctx, "desktop_manage", map[string]any{"action": "status"})
			if values, ok := desk.(map[string]any); ok {
				desktopOK = values["running"] == true
				if details, ok := values["doctor"].(map[string]any); ok {
					desktopOK = desktopOK && details["ok"] != false
				}
				if !desktopOK {
					values["error"] = "desktop is unavailable; check the server startup log and the driver's embedded CLI and Unix socket compatibility"
				}
			}
			if err != nil {
				desk = map[string]any{"ok": false, "error": err.Error()}
			}
		}
	}
	ok := desktopOK && localOK && publicOK
	err := PrintJSON(out, map[string]any{
		"ok": ok, "runtime": "native", "workspace_root": cfg.WorkspaceRoot,
		"cua_driver": driver, "desktop": desk,
		"local_http": map[string]any{"base_url": local, "checks": localChecks}, "public_http": publicHTTP,
	})
	if !ok {
		return 1, err
	}
	return CommandResult(err)
}

// PiRuntimeCheck reports available JavaScript/TypeScript runtimes for Pi extension sidecars.
type PiRuntimeCheck struct {
	Available bool   `json:"available"`
	Selected  string `json:"selected,omitempty"`
	BunPath   string `json:"bun_path,omitempty"`
	NodePath  string `json:"node_path,omitempty"`
}

// PiTierSummary aggregates Tier 1/2/3 compatibility and extension load counts.
type PiTierSummary struct {
	Tier1Supported   int `json:"tier1_supported"`
	Tier2Supported   int `json:"tier2_supported"`
	Tier2Degraded    int `json:"tier2_degraded"`
	Tier3Unsupported int `json:"tier3_unsupported"`
	LoadedExtensions int `json:"loaded_extensions"`
	FailedExtensions int `json:"failed_extensions"`
}

// PiPackageDiagnostic pairs a discovered Pi package with its static Tier 1/2/3 compatibility report.
type PiPackageDiagnostic struct {
	Info        piext.PackageInfo   `json:"info"`
	Compat      *piext.CompatReport `json:"compat,omitempty"`
	TierSummary PiTierSummary       `json:"tier_summary"`
	Error       string              `json:"error,omitempty"`
}

// PiDoctorReport is the structured output of `gemini-harness doctor --pi`.
type PiDoctorReport struct {
	OK              bool                    `json:"ok"`
	Runtime         string                  `json:"runtime,omitempty"`
	RuntimeDetails  PiRuntimeCheck          `json:"runtime_details"`
	WorkspaceRoot   string                  `json:"workspace_root"`
	EnabledInConfig bool                    `json:"enabled_in_config"`
	Packages        []PiPackageDiagnostic   `json:"packages"`
	Extensions      []piext.ExtensionStatus `json:"extensions"`
	Tools           []piext.ToolSpec        `json:"tools,omitempty"`
	Commands        []piext.CommandSpec     `json:"commands,omitempty"`
	Skills          []piext.SkillInfo       `json:"skills,omitempty"`
	Warnings        []piext.HookWarning     `json:"warnings,omitempty"`
	TierSummary     PiTierSummary           `json:"tier_summary"`
	Error           string                  `json:"error,omitempty"`
}

// RunPiDoctor runs a built-in Pi extension/package compatibility pre-flight check
// using internal/piext without requiring a running MCP server.
func RunPiDoctor(ctx context.Context, cfg config.Config) (PiDoctorReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bunPath, _ := exec.LookPath("bun")
	nodePath, _ := exec.LookPath("node")
	report := PiDoctorReport{
		WorkspaceRoot:   cfg.WorkspaceRoot,
		EnabledInConfig: cfg.EnablePiExtensions,
		RuntimeDetails: PiRuntimeCheck{
			BunPath:  bunPath,
			NodePath: nodePath,
		},
		Packages:   []PiPackageDiagnostic{},
		Extensions: []piext.ExtensionStatus{},
	}

	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:  cfg.WorkspaceRoot,
		ExtensionPaths: cfg.PiExtensionPaths,
		ExecutionMode:  piext.ExecutionHost,
	})
	if err != nil {
		return report, fmt.Errorf("init piext manager: %w", err)
	}
	defer func() { _ = mgr.Close() }()

	pkgs, err := mgr.ListPackages()
	if err != nil {
		return report, fmt.Errorf("list pi packages: %w", err)
	}
	pkgs = appendConfiguredPiPackages(pkgs, cfg.WorkspaceRoot, cfg.PiExtensionPaths)

	allPackagesCompat := true
	for _, pkg := range pkgs {
		diag := PiPackageDiagnostic{Info: pkg}
		compat, compatErr := piext.VerifyPackageCompat(ctx, pkg.Path)
		if compatErr != nil {
			diag.Error = compatErr.Error()
			allPackagesCompat = false
		} else {
			diag.Compat = compat
			diag.TierSummary = summarizeCompatTiers(compat)
			report.TierSummary.Tier1Supported += diag.TierSummary.Tier1Supported
			report.TierSummary.Tier2Supported += diag.TierSummary.Tier2Supported
			report.TierSummary.Tier2Degraded += diag.TierSummary.Tier2Degraded
			report.TierSummary.Tier3Unsupported += diag.TierSummary.Tier3Unsupported
			if !compat.Compatible {
				allPackagesCompat = false
			}
		}
		report.Packages = append(report.Packages, diag)
	}

	reloadCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if reloadErr := mgr.Reload(reloadCtx); reloadErr != nil {
		report.Error = reloadErr.Error()
	}

	st := mgr.Status()
	selectedRuntime := strings.TrimSpace(st.Runtime)
	if selectedRuntime == "" {
		switch {
		case bunPath != "":
			selectedRuntime = "bun"
		case nodePath != "":
			selectedRuntime = "node"
		}
	}
	report.Runtime = selectedRuntime
	report.RuntimeDetails.Selected = selectedRuntime
	report.RuntimeDetails.Available = selectedRuntime != ""

	if len(st.Extensions) > 0 {
		report.Extensions = st.Extensions
	}
	report.Tools = st.Tools
	report.Commands = st.Commands
	report.Skills = st.Skills
	report.Warnings = st.Warnings

	for _, ext := range st.Extensions {
		if ext.Status == piext.StatusLoaded {
			report.TierSummary.LoadedExtensions++
		} else {
			report.TierSummary.FailedExtensions++
		}
	}
	for _, w := range st.Warnings {
		switch w.Tier {
		case 3:
			report.TierSummary.Tier3Unsupported++
		case 2:
			report.TierSummary.Tier2Degraded++
		}
	}

	report.OK = report.RuntimeDetails.Available &&
		report.Error == "" &&
		report.TierSummary.FailedExtensions == 0 &&
		allPackagesCompat
	return report, nil
}

// DoctorPi runs the Pi compatibility pre-flight check and prints a JSON diagnostic report.
func DoctorPi(ctx context.Context, cfg config.Config, out io.Writer) (int, error) {
	report, err := RunPiDoctor(ctx, cfg)
	if err != nil {
		return 1, err
	}
	printErr := PrintJSON(out, report)
	if !report.OK {
		return 1, printErr
	}
	return CommandResult(printErr)
}

func summarizeCompatTiers(compat *piext.CompatReport) PiTierSummary {
	var summary PiTierSummary
	if compat == nil {
		return summary
	}
	for _, check := range compat.Checks {
		switch {
		case check.Status == piext.CapabilityUnsupported || check.Tier == 3:
			summary.Tier3Unsupported++
		case check.Status == piext.CapabilityDegraded:
			summary.Tier2Degraded++
		case check.Tier == 2:
			summary.Tier2Supported++
		default:
			summary.Tier1Supported++
		}
	}
	return summary
}

func appendConfiguredPiPackages(existing []piext.PackageInfo, workspaceRoot string, configured []string) []piext.PackageInfo {
	seen := make(map[string]struct{}, len(existing))
	for _, pkg := range existing {
		if abs, err := filepath.Abs(pkg.Path); err == nil {
			seen[abs] = struct{}{}
		}
	}
	home, _ := os.UserHomeDir()
	out := append([]piext.PackageInfo(nil), existing...)
	for _, raw := range configured {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "~/") && home != "" {
			p = filepath.Join(home, p[2:])
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(workspaceRoot, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil {
			continue
		}
		pkgDir := abs
		if !info.IsDir() {
			if filepath.Base(abs) != "package.json" {
				continue
			}
			pkgDir = filepath.Dir(abs)
		}
		if _, exists := seen[pkgDir]; exists {
			continue
		}
		seen[pkgDir] = struct{}{}
		out = append(out, piext.PackageInfo{
			Name:   filepath.Base(pkgDir),
			Source: raw,
			Kind:   piext.PackageKindLocal,
			Scope:  "config",
			Path:   pkgDir,
		})
	}
	return out
}

func probeHTTP(ctx context.Context, base, bearer string) (map[string]HTTPCheck, bool) {
	base = strings.TrimRight(base, "/")
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	checks := make(map[string]HTTPCheck)
	all := true
	probe := func(label, method, path string, body []byte, token string, expect int) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		res := HTTPCheck{}
		if err == nil {
			if method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			var resp *http.Response
			resp, err = client.Do(req)
			if err == nil {
				defer resp.Body.Close()
				res.Status = resp.StatusCode
				if path == GoogleConnectedAppsPath {
					res.OK = GoogleMetadataOK(resp)
				} else {
					res.OK = resp.StatusCode == expect && (expect != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != "")
				}
				if res.OK && token != "" {
					var reply struct {
						Result json.RawMessage `json:"result"`
					}
					res.OK = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply) == nil && len(reply.Result) > 0
				}
			}
		}
		if err != nil {
			res.Error = err.Error()
		}
		checks[label] = res
		all = all && res.OK
	}
	for _, path := range []string{"/healthz", "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", GoogleConnectedAppsPath} {
		probe(path, http.MethodGet, path, nil, "", http.StatusOK)
	}
	init := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"gemini-harness-doctor","version":"1"}}}`)
	probe("/mcp (unauth)", http.MethodPost, "/mcp", init, "", http.StatusUnauthorized)
	if bearer != "" {
		probe("/mcp (auth initialize)", http.MethodPost, "/mcp", init, bearer, http.StatusOK)
	}
	return checks, all
}

// GoogleMetadataOK validates the /.well-known/google-connected-apps HTTP response.
func GoogleMetadataOK(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return false
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "application/json" {
		return false
	}
	const maxMetadata = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	var metadata map[string]json.RawMessage
	if err != nil || len(body) > maxMetadata || json.Unmarshal(body, &metadata) != nil || metadata == nil {
		return false
	}
	if resp.StatusCode == http.StatusOK {
		return metadata["error"] == nil
	}
	var code string
	return len(metadata) == 1 && json.Unmarshal(metadata["error"], &code) == nil && code == "not_configured"
}

// NewDesktop initializes a desktop.Manager using cfg.
func NewDesktop(cfg config.Config) (*desktop.Manager, error) {
	socket := cfg.SocketPath()
	legacySocket := filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "desktop-ipc", "cua-driver.sock")
	if socket == "" || filepath.Clean(socket) == legacySocket {
		socket = filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "desktop-go-ipc", "cua.sock")
	}
	return desktop.New(desktop.Config{
		Root: cfg.WorkspaceRoot, Display: cfg.DesktopDisplay, Resolution: cfg.DesktopResolution,
		ImageMode: cfg.CuaImageMode, SocketPath: socket, JPEGQuality: cfg.CuaJPEGQuality, MaxImageWidth: cfg.CuaMaxImageWidth,
	})
}

// DisplayAction translates CLI desktop subcommands to desktop_manage action names.
func DisplayAction(action string) (string, error) {
	switch action {
	case "status", "start", "stop", "restart":
		return action, nil
	case "launch-browser":
		return strings.ReplaceAll(action, "-", "_"), nil
	default:
		return "", fmt.Errorf("unknown desktop action %q", action)
	}
}

// DesktopCommand runs a CLI desktop lifecycle command and writes JSON to out.
func DesktopCommand(ctx context.Context, cfg config.Config, action, target string, out io.Writer) (int, error) {
	action, err := DisplayAction(action)
	if err != nil {
		return 2, err
	}
	if err := config.EnsureStateDir(cfg); err != nil {
		return 1, err
	}
	manager, err := NewDesktop(cfg)
	if err != nil {
		return 1, err
	}
	args := map[string]any{"action": action}
	if action == "launch_browser" {
		args["url"] = target
	}
	value, err := manager.Call(ctx, "desktop_manage", args)
	if err != nil {
		return 1, err
	}
	return CommandResult(PrintJSON(out, value))
}

// DashboardData builds the Control Center snapshot from live subsystem state.
func (app *Application) DashboardData(ctx context.Context) dashboard.Data {
	cfg := app.Config()
	app.cfgMu.RLock()
	ver := app.version
	app.cfgMu.RUnlock()
	data := dashboard.Data{
		JobsStopFailed:      app.jobsStopFailed.Load(),
		Version:             strings.TrimPrefix(ver, "v"),
		WorkspaceRoot:       cfg.WorkspaceRoot,
		AllowGit:            cfg.AllowGit,
		AllowNetwork:        cfg.AllowNetwork,
		AllowGPU:            cfg.AllowGPU,
		CDPURL:              cfg.CDPURL,
		UptimeSec:           int(time.Since(app.started).Seconds()),
		PiExtensionsEnabled: app.piext != nil,
	}
	if app.piext != nil {
		data.PiExt = app.piext.Status()
	}
	if projRes, err := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"}); err == nil {
		for _, row := range routing.FirstRows(projRes, "projects", 30) {
			data.Projects = append(data.Projects, dashboard.Project{
				ID:       fieldText(row, "project_id"),
				Name:     fieldText(row, "name"),
				RootPath: fieldText(row, "root_path"),
				RepoURL:  fieldText(row, "repo_url"),
			})
		}
	}
	tasks, taskErr := app.workflow.Call(ctx, "task_manage", map[string]any{"action": "list"})
	taskRows := routing.FirstRows(tasks, "tasks", 20)
	sessions := dashboard.Section{Title: "Sessions", State: "MCP uses stateless HTTP."}
	for _, row := range taskRows {
		if id, _ := row["session_id"].(string); id != "" {
			sessions.Rows = append(sessions.Rows, dashboard.Row{Title: clippedText(id), Detail: fieldText(row, "status")})
		}
	}
	workerEvents, err := app.workflow.Call(ctx, "worker_manage", map[string]any{"action": "poll", "limit": 1})
	if sample, ok := workerEvents.(map[string]any); ok && err == nil {
		if latest, ok := sample["latest_cursor"].(float64); ok {
			workerEvents, _ = app.workflow.Call(ctx, "worker_manage", map[string]any{"action": "poll", "cursor": max(0, latest-50), "limit": 50})
		}
	}
	events := routing.FirstRows(workerEvents, "events", 50)
	seen := make(map[string]bool)
	for i := len(events) - 1; i >= 0 && len(seen) < 10; i-- {
		id := fieldText(events[i], "session_id")
		if id != "" && !seen[id] {
			seen[id] = true
			sessions.Rows = append(sessions.Rows, dashboard.Row{Title: id, Detail: "Worker · " + fieldText(events[i], "status")})
		}
	}
	if taskErr != nil {
		sessions.State += " Task sessions unavailable."
	} else if len(sessions.Rows) == 0 {
		sessions.State += " No task sessions yet."
	}
	data.Sections = append(data.Sections, sessions, listSection("Tasks", "No tasks yet.", taskRows, taskErr, "title"))
	jobList, jobErr := app.jobs.Call(ctx, "job_inspect", map[string]any{"tail_lines": 0})
	jobRows := routing.FirstRows(jobList, "jobs", 20)
	for _, row := range jobRows {
		pid := 0
		if n, ok := telemetryNumber(row["pid"]); ok {
			pid = int(n)
		}
		data.Jobs = append(data.Jobs, dashboard.Job{
			ID:     fieldText(row, "id"),
			Name:   fieldText(row, "name"),
			Status: fieldText(row, "status"),
			PID:    pid,
		})
	}
	jobSection := listSection("Jobs", "No jobs yet.", jobRows, jobErr, "name")
	if snapshot, ok := jobList.(map[string]any); ok {
		if admission, ok := snapshot["admission"].(map[string]any); ok {
			stopError, _ := admission["error"].(string)
			data.JobsStopFailed = data.JobsStopFailed || stopError != ""
			if admission["accepting"] == false {
				jobSection.State = "Job admission is paused. After inspecting jobs, restart with gemini-harness serve --reset-job-stop to resume admission."
			}
		}
	}
	data.Sections = append(data.Sections, jobSection)
	data.Sections = append(data.Sections, app.permissionSection())
	gpu, gpuErr := app.jobs.Call(ctx, "gpu_status", nil)
	data.GPU, data.GPUState = gpuMetrics(gpu, gpuErr)
	return data
}

// DashboardActions returns the live control callbacks exposed on the dashboard.
func (app *Application) DashboardActions() *dashboard.Actions {
	return &dashboard.Actions{
		UpdatePolicy: app.UpdatePolicy,
		ReloadConfig: app.ReloadConfig,
		JobControl: func(ctx context.Context, jobID, action string) (any, error) {
			return app.jobs.Call(ctx, "job_control", map[string]any{"job_id": jobID, "action": action})
		},
		JobLog: func(ctx context.Context, jobID string) (any, error) {
			return app.jobs.Call(ctx, "job_inspect", map[string]any{"job_id": jobID, "tail_lines": 120})
		},
		ProjectRefresh: func(ctx context.Context, projectID string) (any, error) {
			return app.CallWorkflow(ctx, "project_manage", map[string]any{"action": "refresh", "project_id": projectID})
		},
		PiExtReload: func(ctx context.Context) (any, error) {
			if app.piext == nil {
				return nil, errors.New("pi extensions are disabled; set enable_pi_extensions = true in config.toml")
			}
			if err := app.piext.Reload(ctx); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "status": app.piext.Status()}, nil
		},
		LightState: app.dashboardLightState,
	}
}

func (app *Application) dashboardLightState() map[string]any {
	jobsRunning := 0
	if app.jobs != nil {
		if jobList, err := app.jobs.Call(context.Background(), "job_inspect", map[string]any{"tail_lines": 0}); err == nil {
			for _, row := range routing.FirstRows(jobList, "jobs", 30) {
				if row["status"] == "running" {
					jobsRunning++
				}
			}
		}
	}
	return map[string]any{
		"runtime":      "native",
		"uptime_sec":   int(time.Since(app.started).Seconds()),
		"jobs_running": jobsRunning,
		"stopped":      app.dispatch != nil && app.dispatch.IsStopped(),
	}
}

func (app *Application) permissionSection() dashboard.Section {
	cfg := app.Config()
	netDesc := "Network disabled."
	if cfg.AllowNetwork {
		netDesc = "Network enabled."
	}
	gitDesc := ".git masked."
	if cfg.AllowGit {
		gitDesc = ".git exposed."
	}
	gpuDesc := "GPU disabled."
	if cfg.AllowGPU {
		gpuDesc = "GPU enabled."
	}
	desk := "Disabled."
	if app.desktop != nil {
		desk = "Allowlisted operations on the native desktop."
	}
	return dashboard.Section{Title: "Permissions", Rows: []dashboard.Row{
		{Title: "Gateway", Detail: "OAuth authorization required. Chats using the same OAuth connection share its identity."},
		{Title: "Compute", Detail: "Native Linux runtime. " + netDesc + " " + gitDesc + " " + gpuDesc},
		{Title: "PTY / LSP", Detail: "Workspace-confined interactive terminals and local language servers."},
		{Title: "CDP", Detail: "Loopback Chrome DevTools bridge (" + cfg.CDPURL + ")."},
		{Title: "Desktop", Detail: desk},
	}}
}

func listSection(title, empty string, rows []map[string]any, err error, nameKey string) dashboard.Section {
	section := dashboard.Section{Title: title}
	switch {
	case err != nil:
		section.State = "Unavailable."
	case len(rows) == 0:
		section.State = empty
	default:
		for _, row := range rows {
			name := fieldText(row, nameKey)
			if name == "" {
				name = fieldText(row, "id")
			}
			section.Rows = append(section.Rows, dashboard.Row{Title: name, Detail: fieldText(row, "status")})
		}
	}
	return section
}

func fieldText(row map[string]any, key string) string {
	value, _ := row[key].(string)
	return clippedText(value)
}

func clippedText(value string) string {
	if len(value) > 160 {
		return strings.ToValidUTF8(value[:160], "") + "…"
	}
	return value
}

func gpuMetrics(result any, err error) ([]dashboard.Metric, string) {
	rows := routing.FirstRows(result, "gpus", 16)
	if err != nil || len(rows) == 0 {
		return nil, "GPU telemetry unavailable."
	}
	metrics := make([]dashboard.Metric, 0, 2*len(rows))
	var unavailable bool
	for _, row := range rows {
		name := fieldText(row, "name")
		util, hasUtil := telemetryNumber(row["utilization_gpu_pct"])
		if hasUtil && util >= 0 && util <= 100 {
			metrics = append(metrics, dashboard.Metric{Name: name + " utilization", Value: util, Max: 100, Text: fmt.Sprintf("%g%%", util)})
		} else {
			unavailable = true
		}
		used, hasUsed := telemetryNumber(row["memory_used_mb"])
		total, hasTotal := telemetryNumber(row["memory_total_mb"])
		if hasUsed && hasTotal && total > 0 && used >= 0 && used <= total {
			metrics = append(metrics, dashboard.Metric{Name: name + " VRAM", Value: used, Max: total, Text: fmt.Sprintf("%g / %g MiB", used, total)})
		} else {
			unavailable = true
		}
	}
	if unavailable {
		return metrics, "Some GPU measurements are unavailable."
	}
	return metrics, ""
}

func telemetryNumber(value any) (float64, bool) {
	switch n := value.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}
