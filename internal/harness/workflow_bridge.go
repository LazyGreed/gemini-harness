package harness

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/gitops"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/routing"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// RunWorkflow executes a workflow command inside a confined checkout.
func (app *Application) RunWorkflow(ctx context.Context, worktree, command string, readOnly bool) (any, error) {
	appCfg := app.Config()
	path, err := filepath.EvalSymlinks(worktree)
	if err != nil || path != filepath.Clean(worktree) {
		return nil, errors.New("workflow checkout no longer resolves to its validated path")
	}
	rel, err := filepath.Rel(appCfg.WorkspaceRoot, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("workflow checkout is outside the workspace")
	}
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		if component == ".harness" || component == ".git" {
			return nil, errors.New("workflow checkout overlaps protected state")
		}
	}
	cfg := computeConfig(appCfg, path)
	cfg.ExecutionMode = string(config.ModeSandbox)
	cfg.AllowGPU = false
	cfg.AllowGit = false
	engine, err := compute.NewScoped(cfg)
	if err != nil {
		return nil, err
	}
	defer engine.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := map[string]any{
		"command": command, "cwd": ".", "read_only": readOnly, "allow_gpu": false,
	}
	if deadline, ok := ctx.Deadline(); ok {
		args["timeout_sec"] = WorkflowTimeoutSeconds(time.Until(deadline), cfg.MaxTimeoutSec)
	}
	value, err := engine.Call(ctx, "shell_exec", args)
	if err == nil && !dispatch.CallSucceeded(value, nil) {
		var exit any
		if result, ok := value.(map[string]any); ok {
			exit = result["exit_code"]
		}
		err = fmt.Errorf("workflow command failed (exit code %v)", exit)
	}
	return value, err
}

// WorkflowTimeoutSeconds converts a remaining context budget into a bounded integer timeout.
func WorkflowTimeoutSeconds(remaining time.Duration, maximum int) int {
	if remaining <= 0 {
		return 1
	}
	// Round up so the integer timeout does not shorten the context deadline.
	return min(1+int((remaining-1)/time.Second), maximum)
}

// CallWorkflow dispatches workflow operations with project-import locks, session-poll translation,
// and workspace_bootstrap enrichment.
func (app *Application) CallWorkflow(ctx context.Context, name string, args map[string]any) (any, error) {
	if release, err := app.guardProjectImport(name, args); err != nil {
		return nil, err
	} else if release != nil {
		defer release()
	}
	if name == "task_manage" && args["action"] == "session" {
		return app.translateSessionLookup(ctx, name, args)
	}
	value, err := app.workflow.Call(ctx, name, args)
	if name != "workspace_bootstrap" || err != nil {
		return value, err
	}
	result, ok := value.(map[string]any)
	if !ok {
		return value, nil
	}
	app.enrichWorkspaceBootstrap(ctx, result, argutil.Bool(args, "full", false))
	return result, nil
}

func (app *Application) guardProjectImport(name string, args map[string]any) (func(), error) {
	isImport := name == "project_manage" && ((args["action"] == "upsert" && args["repo_url"] != nil) || args["action"] == "refresh")
	if !isImport {
		return nil, nil
	}
	if !app.projectImport.TryLock() {
		return nil, errors.New("another GitHub project import is in progress; retry when it finishes")
	}
	return app.projectImport.Unlock, nil
}

func (app *Application) translateSessionLookup(ctx context.Context, name string, args map[string]any) (any, error) {
	id, _ := args["session_id"].(string)
	if id == "" {
		return nil, errors.New("session_id is required for a session lookup")
	}
	value, err := app.workflow.Call(ctx, name, map[string]any{"action": "poll", "session_id": id, "task_id": args["task_id"], "limit": 1})
	if result, ok := value.(map[string]any); ok && err == nil {
		return map[string]any{"ok": true, "session": result["session"], "independent_verification": false}, nil
	}
	return value, err
}

