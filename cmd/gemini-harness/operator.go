package main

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
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/release"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

var workspaceResources = []gateway.Resource{
	{URI: "harness://workspace/agents", Name: "Workspace instructions", MIMEType: "text/markdown"},
	{URI: "harness://workflow/v2", Name: "Quintet Workflow v2 contract (adaptive low-ceremony)", MIMEType: "text/markdown"},
	{URI: "harness://tasks", Name: "Workspace projects, tasks and jobs", MIMEType: "application/json"},
}

func (app *application) readResource(ctx context.Context, uri string) (string, error) {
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
			"projects": firstRows(projects, "projects", 50), "tasks": firstRows(tasks, "tasks", 50), "jobs": firstRows(jobs, "jobs", 30),
		})
		return string(body), err
	}
	filename := map[string]string{
		"harness://workspace/agents": "AGENTS.md",
	}[uri]
	if filename == "" {
		return "", errors.New("unknown resource")
	}
	root, err := os.OpenRoot(app.cfg.WorkspaceRoot)
	if err != nil {
		return "", err
	}
	defer root.Close()
	file, err := root.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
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

func initWorkspace(cfg config, configPath string, overwrite bool, out io.Writer) (int, error) {
	if err := ensureStateDir(cfg); err != nil {
		return 1, err
	}
	if err := writeConfig(cfg, configPath, overwrite); err != nil {
		return 1, err
	}
	creds, err := operatorCredentials(cfg)
	if err != nil {
		return 1, err
	}
	return commandResult(printJSON(out, map[string]any{
		"ok": true, "workspace_root": cfg.WorkspaceRoot, "config_path": configPath, "runtime_dir": cfg.appStateDir(),
		"auth": credentialSummary(creds, false),
	}))
}

