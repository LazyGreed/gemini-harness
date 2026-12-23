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
	"strconv"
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
	if err := config.WriteDefault(cfg, configPath, overwrite); err != nil {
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

// HasCredentials reports whether an initialized workspace already has persisted OAuth credentials on disk.
func HasCredentials(workspaceRoot string) bool {
	for _, rel := range []string{
		filepath.Join(".harness", "private", "go-oauth", "credentials.json"),
		filepath.Join(".harness", "private", "auth-credentials.json"),
	} {
		if info, err := os.Stat(filepath.Join(workspaceRoot, rel)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// ShowCredentials prints existing operator credential metadata (redacting secrets unless reveal is true).
// It never creates .harness directories, default config files, or fresh credentials.
func ShowCredentials(cfg config.Config, reveal bool, out io.Writer) error {
	if !HasCredentials(cfg.WorkspaceRoot) {
		return fmt.Errorf("no initialized credentials found under %s (run from an initialized workspace, pass --workspace-root DIR, or run 'gemini-harness init' first)", cfg.WorkspaceRoot)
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
	skipDesktop := noDesktop || cfg.DisableDesktop || !cfg.IsHostMode()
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
		"ok": ok, "runtime": "native", "execution_mode": string(cfg.ExecutionMode.Normalize()), "workspace_root": cfg.WorkspaceRoot,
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
		ExecutionMode:  string(cfg.ExecutionMode.Normalize()),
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
	if !cfg.IsHostMode() {
		return 1, errors.New(`desktop/CUA is unavailable in sandbox mode; use browser_cdp or switch to execution_mode = "host"`)
	}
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
		ExecutionMode:       string(cfg.ExecutionMode.Normalize()),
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
	jobList, _ := app.jobs.Call(ctx, "job_inspect", map[string]any{"tail_lines": 0})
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
	if snapshot, ok := jobList.(map[string]any); ok {
		if admission, ok := snapshot["admission"].(map[string]any); ok {
			stopError, _ := admission["error"].(string)
			data.JobsStopFailed = data.JobsStopFailed || stopError != ""
		}
	}
	data.Sections = append(data.Sections, app.permissionSection())
	gpu, gpuErr := app.jobs.Call(ctx, "gpu_status", nil)
	data.GPU, data.GPUState = gpuMetrics(gpu, gpuErr)
	return data
}

// DashboardActions returns the live control, telemetry, and settings callbacks exposed on the dashboard.
func (app *Application) DashboardActions() *dashboard.Actions {
	return &dashboard.Actions{
		UpdatePolicy:        app.UpdatePolicy,
		ReloadConfig:        app.ReloadConfig,
		BrowserBridge:       app.cdp.BridgeHandler(),
		BrowserBridgeStatus: func() any { return app.cdp.BridgeStatus() },
		ClearEmergencyStop: app.ClearEmergencyStop,
		JobControl: func(ctx context.Context, jobID, action string) (any, error) {
			if action == "resume_admission" {
				return app.ClearEmergencyStop(ctx)
			}
			return app.jobs.Call(ctx, "job_control", map[string]any{"job_id": jobID, "action": action})
		},
		JobLog: func(ctx context.Context, jobID string) (any, error) {
			return app.jobs.Call(ctx, "job_inspect", map[string]any{"job_id": jobID, "tail_lines": 200})
		},
		JobLogEx: func(ctx context.Context, req dashboard.JobLogRequest) (any, error) {
			args := map[string]any{
				"job_id":     req.JobID,
				"tail_lines": req.TailLines,
			}
			if req.Cursor != nil {
				args["cursor"] = *req.Cursor
			}
			return app.jobs.Call(ctx, "job_inspect", args)
		},
		ProjectRefresh: func(ctx context.Context, projectID string) (any, error) {
			return app.CallWorkflow(ctx, "project_manage", map[string]any{"action": "refresh", "project_id": projectID})
		},
		ProjectUpsert: func(ctx context.Context, payload map[string]any) (any, error) {
			args := map[string]any{"action": "upsert"}
			for _, k := range []string{"project_id", "name", "root_path", "repo_url"} {
				if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
					args[k] = strings.TrimSpace(v)
				}
			}
			return app.CallWorkflow(ctx, "project_manage", args)
		},
		ProjectDelete: func(ctx context.Context, projectID string) (any, error) {
			return app.CallWorkflow(ctx, "project_manage", map[string]any{"action": "delete", "project_id": projectID})
		},
		PiExtReload: func(ctx context.Context) (any, error) {
			if app.piext == nil {
				return nil, errors.New("pi extensions are disabled; enable enable_pi_extensions in Settings and restart")
			}
			if err := app.piext.Reload(ctx); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "status": app.piext.Status()}, nil
		},
		PiExtCompat: func(ctx context.Context, targetPath string) (any, error) {
			if strings.TrimSpace(targetPath) == "" {
				targetPath = "."
			}
			args := map[string]any{"action": "compat", "path": targetPath}
			return app.CallPiExt(ctx, "pi_extensions", args)
		},
		LightState:       app.dashboardLightState,
		Overview:         app.dashboardOverview,
		Projects:         app.dashboardProjects,
		Jobs:             app.dashboardJobs,
		Extensions:       app.dashboardExtensions,
		Connections:           app.dashboardConnections,
		TeamBoard:             app.dashboardTeamBoard,
		TeamBoardPost:         app.dashboardTeamBoardPost,
		TeamBoardRevokeClaim:  app.dashboardTeamBoardRevokeClaim,
		TeamBoardRevokeMember: app.dashboardTeamBoardRevokeMember,
		SettingsSnapshot:      app.SettingsSnapshot,
		SettingsPreview:  app.PreviewSettings,
		SettingsSave:     app.SaveSettings,
		SettingsReset:    app.ResetSettings,
	}
}

func (app *Application) dashboardLightState() map[string]any {
	cfg := app.Config()
	app.cfgMu.RLock()
	ver := app.version
	app.cfgMu.RUnlock()
	jobsRunning, jobsQueued := 0, 0
	admissionAccepting := true
	if app.jobs != nil {
		if jobList, err := app.jobs.Call(context.Background(), "job_inspect", map[string]any{"tail_lines": 0}); err == nil {
			for _, row := range routing.FirstRows(jobList, "jobs", 50) {
				switch row["status"] {
				case "running":
					jobsRunning++
				case "queued":
					jobsQueued++
				}
			}
			if snap, ok := jobList.(map[string]any); ok {
				if adm, ok := snap["admission"].(map[string]any); ok {
					if acc, ok := adm["accepting"].(bool); ok {
						admissionAccepting = acc
					}
				}
			}
		}
	}
	disp := app.Dispatch()
	stopped := disp != nil && disp.IsStopped()
	stopping := false
	if stopped {
		select {
		case <-disp.StoppedChan():
		default:
			stopping = true
		}
	}
	return map[string]any{
		"runtime":             "native",
		"execution_mode":      string(cfg.ExecutionMode.Normalize()),
		"version":             strings.TrimPrefix(ver, "v"),
		"uptime_sec":          int(time.Since(app.started).Seconds()),
		"jobs_running":        jobsRunning,
		"jobs_queued":         jobsQueued,
		"stopped":             stopped,
		"stopping":            stopping,
		"admission_accepting": admissionAccepting,
		"allow_git":           cfg.AllowGit,
		"allow_network":       cfg.AllowNetwork,
		"allow_gpu":           cfg.AllowGPU,
		"cdp_url":             cfg.CDPURL,
	}
}

func (app *Application) dashboardOverview(ctx context.Context) (any, error) {
	cfg := app.Config()
	app.cfgMu.RLock()
	ver := app.version
	app.cfgMu.RUnlock()

	health, _ := app.Health(ctx)
	telemetryRaw, telErr := app.jobs.Call(ctx, "gpu_status", nil)
	var telMap map[string]any
	if m, ok := telemetryRaw.(map[string]any); ok {
		telMap = m
	}
	load1, load5, load15, hasLoad := readLoadAvg()

	jobRaw, jobErr := app.jobs.Call(ctx, "job_inspect", map[string]any{"tail_lines": 0, "limit": 20})
	jobRows := routing.FirstRows(jobRaw, "jobs", 20)
	var admission map[string]any
	if jm, ok := jobRaw.(map[string]any); ok {
		if a, ok := jm["admission"].(map[string]any); ok {
			admission = a
		}
	}

	projRaw, projErr := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"})
	projRows := routing.FirstRows(projRaw, "projects", 30)

	diagnostics := make([]map[string]any, 0, 8)
	if d := app.Dispatch(); d != nil && d.IsStopped() {
		diagnostics = append(diagnostics, map[string]any{
			"level":  "danger",
			"title":  "Emergency stop is active",
			"detail": "Mutating operations and new jobs are halted. Inspect running state and clear emergency stop locally (or restart the daemon) when ready to recover.",
			"action": "jobs",
		})
	}
	if admission != nil && admission["accepting"] == false {
		detail := "Job admission is paused after a stop or admission block."
		if msg, _ := admission["error"].(string); msg != "" {
			detail = msg
		}
		diagnostics = append(diagnostics, map[string]any{
			"level":  "warning",
			"title":  "Job admission paused",
			"detail": detail,
			"action": "jobs",
		})
	}
	if telErr != nil {
		diagnostics = append(diagnostics, map[string]any{
			"level":  "warning",
			"title":  "Telemetry collector error",
			"detail": telErr.Error(),
		})
	}
	if jobErr != nil {
		diagnostics = append(diagnostics, map[string]any{
			"level":  "warning",
			"title":  "Job manager unavailable",
			"detail": jobErr.Error(),
		})
	}
	if projErr != nil {
		diagnostics = append(diagnostics, map[string]any{
			"level":  "warning",
			"title":  "Project registry unavailable",
			"detail": projErr.Error(),
		})
	}
	if app.piext != nil {
		st := app.piext.Status()
		var extErrs []string
		for _, e := range st.Extensions {
			if e.Error != "" {
				extErrs = append(extErrs, e.Name+": "+e.Error)
			}
		}
		if len(extErrs) > 0 {
			diagnostics = append(diagnostics, map[string]any{
				"level":  "warning",
				"title":  fmt.Sprintf("%d Pi extension load error(s)", len(extErrs)),
				"detail": extErrs[0],
				"action": "extensions",
			})
		} else if len(st.Warnings) > 0 {
			diagnostics = append(diagnostics, map[string]any{
				"level":  "warning",
				"title":  fmt.Sprintf("%d Pi extension warning(s)", len(st.Warnings)),
				"detail": st.Warnings[0].Message,
				"action": "extensions",
			})
		}
	}
	if len(diagnostics) == 0 {
		diagnostics = append(diagnostics, map[string]any{
			"level":  "ok",
			"title":  "All monitored subsystems nominal",
			"detail": fmt.Sprintf("Native Linux runtime active · %d registered project(s) · %d recent job(s).", len(projRows), len(jobRows)),
		})
	}

	hostTelemetry := map[string]any{}
	if telMap != nil {
		if h, ok := telMap["host"].(map[string]any); ok {
			for k, v := range h {
				hostTelemetry[k] = v
			}
		}
	}
	if hasLoad {
		hostTelemetry["load_1m"] = load1
		hostTelemetry["load_5m"] = load5
		hostTelemetry["load_15m"] = load15
	}

	return map[string]any{
		"ok":             true,
		"version":        strings.TrimPrefix(ver, "v"),
		"runtime":        "native",
		"execution_mode": string(cfg.ExecutionMode.Normalize()),
		"workspace_root": cfg.WorkspaceRoot,
		"uptime_sec":     int(time.Since(app.started).Seconds()),
		"health":         health,
		"policy": map[string]any{
			"allow_git":     cfg.AllowGit,
			"allow_network": cfg.AllowNetwork,
			"allow_gpu":     cfg.AllowGPU,
			"cdp_url":       cfg.CDPURL,
		},
		"host":        hostTelemetry,
		"gpu":         telMap,
		"jobs":        jobRows,
		"admission":   admission,
		"projects":    projRows,
		"diagnostics": diagnostics,
	}, nil
}

func (app *Application) dashboardProjects(ctx context.Context) (any, error) {
	projRaw, err := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"})
	if err != nil {
		return nil, err
	}
	rows := routing.FirstRows(projRaw, "projects", 50)
	jobRaw, _ := app.jobs.Call(ctx, "job_inspect", map[string]any{"tail_lines": 0, "limit": 200})
	allJobs := routing.FirstRows(jobRaw, "jobs", 200)
	workspaceRoot := app.Config().WorkspaceRoot

	enriched := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := map[string]any{}
		for k, v := range row {
			item[k] = v
		}
		rootPath, _ := row["root_path"].(string)
		projectID, _ := row["project_id"].(string)
		absRoot := resolveProjectAbsPath(workspaceRoot, rootPath)
		item["git"] = probeGitProject(ctx, absRoot)
		pJobs := make([]map[string]any, 0)
		for _, j := range allJobs {
			if jobBelongsToProject(j, projectID, workspaceRoot, absRoot) {
				pJobs = append(pJobs, j)
			}
		}
		item["jobs"] = pJobs
		enriched = append(enriched, item)
	}
	return map[string]any{
		"ok":             true,
		"workspace_root": workspaceRoot,
		"projects":       enriched,
	}, nil
}

func resolveProjectAbsPath(workspaceRoot, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(workspaceRoot) != "" {
		p = filepath.Join(workspaceRoot, p)
	}
	return filepath.Clean(p)
}

func jobBelongsToProject(job map[string]any, projectID, workspaceRoot, projectAbsRoot string) bool {
	if jpid, _ := job["project_id"].(string); jpid != "" {
		return jpid == projectID
	}
	if projectAbsRoot == "" {
		return false
	}
	cwd, _ := job["cwd"].(string)
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	absCWD := resolveProjectAbsPath(workspaceRoot, cwd)
	return absCWD == projectAbsRoot || strings.HasPrefix(absCWD, projectAbsRoot+string(filepath.Separator))
}

func (app *Application) dashboardJobs(ctx context.Context, statusFilter, projectID string, limit int) (any, error) {
	args := map[string]any{"tail_lines": 0, "limit": limit}
	if statusFilter != "" && statusFilter != "all" {
		args["status"] = statusFilter
	}
	if projectID != "" {
		args["project_id"] = projectID
	}
	raw, err := app.jobs.Call(ctx, "job_inspect", args)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ok": true}
	if m, ok := raw.(map[string]any); ok {
		for k, v := range m {
			out[k] = v
		}
	}
	return out, nil
}

func (app *Application) dashboardExtensions(ctx context.Context) (any, error) {
	cfg := app.Config()
	var piStatus piext.Status
	if app.piext != nil {
		piStatus = app.piext.Status()
	} else {
		piStatus = piext.Status{
			RuntimeMode: "disabled",
		}
	}
	var skills any
	var skillsErr string
	if res, err := app.CallWorkflow(ctx, "skill_manage", map[string]any{"action": "list"}); err == nil {
		skills = res
	} else {
		skillsErr = err.Error()
	}
	return map[string]any{
		"ok":           true,
		"enabled":      app.piext != nil,
		"config_paths": cfg.PiExtensionPaths,
		"pi":           piStatus,
		"skills":       skills,
		"skills_error": skillsErr,
	}, nil
}

func (app *Application) dashboardConnections(ctx context.Context) (any, error) {
	cfg := app.Config()
	mcpURL := fmt.Sprintf("http://%s:%d/mcp", cfg.Host, cfg.Port)
	if cfg.PublicURL != "" {
		mcpURL = strings.TrimRight(cfg.PublicURL, "/") + "/mcp"
	}
	cdpProbe := probeCDP(ctx, cfg.CDPURL)
	if app.cdp != nil {
		snapCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		snap := app.cdp.Snapshot(snapCtx)
		cancel()
		if snap.Bridge != nil {
			cdpProbe["bridge"] = snap.Bridge
		}
		if snap.Connected {
			cdpProbe["reachable"] = true
			cdpProbe["status"] = "connected"
			if snap.Protocol != "" {
				cdpProbe["protocol"] = snap.Protocol
			}
			if snap.Browser != "" {
				cdpProbe["browser"] = snap.Browser
			}
			if snap.URL != "" {
				cdpProbe["url"] = snap.URL
			}
		}
	}
	desktopStatus := map[string]any{
		"enabled": !cfg.DisableDesktop && cfg.IsHostMode() && app.desktop != nil,
		"display": cfg.DesktopDisplay,
		"status":  "disabled",
	}
	if !cfg.IsHostMode() {
		desktopStatus["status"] = "disabled_in_sandbox"
	} else if app.desktop != nil {
		if st, err := app.desktop.Call(ctx, "desktop_manage", map[string]any{"action": "status"}); err == nil {
			desktopStatus["status"] = "ready"
			desktopStatus["details"] = st
		} else {
			desktopStatus["status"] = "error"
			desktopStatus["error"] = err.Error()
		}
	}
	ptyActive := 0
	if app.pty != nil {
		for _, s := range app.pty.Snapshot() {
			if s.Running {
				ptyActive++
			}
		}
	}
	lspRunning := 0
	if app.lsp != nil {
		for _, s := range app.lsp.Snapshot() {
			if s.Running {
				lspRunning++
			}
		}
	}
	return map[string]any{
		"ok": true,
		"mcp": map[string]any{
			"endpoint":          mcpURL,
			"bind":              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
			"public_url":        cfg.PublicURL,
			"tool_mode":         cfg.ToolMode,
			"structured_output": cfg.StructuredOutput,
			"trust_cloudflare":  cfg.TrustCloudflare,
			"status":            "listening",
		},
		"oauth": map[string]any{
			"required":             true,
			"static_redirect_uris": cfg.StaticRedirectURIs,
			"metadata_paths": []string{
				"/.well-known/oauth-protected-resource",
				"/.well-known/oauth-authorization-server",
				GoogleConnectedAppsPath,
			},
			"identity_boundary": "Chats sharing an OAuth connection share its authenticated workspace identity.",
		},
		"cdp":     cdpProbe,
		"desktop": desktopStatus,
		"sessions": map[string]any{
			"pty_active":  ptyActive,
			"lsp_running": lspRunning,
		},
	}, nil
}

func readLoadAvg() (float64, float64, float64, bool) {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, 0, 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 3 {
		return 0, 0, 0, false
	}
	l1, err1 := strconv.ParseFloat(fields[0], 64)
	l5, err2 := strconv.ParseFloat(fields[1], 64)
	l15, err3 := strconv.ParseFloat(fields[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return l1, l5, l15, true
}

func probeCDP(ctx context.Context, cdpURL string) map[string]any {
	out := map[string]any{
		"url":       cdpURL,
		"reachable": false,
		"status":    "unconfigured",
	}
	trimmed := strings.TrimRight(strings.TrimSpace(cdpURL), "/")
	if trimmed == "" {
		return out
	}
	started := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, trimmed+"/json/version", nil)
	if err != nil {
		out["status"] = "invalid_url"
		out["error"] = err.Error()
		return out
	}
	resp, err := (&http.Client{Timeout: 1500 * time.Millisecond}).Do(req)
	out["latency_ms"] = time.Since(started).Milliseconds()
	if err != nil {
		out["status"] = "unreachable"
		out["error"] = err.Error()
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		out["status"] = "error"
		out["http_status"] = resp.StatusCode
		return out
	}
	var meta map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&meta); err == nil {
		out["browser"] = meta["Browser"]
		out["protocol_version"] = meta["Protocol-Version"]
	}
	out["reachable"] = true
	out["status"] = "connected"
	return out
}

func probeGitProject(ctx context.Context, rootPath string) map[string]any {
	out := map[string]any{"is_git": false}
	if strings.TrimSpace(rootPath) == "" {
		return out
	}
	gitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(gitCtx, "git", append([]string{"-C", rootPath}, args...)...)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil {
			return "", err
		}
		return strings.TrimSpace(stdout.String()), nil
	}
	branch, err := run("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return out
	}
	out["is_git"] = true
	out["branch"] = branch
	if head, err := run("rev-parse", "--short", "HEAD"); err == nil {
		out["commit"] = head
	}
	if porcelain, err := run("status", "--porcelain"); err == nil {
		if porcelain == "" {
			out["dirty"] = false
			out["changed_files"] = 0
		} else {
			lines := strings.Split(porcelain, "\n")
			out["dirty"] = true
			out["changed_files"] = len(lines)
		}
	}
	if wtRaw, err := run("worktree", "list", "--porcelain"); err == nil && wtRaw != "" {
		worktrees := make([]map[string]string, 0)
		var cur map[string]string
		for _, line := range strings.Split(wtRaw, "\n") {
			if strings.HasPrefix(line, "worktree ") {
				if cur != nil {
					worktrees = append(worktrees, cur)
				}
				cur = map[string]string{"path": strings.TrimPrefix(line, "worktree ")}
			} else if cur != nil && strings.HasPrefix(line, "branch ") {
				cur["branch"] = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
			} else if cur != nil && strings.HasPrefix(line, "HEAD ") {
				h := strings.TrimPrefix(line, "HEAD ")
				if len(h) > 7 {
					h = h[:7]
				}
				cur["head"] = h
			}
		}
		if cur != nil {
			worktrees = append(worktrees, cur)
		}
		out["worktrees"] = worktrees
	}
	return out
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
	modeDesc := "Bubblewrap sandbox (workspace-confined)."
	if cfg.IsHostMode() {
		modeDesc = "Native Linux host CLI."
	}
	desk := "Disabled."
	if !cfg.IsHostMode() {
		desk = "Disabled in sandbox mode (use browser_cdp)."
	} else if app.desktop != nil {
		desk = "Allowlisted operations on the native desktop."
	}
	return dashboard.Section{Title: "Permissions", Rows: []dashboard.Row{
		{Title: "Gateway", Detail: "OAuth authorization required. Chats using the same OAuth connection share its identity."},
		{Title: "Compute", Detail: modeDesc + " " + netDesc + " " + gitDesc + " " + gpuDesc},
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