func (app *Application) enrichWorkspaceBootstrap(ctx context.Context, result map[string]any, full bool) {
	cfg := app.Config()
	result["runtime"] = "native"
	result["execution_mode"] = string(cfg.ExecutionMode.Normalize())
	if full {
		app.bootstrapFullRuntimeSnapshot(ctx, cfg, result)
	} else {
		app.bootstrapLeanRuntimeSnapshot(result)
	}
	if app.piext != nil {
		_, hasTopLevelSkillNames := result["skill_names"]
		omitSkills := hasTopLevelSkillNames || topLevelSkillsMerged(result, app.piext.Status().Skills)
		if pi := app.bootstrapPiSummary(full, omitSkills); len(pi) > 0 {
			result["pi_extensions"] = pi
		}
	}
	app.bootstrapStateMetadata(ctx, result)
	if cfg.EnableTeamBoard && app.teamboard != nil {
		pid, _ := result["project_id"].(string)
		result["team_board"] = app.teamboard.Summary(pid)
	}
}

func (app *Application) bootstrapPiSummary(full, omitSkillNames bool) map[string]any {
	st := app.piext.Status()
	pi := map[string]any{}
	if !full {
		if len(st.Tools) > 0 {
			names := make([]string, 0, len(st.Tools))
			for _, t := range st.Tools {
				names = append(names, "pi:"+t.Name)
			}
			pi["tool_count"] = len(names)
			pi["tool_names"] = names
		}
		if len(st.Commands) > 0 {
			names := make([]string, 0, len(st.Commands))
			for _, c := range st.Commands {
				names = append(names, c.Name)
			}
			pi["command_count"] = len(names)
			pi["command_names"] = names
		}
		if len(st.Skills) > 0 {
			pi["skill_count"] = len(st.Skills)
			if !omitSkillNames {
				names := make([]string, 0, len(st.Skills))
				for _, sk := range st.Skills {
					names = append(names, sk.Name)
				}
				pi["skill_names"] = names
			}
		}
		return pi
	}
	if len(st.Tools) > 0 {
		tools := make([]map[string]string, 0, len(st.Tools))
		for _, t := range st.Tools {
			tools = append(tools, map[string]string{"name": "pi:" + t.Name, "description": dispatch.TruncatePiDescription(t.Description)})
		}
		pi["tools"] = tools
	}
	if len(st.Commands) > 0 {
		cmds := make([]map[string]string, 0, len(st.Commands))
		for _, c := range st.Commands {
			cmds = append(cmds, map[string]string{"name": c.Name, "description": dispatch.TruncatePiDescription(c.Description)})
		}
		pi["commands"] = cmds
	}
	if len(st.Skills) > 0 {
		if omitSkillNames {
			pi["skill_count"] = len(st.Skills)
		} else {
			skills := make([]map[string]string, 0, len(st.Skills))
			for _, sk := range st.Skills {
				skills = append(skills, map[string]string{"name": sk.Name, "description": sk.Description, "scope": sk.Scope})
			}
			pi["skills"] = skills
		}
	}
	return pi
}

func topLevelSkillsMerged(result map[string]any, piSkills []piext.SkillInfo) bool {
	if len(piSkills) == 0 {
		return false
	}
	rawSkills, ok := result["skills"].([]any)
	if !ok || len(rawSkills) == 0 {
		return false
	}
	topNames := make(map[string]struct{}, len(rawSkills))
	for _, item := range rawSkills {
		if m, ok := item.(map[string]any); ok {
			if n, _ := m["name"].(string); n != "" {
				topNames[n] = struct{}{}
			}
		}
	}
	for _, sk := range piSkills {
		if _, found := topNames[sk.Name]; !found {
			return false
		}
	}
	return true
}