func operatorCredentials(cfg config) (map[string]string, error) {
	s, err := gateway.New(gateway.Config{Root: cfg.WorkspaceRoot, PublicURL: cfg.PublicURL, Hosts: gatewayHosts(cfg), StaticRedirectURIs: cfg.StaticRedirectURIs})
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

func showCredentials(cfg config, reveal bool, out io.Writer) error {
	if err := ensureStateDir(cfg); err != nil {
		return err
	}
	creds, err := operatorCredentials(cfg)
	if err != nil {
		return err
	}
	return printJSON(out, credentialSummary(creds, reveal))
}

type httpCheck struct {
	OK     bool   `json:"ok"`
	Status int    `json:"status_code,omitempty"`
	Error  string `json:"error,omitempty"`
}

func doctor(ctx context.Context, cfg config, public, noDesktop bool, out io.Writer) (int, error) {
	bwrap, bwrapErr := exec.LookPath("bwrap")
	systemd, systemdErr := exec.LookPath("systemd-run")
	local := localURL(cfg)
	var bearer string
	if address, err := url.Parse(local); err == nil && isLoopback(address.Hostname()) {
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
		var checks map[string]httpCheck
		checks, publicOK = probeHTTP(ctx, cfg.PublicURL, "")
		publicHTTP = map[string]any{"base_url": cfg.PublicURL, "checks": checks}
	}
	skipDesktop := noDesktop || cfg.DisableDesktop
	desktopOK := skipDesktop
	driver := map[string]any{"ok": false, "path": "", "skipped": true}
	var desk any = map[string]any{"skipped": true}
	if !skipDesktop {
		manager, err := newDesktop(cfg)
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
	hostMode := cfg.ExecutionMode == "host"
	ok := (hostMode || bwrapErr == nil) && desktopOK && localOK && publicOK
	err := printJSON(out, map[string]any{
		"ok": ok, "execution_mode": cfg.ExecutionMode, "workspace_root": cfg.WorkspaceRoot,
		"bwrap":       map[string]any{"ok": hostMode || bwrapErr == nil, "available": bwrapErr == nil, "required": !hostMode, "path": bwrap},
		"systemd_run": map[string]any{"available": systemdErr == nil, "path": systemd},
		"cua_driver":  driver, "desktop": desk,
		"local_http": map[string]any{"base_url": local, "checks": localChecks}, "public_http": publicHTTP,
	})
	if !ok {
		return 1, err
	}
	return commandResult(err)
}

const googleConnectedAppsPath = "/.well-known/google-connected-apps"

func probeHTTP(ctx context.Context, base, bearer string) (map[string]httpCheck, bool) {
	base = strings.TrimRight(base, "/")
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	checks := make(map[string]httpCheck)
	all := true
	probe := func(label, method, path string, body []byte, token string, expect int) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		res := httpCheck{}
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
				if path == googleConnectedAppsPath {
					res.OK = googleMetadataOK(resp)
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
	for _, path := range []string{"/healthz", "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", googleConnectedAppsPath} {
		probe(path, http.MethodGet, path, nil, "", http.StatusOK)
	}
	init := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"gemini-harness-doctor","version":"1"}}}`)
	probe("/mcp (unauth)", http.MethodPost, "/mcp", init, "", http.StatusUnauthorized)
	if bearer != "" {
		probe("/mcp (auth initialize)", http.MethodPost, "/mcp", init, bearer, http.StatusOK)
	}
	return checks, all
}

func googleMetadataOK(resp *http.Response) bool {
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

func firstRows(result any, key string, maxRows int) []map[string]any {
	object, _ := result.(map[string]any)
	switch rows := object[key].(type) {
	case []map[string]any:
		return rows[:min(maxRows, len(rows))]
	case []any:
		limit := min(maxRows, len(rows))
		out := make([]map[string]any, 0, limit)
		for _, row := range rows[:limit] {
			if item, ok := row.(map[string]any); ok {
				out = append(out, item)
			}
		}
		return out
	default:
		return []map[string]any{}
	}
}

func (app *application) dashboardData(ctx context.Context) dashboardData {
	cfg := app.currentConfig()
	data := dashboardData{
		JobsStopFailed:      app.jobsStopFailed.Load(),
		Version:             release.Version,
		WorkspaceRoot:       cfg.WorkspaceRoot,
		ExecutionMode:       cfg.ExecutionMode,
		AllowGit:            cfg.AllowGit,
		AllowNetwork:        cfg.AllowNetwork,
		AllowGPU:            cfg.AllowGPU,
		CDPURL:              cfg.CDPURL,
		UptimeSec:           int(time.Since(app.started).Seconds()),
		PiExtensionsEnabled: app.piext != nil,
	}
	if data.ExecutionMode == "" {
		data.ExecutionMode = "sandbox"
	}
	if app.pty != nil {
		data.PTYSessions = app.pty.Snapshot()
	}
	if app.lsp != nil {
		data.LSPServers = app.lsp.Snapshot()
	}
	if app.cdp != nil {
		cdpCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		data.CDP = app.cdp.Snapshot(cdpCtx)
		cancel()
	}
	if app.checkpoint != nil {
		if cps, err := app.checkpoint.List(); err == nil {
			data.Checkpoints = cps
		}
	}
	if app.swarm != nil {
		data.SwarmAgents = app.swarm.Snapshot("")
		data.SwarmMailbox = app.swarm.ReadMailbox("", "", 15)
	}
	if app.piext != nil {
		data.PiExt = app.piext.Status()
	}
	projRes, _ := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"})
	for _, row := range firstRows(projRes, "projects", 30) {
		data.Projects = append(data.Projects, dashboardProject{
			ID:       fieldText(row, "project_id"),
			Name:     fieldText(row, "name"),
			RootPath: fieldText(row, "root_path"),
			RepoURL:  fieldText(row, "repo_url"),
		})
	}
	tasks, taskErr := app.workflow.Call(ctx, "task_manage", map[string]any{"action": "list"})
	taskRows := firstRows(tasks, "tasks", 20)
	sessions := dashboardSection{Title: "Sessions", State: "MCP uses stateless HTTP."}
	for _, row := range taskRows {
		if id, _ := row["session_id"].(string); id != "" {
			sessions.Rows = append(sessions.Rows, dashboardRow{Title: clippedText(id), Detail: fieldText(row, "status")})
		}
	}
	workerEvents, err := app.workflow.Call(ctx, "worker_manage", map[string]any{"action": "poll", "limit": 1})
	if sample, ok := workerEvents.(map[string]any); ok && err == nil {
		if latest, ok := sample["latest_cursor"].(float64); ok {
			workerEvents, _ = app.workflow.Call(ctx, "worker_manage", map[string]any{"action": "poll", "cursor": max(0, latest-50), "limit": 50})
		}
	}
	events := firstRows(workerEvents, "events", 50)
	seen := make(map[string]bool)
	for i := len(events) - 1; i >= 0 && len(seen) < 10; i-- {
		id := fieldText(events[i], "session_id")
		if id != "" && !seen[id] {
			seen[id] = true
			sessions.Rows = append(sessions.Rows, dashboardRow{Title: id, Detail: "Worker · " + fieldText(events[i], "status")})
		}
	}
	if taskErr != nil {
		sessions.State += " Task sessions unavailable."
	} else if len(sessions.Rows) == 0 {
		sessions.State += " No task sessions yet."
	}
	data.Sections = append(data.Sections, sessions, listSection("Tasks", "No tasks yet.", taskRows, taskErr, "title"))
	jobList, jobErr := app.jobs.Call(ctx, "job_inspect", map[string]any{"tail_lines": 0})
	jobRows := firstRows(jobList, "jobs", 20)
	for _, row := range jobRows {
		pid := 0
		if n, ok := telemetryNumber(row["pid"]); ok {
			pid = int(n)
		}
		data.Jobs = append(data.Jobs, dashboardJob{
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
	logs, err := app.dispatch.audit.recent(60)
	data.AuditErr = err != nil
	for _, row := range logs {
		switch row.Event {
		case "tool_request", "operation":
			if _, known := app.dispatch.catalog[row.Tool]; !known {
				if _, known := app.dispatch.published[row.Tool]; !known {
					row.Tool = ""
				}
			}
			data.Audit = append(data.Audit, row)
		case "server_start", "server_shutdown", "desktop_unavailable", "emergency_stop", "stop_error", "job_stop_error", "config_reload", "config_reload_error", "policy_update":
			data.Events = append(data.Events, row)
		}
	}
	return data
}

func (app *application) dashboardActions() *dashboardActions {
	return &dashboardActions{
		updatePolicy: app.updatePolicy,
		reloadConfig: app.reloadConfig,
		ptyOpen: func(ctx context.Context, command, cwd, name string) (any, error) {
			return app.pty.Call(ctx, "pty_session", map[string]any{"action": "open", "command": command, "cwd": cwd, "name": name})
		},
		ptyWrite: func(ctx context.Context, id, input, signal string, newline bool) (any, error) {
			args := map[string]any{"action": "write", "session_id": id, "input": input, "append_newline": newline}
			if signal != "" {
				args["signal"] = signal
			}
			return app.pty.Call(ctx, "pty_session", args)
		},
		ptyTail: func(id string) (string, any, error) {
			text, info, err := app.pty.ReadTail(id, 32768, true)
			return text, info, err
		},
		ptyClose: func(ctx context.Context, id string) (any, error) {
			return app.pty.Call(ctx, "pty_session", map[string]any{"action": "close", "session_id": id})
		},
		lspStop: func(lang string) int {
			return app.lsp.StopLanguage(lang)
		},
		cdpNavigate: func(ctx context.Context, targetID, targetURL string) (any, error) {
			return app.cdp.Call(ctx, "browser_cdp", map[string]any{"action": "navigate", "target_id": targetID, "url": targetURL})
		},
		jobControl: func(ctx context.Context, jobID, action string) (any, error) {
			return app.jobs.Call(ctx, "job_control", map[string]any{"job_id": jobID, "action": action})
		},
		jobLog: func(ctx context.Context, jobID string) (any, error) {
			return app.jobs.Call(ctx, "job_inspect", map[string]any{"job_id": jobID, "tail_lines": 120})
		},
		checkpointRestore: func(ctx context.Context, id string) (any, error) {
			return app.checkpoint.Call(ctx, "checkpoint_manage", map[string]any{"action": "restore", "checkpoint_id": id})
		},
		checkpointDelete: func(ctx context.Context, id string) (any, error) {
			return app.checkpoint.Call(ctx, "checkpoint_manage", map[string]any{"action": "delete", "checkpoint_id": id})
		},
		swarmSpawn: func(ctx context.Context, role, prompt, cwd string) (any, error) {
			return app.callSwarm(ctx, "swarm_manage", map[string]any{"action": "spawn", "role": role, "prompt": prompt, "cwd": cwd})
		},
		swarmOutput: func(id string) (any, error) {
			if app.swarm == nil {
				return nil, errors.New("swarm is disabled; set enable_swarm = true in config.toml")
			}
			out, errOut, info, err := app.swarm.OutputOf(id)
			if err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "agent": info, "output": out, "stderr": errOut}, nil
		},
		swarmStop: func(ctx context.Context, id string) (any, error) {
			return app.callSwarm(ctx, "swarm_manage", map[string]any{"action": "stop", "agent_id": id})
		},
		projectRefresh: func(ctx context.Context, projectID string) (any, error) {
			return app.callWorkflow(ctx, "project_manage", map[string]any{"action": "refresh", "project_id": projectID})
		},
		piextReload: func(ctx context.Context) (any, error) {
			if app.piext == nil {
				return nil, errors.New("pi extensions are disabled; set enable_pi_extensions = true in config.toml")
			}
			if err := app.piext.Reload(ctx); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "status": app.piext.Status()}, nil
		},
		lightState: app.dashboardLightState,
	}
}

func (app *application) dashboardLightState() map[string]any {
	cfg := app.currentConfig()
	mode := cfg.ExecutionMode
	if mode == "" {
		mode = "sandbox"
	}
	ptyCount := 0
	if app.pty != nil {
		ptyCount = len(app.pty.Snapshot())
	}
	swarmRunning := 0
	if app.swarm != nil {
		for _, a := range app.swarm.Snapshot("") {
			if a.Status == "running" || a.Status == "queued" {
				swarmRunning++
			}
		}
	}
	jobsRunning := 0
	if app.jobs != nil {
		if jobList, err := app.jobs.Call(context.Background(), "job_inspect", map[string]any{"tail_lines": 0}); err == nil {
			for _, row := range firstRows(jobList, "jobs", 30) {
				if row["status"] == "running" {
					jobsRunning++
				}
			}
		}
	}
	return map[string]any{
		"execution_mode": mode,
		"uptime_sec":     int(time.Since(app.started).Seconds()),
		"pty_count":      ptyCount,
		"swarm_running":  swarmRunning,
		"jobs_running":   jobsRunning,
		"stopped":        app.dispatch != nil && app.dispatch.latch.Err() != nil,
	}
}

func (app *application) permissionSection() dashboardSection {
	cfg := app.currentConfig()
	modeDesc := "Bubblewrap sandbox."
	if cfg.ExecutionMode == "host" {
		modeDesc = "Direct host execution (local CLI mode)."
	}
	netDesc := "Network disabled."
	if cfg.ExecutionMode == "host" || cfg.AllowNetwork {
		netDesc = "Network enabled."
	}
	gitDesc := ".git masked."
	if cfg.ExecutionMode == "host" || cfg.AllowGit {
		gitDesc = ".git exposed."
	}
	gpuDesc := "GPU disabled."
	if cfg.ExecutionMode == "host" || cfg.AllowGPU {
		gpuDesc = "GPU enabled."
	}
	desktop := "Disabled."
	if app.desktop != nil {
		desktop = "Allowlisted operations in the isolated desktop."
	}
	return dashboardSection{Title: "Permissions", Rows: []dashboardRow{
		{Title: "Gateway", Detail: "OAuth authorization required. Chats using the same OAuth connection share its identity."},
		{Title: "Compute", Detail: modeDesc + " " + netDesc + " " + gitDesc + " " + gpuDesc},
		{Title: "PTY / LSP", Detail: "Workspace-confined interactive terminals and local language servers."},
		{Title: "CDP", Detail: "Loopback Chrome DevTools bridge (" + cfg.CDPURL + ")."},
		{Title: "Desktop", Detail: desktop},
	}}
}

func listSection(title, empty string, rows []map[string]any, err error, nameKey string) dashboardSection {
	section := dashboardSection{Title: title}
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
			section.Rows = append(section.Rows, dashboardRow{Title: name, Detail: fieldText(row, "status")})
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

func gpuMetrics(result any, err error) ([]dashboardMetric, string) {
	rows := firstRows(result, "gpus", 16)
	if err != nil || len(rows) == 0 {
		return nil, "GPU telemetry unavailable."
	}
	metrics := make([]dashboardMetric, 0, 2*len(rows))
	var unavailable bool
	for _, row := range rows {
		name := fieldText(row, "name")
		util, hasUtil := telemetryNumber(row["utilization_gpu_pct"])
		if hasUtil && util >= 0 && util <= 100 {
			metrics = append(metrics, dashboardMetric{Name: name + " utilization", Value: util, Max: 100, Text: fmt.Sprintf("%g%%", util)})
		} else {
			unavailable = true
		}
		used, hasUsed := telemetryNumber(row["memory_used_mb"])
		total, hasTotal := telemetryNumber(row["memory_total_mb"])
		if hasUsed && hasTotal && total > 0 && used >= 0 && used <= total {
			metrics = append(metrics, dashboardMetric{Name: name + " VRAM", Value: used, Max: total, Text: fmt.Sprintf("%g / %g MiB", used, total)})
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