func (app *Application) bootstrapFullRuntimeSnapshot(ctx context.Context, cfg config.Config, result map[string]any) {
	result["public_url"] = cfg.PublicURL
	var (
		gpuRes     any
		desktopRes any
		lspSnap    any
		ptySnap    any
		cdpSnap    any
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		gpuCtx, cancel := context.WithTimeout(ctx, 3000*time.Millisecond)
		defer cancel()
		gpuRes, _ = app.callJobs(gpuCtx, "gpu_status", nil)
	}()
	go func() {
		defer wg.Done()
		desktopRes, _ = app.callDesktop(ctx, "desktop_manage", map[string]any{"action": "status"})
	}()
	if app.lsp != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lspSnap = app.lsp.Snapshot()
		}()
	}
	if app.pty != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ptySnap = app.pty.Snapshot()
		}()
	}
	if app.cdp != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cdpCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			defer cancel()
			cdpSnap = app.cdp.Snapshot(cdpCtx)
		}()
	}
	wg.Wait()
	result["gpu"] = gpuRes
	result["desktop"] = desktopRes
	if app.lsp != nil {
		result["lsp_servers"] = lspSnap
	}
	if app.pty != nil {
		result["pty_sessions"] = ptySnap
	}
	if app.cdp != nil {
		result["cdp"] = cdpSnap
	}
}

func (app *Application) bootstrapLeanRuntimeSnapshot(result map[string]any) {
	lspRunning := 0
	if app.lsp != nil {
		for _, s := range app.lsp.Snapshot() {
			if s.Running {
				lspRunning++
			}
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
	result["runtime"] = map[string]any{
		"desktop_enabled": app.desktop != nil,
		"lsp_running":     lspRunning,
		"pty_active":      ptyActive,
	}
	if inst, ok := result["instructions"].(string); ok && len(inst) > 400 {
		result["instructions_bytes"] = len(inst)
		delete(result, "instructions")
	}
	// Compact skills list in lean bootstrap to save ~12KB per call; full details remain in skill_manage(action="list").
	if rawSkills, ok := result["skills"].([]any); ok && len(rawSkills) > 0 {
		names := make([]string, 0, len(rawSkills))
		for _, item := range rawSkills {
			if m, ok := item.(map[string]any); ok {
				if n, _ := m["name"].(string); n != "" {
					names = append(names, n)
				}
			}
		}
		result["skill_names"] = names
		result["skill_count"] = len(names)
		delete(result, "skills")
	}
}

func (app *Application) bootstrapStateMetadata(ctx context.Context, result map[string]any) {
	state, ok := result["state"].(map[string]any)
	if !ok {
		return
	}
	if jobList, jobErr := app.callJobs(ctx, "job_inspect", map[string]any{"tail_lines": 0}); jobErr == nil {
		running := make([]map[string]any, 0)
		for _, job := range routing.FirstRows(jobList, "jobs", 30) {
			if job["status"] == "running" && len(running) < 20 {
				running = append(running, map[string]any{"id": job["id"], "name": job["name"], "task_id": job["task_id"], "status": job["status"], "pid": job["pid"]})
			}
		}
		state["running_jobs"] = running
	}
	if app.locks != nil {
		if active := app.locks.ActiveLeases(); len(active) > 0 {
			state["active_locks"] = active
		}
	}
}

// CallSessionHandoff builds a compact one-shot session handoff snapshot for fresh-chat continuity.
func (app *Application) CallSessionHandoff(ctx context.Context, _ string, args map[string]any) (any, error) {
	cfg := app.Config()
	projectID := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	repoPath := strings.TrimSpace(argutil.Str(args, "repo_path", ""))
	if repoPath == "" {
		repoPath = "."
	}
	handoff := map[string]any{
		"ok":             true,
		"generated_at":   time.Now().UTC().Format(time.RFC3339),
		"workspace_root": cfg.WorkspaceRoot,
		"runtime":        "native",
		"execution_mode": string(cfg.ExecutionMode.Normalize()),
	}
	full := argutil.Bool(args, "full", false)
	projectRows := app.handoffWorkflowAndJobs(ctx, projectID, full, handoff)
	app.handoffGitSummary(ctx, cfg.WorkspaceRoot, projectID, repoPath, full, projectRows, handoff)
	app.handoffRuntimeSubsystems(ctx, full, handoff)
	return handoff, nil
}

func (app *Application) handoffWorkflowAndJobs(ctx context.Context, projectID string, full bool, handoff map[string]any) []map[string]any {
	var projectRows []map[string]any
	if projects, err := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"}); err == nil {
		projectRows = routing.FirstRows(projects, "projects", 30)
		handoff["projects"] = projectRows
	}
	taskArgs := map[string]any{"action": "list"}
	if projectID != "" {
		taskArgs["project_id"] = projectID
	}
	var allTaskRows []map[string]any
	if tasks, err := app.workflow.Call(ctx, "task_manage", taskArgs); err == nil {
		allTaskRows = routing.FirstRows(tasks, "tasks", math.MaxInt)
		taskRows := allTaskRows
		if len(taskRows) > 30 {
			taskRows = taskRows[:30:30]
		}
		handoff["tasks"] = taskRows
	}
	var ledgerFilter map[string]bool
	if projectID != "" {
		ledgerFilter = make(map[string]bool, len(allTaskRows))
		for _, row := range allTaskRows {
			if tid := strings.TrimSpace(argutil.Str(row, "task_id", "")); tid != "" {
				ledgerFilter[tid] = true
			}
		}
	}
	if ledgers := app.workflow.RecoverySnapshots(ledgerFilter, full); ledgers != nil {
		handoff["recovery_ledgers"] = ledgers
	}
	jobArgs := map[string]any{"tail_lines": 0}
	if projectID != "" {
		jobArgs["project_id"] = projectID
	}
	if jobsRes, err := app.callJobs(ctx, "job_inspect", jobArgs); err == nil {
		rows := routing.FirstRows(jobsRes, "jobs", 200)
		if full {
			handoff["jobs"] = rows
		} else {
			activeRows := make([]map[string]any, 0)
			terminalCount := 0
			for _, job := range rows {
				status := strings.TrimSpace(argutil.Str(job, "status", ""))
				if status == "running" || status == "starting" || status == "queued" {
					activeRows = append(activeRows, job)
				} else {
					terminalCount++
				}
			}
			handoff["jobs"] = CompactHandoffJobs(activeRows)
			handoff["terminal_job_count"] = terminalCount
		}
	}
	if app.locks != nil {
		if active := app.locks.ActiveLeases(); len(active) > 0 {
			handoff["active_locks"] = active
		}
	}
	if app.Config().EnableTeamBoard && app.teamboard != nil {
		handoff["team_board"] = app.teamboard.Summary(projectID)
	}
	return projectRows
}

func (app *Application) handoffGitSummary(ctx context.Context, workspaceRoot, projectID, repoPath string, full bool, projectRows []map[string]any, handoff map[string]any) {
	isHost := app.ExecutionMode().IsHost()
	if repoRoot, err := hostpath.Resolve(workspaceRoot, repoPath, isHost); err == nil {
		if repo, err := gitops.New(repoRoot); err == nil {
			gitSummary := map[string]any{"repo_path": repoPath}
			hasStatus := false
			if st, err := repo.Status(ctx, gitops.StatusOptions{}); err == nil {
				if st.Entries == nil {
					st.Entries = []gitops.StatusEntry{}
				}
				gitSummary["status"] = st
				hasStatus = true
			}
			if full || !hasStatus {
				if diff, err := repo.Diff(ctx, gitops.DiffOptions{Stat: true}); err == nil {
					gitSummary["diff_files"] = diff.Files
				}
			}
			if logRes, err := repo.Log(ctx, gitops.LogOptions{MaxCount: 5}); err == nil {
				gitSummary["recent_commits"] = logRes.Entries
			}
			handoff["git"] = gitSummary
		}
	}
	if _, hasGit := handoff["git"]; !hasGit && projectID == "" && repoPath == "." && len(projectRows) > 0 {
		if projectGit := app.handoffProjectGitFallbacks(ctx, workspaceRoot, isHost, full, projectRows); len(projectGit) > 0 {
			handoff["git"] = map[string]any{"projects": projectGit}
		}
	}
}

func (app *Application) handoffProjectGitFallbacks(ctx context.Context, workspaceRoot string, isHost, full bool, projectRows []map[string]any) []map[string]any {
	projectGit := make([]map[string]any, 0, 5)
	for _, proj := range projectRows {
		if len(projectGit) >= 5 {
			break
		}
		pRoot := strings.TrimSpace(argutil.Str(proj, "root_path", ""))
		if pRoot == "" {
			continue
		}
		resolved, err := hostpath.Resolve(workspaceRoot, pRoot, isHost)
		if err != nil {
			continue
		}
		repo, err := gitops.New(resolved)
		if err != nil {
			continue
		}
		entry := map[string]any{"repo_path": pRoot}
		if pid := strings.TrimSpace(argutil.Str(proj, "project_id", "")); pid != "" {
			entry["project_id"] = pid
		}
		if full {
			if pname := strings.TrimSpace(argutil.Str(proj, "name", "")); pname != "" {
				entry["name"] = pname
			}
		}
		hasStatus := false
		if st, err := repo.Status(ctx, gitops.StatusOptions{}); err == nil {
			if st.Entries == nil {
				st.Entries = []gitops.StatusEntry{}
			}
			hasStatus = true
			if full {
				entry["status"] = st
			} else {
				entry["branch"] = st.Branch
				entry["dirty"] = !st.Clean
				if len(st.Entries) > 0 {
					entry["entries"] = st.Entries
				}
			}
		}
		if full || !hasStatus {
			if diff, err := repo.Diff(ctx, gitops.DiffOptions{Stat: true}); err == nil && len(diff.Files) > 0 {
				entry["diff_files"] = diff.Files
			}
		}
		projectGit = append(projectGit, entry)
	}
	return projectGit
}

func (app *Application) handoffRuntimeSubsystems(ctx context.Context, full bool, handoff map[string]any) {
	if app.pty != nil {
		handoff["pty_sessions"] = app.pty.Snapshot()
	}
	if app.checkpoint != nil {
		if cps, err := app.checkpoint.Call(ctx, "checkpoint_manage", map[string]any{"action": "list"}); err == nil {
			handoff["checkpoints"] = cps
		}
	}
	if app.piext != nil {
		st := app.piext.Status()
		pi := map[string]any{}
		if full {
			if len(st.Extensions) > 0 {
				exts := make([]handoffExtensionStatus, 0, len(st.Extensions))
				for _, e := range st.Extensions {
					exts = append(exts, handoffExtensionStatus{
						Name:        e.Name,
						Path:        e.Path,
						Source:      e.Source,
						Status:      e.Status,
						Category:    e.Category,
						SkipReason:  e.SkipReason,
						Error:       e.Error,
						Permissions: e.Permissions,
						Hooks:       e.Hooks,
						Warnings:    deduplicateHookWarnings(e.Warnings),
						PID:         e.PID,
						LoadedAt:    e.LoadedAt,
						Restarts:    e.Restarts,
						LastCrash:   e.LastCrash,
					})
				}
				pi["extensions"] = exts
			}
			if len(st.Tools) > 0 {
				pi["tools"] = st.Tools
			}
			if len(st.Commands) > 0 {
				pi["commands"] = st.Commands
			}
			if len(st.Warnings) > 0 {
				pi["warnings"] = deduplicateHookWarnings(st.Warnings)
			}
		} else {
			if len(st.Extensions) > 0 {
				compactExts := make([]map[string]any, 0, len(st.Extensions))
				skippedCount := 0
				for _, e := range st.Extensions {
					if strings.EqualFold(strings.TrimSpace(e.Status), "skipped") {
						skippedCount++
						continue
					}
					extEntry := map[string]any{"name": e.Name, "status": e.Status}
					if len(e.Warnings) > 0 {
						extEntry["warnings"] = e.Warnings
					}
					compactExts = append(compactExts, extEntry)
				}
				if len(compactExts) > 0 {
					pi["extensions"] = compactExts
				}
				if skippedCount > 0 {
					pi["skipped_count"] = skippedCount
				}
			}
			if len(st.Tools) > 0 {
				compactTools := make([]piext.ToolSpec, 0, len(st.Tools))
				for _, t := range st.Tools {
					desc := t.Description
					if len(desc) > 120 {
						desc = safefs.TruncateUTF8(desc, 117) + "..."
					}
					compactTools = append(compactTools, piext.ToolSpec{
						Name:        t.Name,
						Description: desc,
						Extension:   t.Extension,
					})
				}
				pi["tools"] = compactTools
			}
			if len(st.Commands) > 0 {
				cNames := make([]string, 0, len(st.Commands))
				for _, c := range st.Commands {
					cNames = append(cNames, c.Name)
				}
				pi["command_count"] = len(cNames)
				pi["command_names"] = cNames
			}
		}
		if len(st.Skills) > 0 {
			names := make([]string, 0, len(st.Skills))
			for _, sk := range st.Skills {
				names = append(names, sk.Name)
			}
			pi["skill_count"] = len(names)
			pi["skill_names"] = names
		}
		if len(pi) > 0 {
			pi["confinement"] = st.Confinement
			handoff["pi_extensions"] = pi
		}
	}
	if app.lsp != nil {
		all := app.lsp.Snapshot()
		if full {
			active := make([]lsp.ServerStatus, 0, len(all))
			for _, srv := range all {
				if srv.Running || srv.Available {
					active = append(active, srv)
				}
			}
			handoff["lsp_servers"] = active
		} else {
			running := make([]lsp.ServerStatus, 0)
			availableLangs := make([]string, 0)
			for _, srv := range all {
				if srv.Running {
					running = append(running, srv)
				} else if srv.Available {
					availableLangs = append(availableLangs, srv.Language)
				}
			}
			handoff["lsp_servers"] = running
			if len(availableLangs) > 0 {
				handoff["available_languages"] = availableLangs
			}
		}
	}
	if app.cdp != nil {
		cdpCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		snap := app.cdp.Snapshot(cdpCtx)
		cancel()
		if snap.Connected {
			handoff["cdp"] = snap
		} else {
			handoff["cdp"] = map[string]any{"connected": false}
		}
	}
}

type handoffExtensionStatus struct {
	Name        string              `json:"name"`
	Path        string              `json:"path"`
	Source      string              `json:"source"`
	Status      string              `json:"status"`
	Category    string              `json:"category,omitempty"`
	SkipReason  string              `json:"skip_reason,omitempty"`
	Error       string              `json:"error,omitempty"`
	Permissions piext.Permissions   `json:"rpc_permissions"`
	Hooks       []string            `json:"hooks,omitempty"`
	Warnings    []piext.HookWarning `json:"warnings,omitempty"`
	PID         int                 `json:"pid,omitempty"`
	LoadedAt    time.Time           `json:"loaded_at,omitempty"`
	Restarts    int                 `json:"restarts,omitempty"`
	LastCrash   *time.Time          `json:"last_crash,omitempty"`
}

func deduplicateHookWarnings(warnings []piext.HookWarning) []piext.HookWarning {
	if len(warnings) <= 1 {
		return warnings
	}
	seen := make(map[piext.HookWarning]struct{}, len(warnings))
	out := make([]piext.HookWarning, 0, len(warnings))
	for _, w := range warnings {
		if _, dup := seen[w]; dup {
			continue
		}
		seen[w] = struct{}{}
		out = append(out, w)
	}
	return out
}

// CompactHandoffJobs keeps all active jobs and at most 5 terminal jobs with compact metadata fields.
func CompactHandoffJobs(rows []map[string]any) []map[string]any {
	active := make([]map[string]any, 0)
	terminal := make([]map[string]any, 0, 5)
	for _, job := range rows {
		status := strings.TrimSpace(argutil.Str(job, "status", ""))
		isActive := status == "running" || status == "starting" || status == "queued"
		if !isActive && len(terminal) >= 5 {
			continue
		}
		compact := make(map[string]any, 7)
		for _, key := range []string{"id", "name", "status", "project_id", "started_at", "ended_at"} {
			if val := strings.TrimSpace(argutil.Str(job, key, "")); val != "" {
				compact[key] = val
			}
		}
		if !isActive {
			if ec, exists := job["exit_code"]; exists && ec != nil {
				compact["exit_code"] = ec
			}
			terminal = append(terminal, compact)
		} else {
			active = append(active, compact)
		}
	}
	out := make([]map[string]any, 0, len(active)+len(terminal))
	out = append(out, active...)
	out = append(out, terminal...)
	return out
}
