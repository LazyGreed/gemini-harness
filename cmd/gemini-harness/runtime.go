package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/gitops"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/idempotency"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
	"github.com/LazyGreed/gemini-harness/internal/locks"
	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/pty"
	"github.com/LazyGreed/gemini-harness/internal/search"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

type application struct {
	cfgMu          sync.RWMutex
	cfg            config
	configPath     string
	compute        *compute.Engine
	desktop        *desktop.Manager
	jobs           *jobs.Manager
	locks          *locks.Manager
	workflow       *workflow.Manager
	pty            *pty.Manager
	lsp            *lsp.Manager
	search         *search.Searcher
	cdp            *cdp.Client
	checkpoint     *checkpoint.Manager
	codemode       *codemode.Runner
	piext          *piext.Manager
	idempotency    *idempotency.Store
	dispatch       *dispatcher
	gateway        *gateway.Server
	started        time.Time
	jobsStopFailed atomic.Bool

	// Publishing a clone adds Git metadata that existing sandbox mounts cannot mask.
	projectImport sync.RWMutex
}

var errProjectImportBusy = errors.New("workspace is importing a GitHub project; retry when it finishes")

func computeConfig(cfg config, root string) compute.Config {
	return compute.Config{
		Root: root, ExecutionMode: cfg.ExecutionMode, AllowGPU: cfg.AllowGPU, AllowNetwork: cfg.AllowNetwork, AllowGit: cfg.AllowGit, DefaultTimeoutSec: cfg.DefaultTimeoutSec, MaxTimeoutSec: cfg.MaxTimeoutSec,
		MaxOutputChars: cfg.MaxOutputChars, TasksMax: cfg.TasksMax, MemoryMax: cfg.MemoryMax, TmpSize: cfg.TmpSize, TmpHostPath: cfg.TmpHostPath, CPUQuota: cfg.CPUQuota,
		RequireAggregateLimits: cfg.RequireAggregateLimits,
	}
}

func newApplication(cfg config, noDesktop bool) (_ *application, err error) {
	if err = ensureStateDir(cfg); err != nil {
		return nil, err
	}
	app := &application{cfg: cfg, started: time.Now()}
	defer func() {
		if err != nil {
			err = errors.Join(err, app.close())
		}
	}()
	primaryCompute := computeConfig(cfg, cfg.WorkspaceRoot)
	primaryCompute.RepositoryRoots = cfg.RepositoryRoots
	app.compute, err = compute.New(primaryCompute)
	if err != nil {
		return nil, err
	}
	if cfg.TrustCloudflare && !isLoopback(cfg.Host) {
		return nil, errors.New("trust_cloudflare requires a loopback MCP listener")
	}
	if !noDesktop && !cfg.DisableDesktop {
		app.desktop, err = newDesktop(cfg)
		if err != nil {
			return nil, err
		}
	}
	app.jobs, err = jobs.NewWithOptions(cfg.WorkspaceRoot, app.jobCommand, jobs.Options{
		AllowGPU: cfg.AllowGPU, AllowNetwork: cfg.AllowNetwork, ManageNetwork: true,
		MaxRunning: cfg.MaxRunningJobs, MaxQueued: cfg.MaxQueuedJobs,
		ReleaseCommandFiles: compute.ReleaseCommandFiles,
	})
	if err != nil {
		return nil, err
	}
	app.locks, err = locks.New(cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	app.locks.SetJobActiveChecker(app.jobs.IsJobActive)
	app.workflow, err = workflow.New(cfg.WorkspaceRoot, app.runWorkflow)
	if err != nil {
		return nil, err
	}
	app.pty, err = pty.New(cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	app.lsp, err = lsp.New(cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	app.search, err = search.New(cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	app.cdp, err = cdp.New(cfg.WorkspaceRoot, cfg.CDPURL)
	if err != nil {
		return nil, err
	}
	app.checkpoint, err = checkpoint.New(cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	if cfg.EnablePiExtensions {
		mode := piext.ExecutionSandbox
		if cfg.ExecutionMode == "host" {
			mode = piext.ExecutionHost
		}
		app.piext, err = piext.New(piext.Config{WorkspaceRoot: cfg.WorkspaceRoot, ExtensionPaths: cfg.PiExtensionPaths, ExecutionMode: mode})
		if err != nil {
			return nil, err
		}
		reloadCtx, reloadCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if rErr := app.piext.Reload(reloadCtx); rErr != nil {
			log.Printf("piext initial reload failed: %v", rErr)
		}
		reloadCancel()
	}
	isHostMode := func() bool {
		mode, _, _, _ := app.compute.Policy()
		return mode == "host"
	}
	app.pty.SetHostMode(isHostMode)
	app.lsp.SetHostMode(isHostMode)
	app.cdp.SetHostMode(isHostMode)
	app.search.SetHostMode(isHostMode)
	idemWAL := filepath.Join(cfg.WorkspaceRoot, ".harness", "state", "idempotency.jsonl")
	if store, err := idempotency.NewPersistent(idemWAL, 0, 0); err == nil {
		app.idempotency = store
	} else {
		app.idempotency = idempotency.New(0, 0)
	}
	app.workflow.SetWorktreeRootValidator(app.compute.CheckWorktreeRoot)
	app.workflow.SetProjectMetadataEnroller(app.compute.EnrollProjectMetadata)
	if app.desktop != nil {
		app.workflow.SetGUIEvidenceValidator(app.desktop.ValidateTaskEvidence)
	}
	ops := pruneDisabledOperations(harnessCatalog(cfg.DefaultTimeoutSec, cfg.ExecutionMode), cfg)
	if !cfg.DisableDesktop {
		cua, err := desktopCatalog(desktop.Names())
		if err != nil {
			return nil, err
		}
		ops = append(ops, cua...)
	}
	if cfg.ToolMode == "antigravity" {
		ops = append(ops, readFileSignature())
	}
	catalog := make(map[string]operation, len(ops))
	for _, op := range ops {
		if _, exists := catalog[op.Name]; exists {
			return nil, fmt.Errorf("duplicate operation %s", op.Name)
		}
		catalog[op.Name] = op
	}
	published := toolSignatures(cfg.ToolMode, catalog, cfg.ExecutionMode)
	app.codemode = codemode.New(
		cfg.WorkspaceRoot,
		func(ctx context.Context, name string, args map[string]any) (any, error) {
			op, exists := app.dispatch.catalog[name]
			if !exists {
				return nil, app.dispatch.unknownOperationError(name)
			}
			call, err := app.dispatch.prepare(name, args)
			if err != nil {
				return nil, err
			}
			started := time.Now()
			val, callErr := app.dispatch.execute(ctx, call, op.ReadOnly)
			app.dispatch.recordValue("operation", name, callSucceeded(val, callErr), started, val)
			return val, callErr
		},
		func() []codemode.ToolSpec {
			specs := make([]codemode.ToolSpec, 0, len(catalog))
			for _, op := range sortedOperations(catalog) {
				if op.hideFromDescribe || op.Name == "codemode" {
					continue
				}
				specs = append(specs, codemode.ToolSpec{Name: op.Name, Description: op.Description, ReadOnly: op.ReadOnly})
			}
			return specs
		},
		func(name string) (any, error) {
			return app.dispatch.call(context.Background(), "describe", map[string]any{"name": name})
		},
	)
	app.codemode.SetHostMode(isHostMode)
	app.dispatch = newDispatcher(ops, published, map[string]callBackend{
		"compute": app.callCompute, "code": app.callCompute, "read_file": app.readFile,
		"jobs": app.callJobs, "locks": app.locks.Call, "workflow": app.callWorkflow, "desktop": app.callDesktop,
		"pty": app.pty.Call, "lsp": app.lsp.Call, "cdp": app.cdp.Call,
		"checkpoint": app.checkpoint.Call, "codemode": app.codemode.Call,
		"gitops": app.callGitOps, "search": app.search.Call, "piext": app.callPiExt,
		"piext_direct": app.callPiExtDirect, "config_reload": app.callConfigReload,
		"handoff": app.callSessionHandoff, "devtools": app.callDevTools,
	}, newAuditLog(cfg), app.stop)
	app.dispatch.idempotency = app.idempotency
	app.dispatch.projectRouter = app.applyProjectRouting
	if app.piext != nil {
		app.dispatch.beforeTool = func(ctx context.Context, tool string, args map[string]any) (map[string]any, error) {
			decision, err := app.piext.InterceptToolCall(ctx, tool, args)
			if err != nil {
				return args, nil
			}
			if decision.Block {
				reason := strings.TrimSpace(decision.Reason)
				if reason == "" {
					reason = "blocked by pi extension"
				}
				return nil, fmt.Errorf("pi_extensions: %s blocked: %s", tool, reason)
			}
			return decision.Args, nil
		}
		app.dispatch.afterTool = func(ctx context.Context, tool string, result any) (any, error) {
			decision, err := app.piext.ProcessToolResult(ctx, tool, result)
			if err != nil || !decision.Modified {
				return result, nil
			}
			return decision.Result, nil
		}
		app.dispatch.describeExtra = func() map[string]any {
			st := app.piext.Status()
			tools := make([]map[string]string, 0, len(st.Tools))
			for _, t := range st.Tools {
				tools = append(tools, map[string]string{"name": "pi:" + t.Name, "description": t.Description})
			}
			cmds := make([]map[string]string, 0, len(st.Commands))
			for _, c := range st.Commands {
				cmds = append(cmds, map[string]string{"name": c.Name, "description": c.Description})
			}
			if len(tools) == 0 && len(cmds) == 0 {
				return nil
			}
			return map[string]any{
				"pi_extensions": map[string]any{
					"tools":    tools,
					"commands": cmds,
				},
			}
		}
		app.dispatch.piextLookup = func(toolName string) (operation, bool) {
			for _, t := range app.piext.Tools() {
				if t.Name == toolName {
					desc := t.Description
					if desc == "" {
						desc = "Pi extension tool from " + t.Extension
					}
					return operation{
						Name:        "pi:" + t.Name,
						Description: desc,
						ReadOnly:    false,
						backend:     "piext_direct",
					}, true
				}
			}
			return operation{}, false
		}
	}
	app.gateway, err = gateway.New(gateway.Config{
		Root: cfg.WorkspaceRoot, PublicURL: cfg.PublicURL, Hosts: gatewayHosts(cfg), Tools: gatewayTools(published, cfg.StructuredOutput),
		Call: app.dispatch.call, Resources: workspaceResources, ReadResource: app.readResource, Health: app.health,
		StaticRedirectURIs: cfg.StaticRedirectURIs, TrustCloudflare: cfg.TrustCloudflare, TrustedProxy: cfg.TrustedProxy,
	})
	if err != nil {
		return nil, err
	}
	return app, nil
}

func gatewayTools(ops []operation, structuredOutput ...bool) []gateway.Tool {
	includeOutputSchema := len(structuredOutput) > 0 && structuredOutput[0]
	tools := make([]gateway.Tool, 0, len(ops))
	for _, op := range ops {
		var outSchema json.RawMessage
		if includeOutputSchema {
			outSchema = op.outputSchema()
		}
		tool := gateway.Tool{
			Name: op.Name, Description: op.Description, ReadOnly: op.ReadOnly, Hidden: op.hideFromTools,
			InputSchema: op.schema(), OutputSchema: outSchema, Properties: map[string]string{}, RequiredAliases: map[string]string{},
		}
		for name, a := range op.Arguments {
			tool.Properties[name] = a.Type
			if a.alias != "" {
				tool.Properties[a.alias] = a.aliasType()
			}
			if a.Required {
				tool.Required = append(tool.Required, name)
				if a.alias != "" {
					tool.RequiredAliases[name] = a.alias
				}
			}
		}
		tools = append(tools, tool)
	}
	return tools
}

func (app *application) close() error {
	if app.dispatch != nil && app.dispatch.latch.Err() != nil {
		<-app.dispatch.stopped
	}
	var errs []error
	if app.gateway != nil {
		errs = append(errs, app.gateway.Close())
	}
	if app.pty != nil {
		errs = append(errs, app.pty.Close())
	}
	if app.lsp != nil {
		errs = append(errs, app.lsp.Close())
	}
	if app.cdp != nil {
		errs = append(errs, app.cdp.Close())
	}
	if app.piext != nil {
		errs = append(errs, app.piext.Close())
	}
	if app.workflow != nil {
		errs = append(errs, app.workflow.Close())
	}
	if app.jobs != nil {
		errs = append(errs, app.jobs.Close())
	}
	if app.desktop != nil {
		errs = append(errs, app.desktop.Close())
	}
	if app.compute != nil {
		errs = append(errs, app.compute.Close())
	}
	return errors.Join(errs...)
}

func (app *application) stop() {
	app.compute.Stop()
	if app.pty != nil {
		app.pty.Stop()
	}
	var stopping sync.WaitGroup
	stopping.Go(func() {
		started := time.Now()
		if err := app.jobs.Stop(); err != nil {
			app.jobsStopFailed.Store(true)
			app.dispatch.record("job_stop_error", "", false, started)
		}
	})
	if app.desktop != nil {
		stopping.Go(func() {
			started := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			value, err := app.desktop.Call(ctx, "desktop_manage", map[string]any{"action": "stop"})
			if !callSucceeded(value, err) {
				app.dispatch.record("stop_error", "", false, started)
			}
		})
	}
	app.workflow.Stop()
	stopping.Wait()
}

func (app *application) callCompute(ctx context.Context, name string, args map[string]any) (any, error) {
	if name == "shell_exec" || name == "code_run" {
		if !app.projectImport.TryRLock() {
			return nil, errProjectImportBusy
		}
		defer app.projectImport.RUnlock()
	}
	wantDiag := boolValue(args["diagnostics"])
	forwardArgs := args
	if _, hasDiag := args["diagnostics"]; hasDiag && (name == "file_write" || name == "file_edit" || name == "apply_patch") {
		forwardArgs = make(map[string]any, len(args))
		for k, v := range args {
			if k != "diagnostics" {
				forwardArgs[k] = v
			}
		}
	}
	isEditOp := name == "file_write" || name == "file_edit" || (name == "apply_patch" && !boolValue(forwardArgs["dry_run"]))
	var backups []fileBackup
	if isEditOp && app.hasBlockingOnEditHooks() {
		cfg := app.currentConfig()
		backups = snapshotEditBackups(cfg.WorkspaceRoot, preEditPathsForOp(name, forwardArgs), cfg.ExecutionMode == "host")
	}
	res, err := app.compute.Call(ctx, name, forwardArgs)
	if err != nil {
		return res, err
	}
	if name == "apply_patch" && boolValue(forwardArgs["dry_run"]) {
		return res, nil
	}
	if m, ok := res.(map[string]any); ok {
		hookPaths := editedPaths(name, forwardArgs, m, 0)
		if len(hookPaths) > 0 {
			if hookRes, hookErr := app.runOnEditHooks(ctx, hookPaths); hookErr != nil {
				if len(backups) > 0 {
					if rbErr := restoreEditBackups(backups); rbErr != nil {
						return nil, fmt.Errorf("%w (rollback failed: %v)", hookErr, rbErr)
					}
				}
				return nil, hookErr
			} else if len(hookRes) > 0 {
				m["hooks"] = hookRes
			}
		}
		diagPaths := editedPathsForDiagnostics(name, forwardArgs, m)
		if wantDiag && app.lsp != nil && len(diagPaths) > 0 {
			diagCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			diags := make([]any, 0, len(diagPaths))
			for _, p := range diagPaths {
				fd, diagErr := app.lsp.DiagnosticsForFile(diagCtx, p)
				if diagErr != nil {
					diags = append(diags, map[string]any{"path": p, "error": diagErr.Error()})
					continue
				}
				diags = append(diags, fd)
			}
			m["diagnostics"] = diags
		}
	}
	return res, nil
}

func preEditPathsForOp(name string, args map[string]any) []string {
	switch name {
	case "file_write", "file_edit":
		if p := strings.TrimSpace(stringValue(args["path"])); p != "" {
			return []string{p}
		}
	case "apply_patch":
		patch := stringValue(args["patch"])
		var paths []string
		for _, line := range strings.Split(patch, "\n") {
			if strings.HasPrefix(line, "+++ ") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
				p = strings.TrimPrefix(p, "b/")
				if p != "" && p != "/dev/null" {
					paths = append(paths, p)
				}
			} else if strings.HasPrefix(line, "--- ") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
				p = strings.TrimPrefix(p, "a/")
				if p != "" && p != "/dev/null" {
					paths = append(paths, p)
				}
			}
		}
		return paths
	}
	return nil
}

func editedPathsForDiagnostics(name string, args, res map[string]any) []string {
	return editedPaths(name, args, res, 5)
}

func editedPaths(name string, args, res map[string]any, limit int) []string {
	switch name {
	case "file_write", "file_edit":
		if p := strings.TrimSpace(stringValue(args["path"])); p != "" {
			return []string{p}
		}
	case "apply_patch":
		rawFiles, ok := res["files"].([]any)
		if !ok {
			if typed, ok2 := res["files"].([]map[string]any); ok2 {
				capHint := len(typed)
				if limit > 0 && capHint > limit {
					capHint = limit
				}
				out := make([]string, 0, capHint)
				for _, f := range typed {
					if boolValue(f["deleted"]) {
						continue
					}
					if p := strings.TrimSpace(stringValue(f["path"])); p != "" {
						out = append(out, p)
						if limit > 0 && len(out) >= limit {
							break
						}
					}
				}
				return out
			}
			return nil
		}
		capHint := len(rawFiles)
		if limit > 0 && capHint > limit {
			capHint = limit
		}
		out := make([]string, 0, capHint)
		for _, item := range rawFiles {
			f, ok := item.(map[string]any)
			if !ok || boolValue(f["deleted"]) {
				continue
			}
			if p := strings.TrimSpace(stringValue(f["path"])); p != "" {
				out = append(out, p)
				if limit > 0 && len(out) >= limit {
					break
				}
			}
		}
		return out
	}
	return nil
}

func (app *application) callJobs(ctx context.Context, name string, args map[string]any) (any, error) {
	if name == "job_start" {
		cfg := app.currentConfig()
		if timeout, present := args["timeout_sec"].(int); present && (timeout < 0 || timeout > cfg.MaxTimeoutSec) {
			return nil, fmt.Errorf("job timeout_sec must be between 0 and %d", cfg.MaxTimeoutSec)
		}
		if !app.projectImport.TryRLock() {
			return nil, errProjectImportBusy
		}
		defer app.projectImport.RUnlock()
	}
	return app.jobs.Call(jobs.WithOwner(ctx, gateway.Principal(ctx)), name, args)
}

func (app *application) callGitOps(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "git_ops" {
		return nil, fmt.Errorf("unknown gitops tool %q", name)
	}
	repoPath := stringValue(args["repo_path"])
	if strings.TrimSpace(repoPath) == "" {
		repoPath = "."
	}
	cfg := app.currentConfig()
	repoRoot, err := hostpath.Resolve(cfg.WorkspaceRoot, repoPath, cfg.ExecutionMode == "host")
	if err != nil {
		return nil, err
	}
	repo, err := gitops.New(repoRoot)
	if err != nil {
		return nil, err
	}
	action, _ := args["action"].(string)
	paths := stringValues(args["paths"])
	switch action {
	case "status":
		return repo.Status(ctx, gitops.StatusOptions{Paths: paths})
	case "diff":
		return repo.Diff(ctx, gitops.DiffOptions{
			Staged: boolValue(args["staged"]), Ref: stringValue(args["ref"]), Paths: paths,
			Context: intValue(args["context"]), Stat: boolValue(args["stat"]),
		})
	case "log":
		return repo.Log(ctx, gitops.LogOptions{Ref: stringValue(args["ref"]), Paths: paths, MaxCount: intValue(args["max_count"])})
	case "branch":
		return repo.Branch(ctx, gitops.BranchOptions{
			Action: stringValue(args["branch_action"]), Name: stringValue(args["name"]), Start: stringValue(args["start"]),
		})
	case "commit":
		if _, hookErr := app.runOnCommitHooks(ctx, repoRoot); hookErr != nil {
			return nil, hookErr
		}
		return repo.Commit(ctx, gitops.CommitOptions{
			Message: stringValue(args["message"]), Paths: paths, IncludeUntracked: boolValue(args["include_untracked"]),
			Amend: boolValue(args["amend"]), AllowEmpty: boolValue(args["allow_empty"]), NoVerify: boolValue(args["no_verify"]),
		})
	case "fetch":
		return repo.Fetch(ctx, gitops.FetchOptions{
			Remote: stringValue(args["remote"]), Prune: boolValue(args["prune"]), Tags: boolValue(args["tags"]),
		})
	case "pull":
		return repo.Pull(ctx, gitops.PullOptions{
			Remote: stringValue(args["remote"]), Branch: stringValue(args["name"]), Rebase: boolValue(args["rebase"]),
		})
	case "push":
		return repo.Push(ctx, gitops.PushOptions{
			Remote: stringValue(args["remote"]), Refspecs: stringValues(args["refspecs"]), SetUpstream: boolValue(args["set_upstream"]),
		})
	case "tag":
		return repo.Tag(ctx, gitops.TagOptions{
			Action: stringValue(args["tag_action"]), Name: stringValue(args["name"]), Ref: stringValue(args["ref"]), Message: stringValue(args["message"]),
		})
	case "stash":
		return repo.Stash(ctx, gitops.StashOptions{
			Action: stringValue(args["stash_action"]), Message: stringValue(args["message"]), StashRef: stringValue(args["stash_ref"]), IncludeUntracked: boolValue(args["include_untracked"]),
		})
	default:
		return nil, fmt.Errorf("unknown git_ops action %q", action)
	}
}

func (app *application) callPiExt(ctx context.Context, name string, args map[string]any) (any, error) {
	if app.piext == nil {
		return nil, errors.New("pi extensions are disabled; set enable_pi_extensions = true in config.toml")
	}
	if name != "pi_extensions" {
		return nil, fmt.Errorf("unknown piext tool %q", name)
	}
	action, _ := args["action"].(string)
	switch action {
	case "status":
		return map[string]any{"ok": true, "status": app.piext.Status()}, nil
	case "reload":
		if err := app.piext.Reload(ctx); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "status": app.piext.Status()}, nil
	case "pkg_list":
		pkgs, err := app.piext.ListPackages()
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "packages": pkgs, "count": len(pkgs)}, nil
	case "pkg_install":
		pkg, err := app.piext.InstallPackage(ctx, stringValue(args["source"]), stringValue(args["name"]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "package": pkg}, nil
	case "pkg_remove":
		if err := app.piext.RemovePackage(ctx, stringValue(args["name"])); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "removed": stringValue(args["name"])}, nil
	case "pkg_update":
		pkgs, err := app.piext.UpdatePackage(ctx, stringValue(args["name"]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "updated": pkgs, "count": len(pkgs)}, nil
	case "call_tool", "call_command":
		target, _ := args["name"].(string)
		if strings.TrimSpace(target) == "" {
			return nil, fmt.Errorf("pi_extensions: name is required for %s", action)
		}
		callArgs, _ := args["args"].(map[string]any)
		if callArgs == nil {
			callArgs = map[string]any{}
		}
		var value any
		var err error
		if action == "call_tool" {
			hookTool := target
			if !strings.HasPrefix(hookTool, "pi:") {
				hookTool = "pi:" + hookTool
			}
			if decision, hookErr := app.piext.InterceptToolCall(ctx, hookTool, callArgs); hookErr == nil {
				if decision.Block {
					reason := strings.TrimSpace(decision.Reason)
					if reason == "" {
						reason = "blocked by pi extension"
					}
					return nil, fmt.Errorf("pi_extensions: %s blocked: %s", hookTool, reason)
				}
				if decision.Args != nil {
					callArgs = decision.Args
				}
			}
			value, err = app.piext.CallTool(ctx, target, callArgs)
			if err == nil {
				if decision, hookErr := app.piext.ProcessToolResult(ctx, hookTool, value); hookErr == nil && decision.Modified {
					value = decision.Result
				}
			}
		} else {
			value, err = app.piext.CallCommand(ctx, target, callArgs)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "result": value}, nil
	default:
		return nil, fmt.Errorf("unknown pi_extensions action %q", action)
	}
}

func (app *application) callPiExtDirect(ctx context.Context, name string, args map[string]any) (any, error) {
	if app.piext == nil {
		return nil, errors.New("pi extensions are disabled")
	}
	toolName := strings.TrimPrefix(name, "pi:")
	if args == nil {
		args = map[string]any{}
	}
	val, err := app.piext.CallTool(ctx, toolName, args)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "tool": toolName, "result": val}, nil
}

func (app *application) callConfigReload(_ context.Context, _ string, _ map[string]any) (any, error) {
	if err := app.reloadConfig(); err != nil {
		return nil, err
	}
	cfg := app.currentConfig()
	return map[string]any{
		"ok":             true,
		"execution_mode": cfg.ExecutionMode,
		"allow_git":      cfg.AllowGit,
		"allow_network":  cfg.AllowNetwork,
		"allow_gpu":      cfg.AllowGPU,
		"cdp_url":        cfg.CDPURL,
	}, nil
}

func (app *application) callDevTools(ctx context.Context, name string, args map[string]any) (any, error) {
	cfg := app.currentConfig()
	isHost := cfg.ExecutionMode == "host"
	switch name {
	case "repo_map":
		return devtools.BuildRepoMap(cfg.WorkspaceRoot, devtools.RepoMapOptions{
			Path:     stringValue(args["path"]),
			MaxDepth: intValue(args["max_depth"]),
			MaxFiles: intValue(args["max_files"]),
			MaxChars: intValue(args["max_chars"]),
			Pattern:  stringValue(args["pattern"]),
			HostMode: isHost,
		})
	case "multi_edit":
		rawEdits, _ := args["edits"].([]any)
		specs := make([]devtools.EditSpec, 0, len(rawEdits))
		for _, item := range rawEdits {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("multi_edit: each edit must be an object")
			}
			specs = append(specs, devtools.EditSpec{
				Path:       stringValue(m["path"]),
				OldText:    stringValue(m["old_text"]),
				NewText:    stringValue(m["new_text"]),
				ReplaceAll: boolValue(m["replace_all"]),
			})
		}
		dryRun := boolValue(args["dry_run"])
		var backups []fileBackup
		if !dryRun && app.hasBlockingOnEditHooks() {
			prePaths := make([]string, 0, len(specs))
			for _, sp := range specs {
				prePaths = append(prePaths, sp.Path)
			}
			backups = snapshotEditBackups(cfg.WorkspaceRoot, prePaths, isHost)
		}
		res, err := devtools.ApplyMultiEdit(cfg.WorkspaceRoot, specs, dryRun, isHost)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"ok": res.OK, "dry_run": res.DryRun, "count": res.Count, "files": res.Files}
		if !dryRun && len(res.Files) > 0 {
			edited := make([]string, 0, len(res.Files))
			for _, f := range res.Files {
				edited = append(edited, f.Path)
			}
			if hookRes, hookErr := app.runOnEditHooks(ctx, edited); hookErr != nil {
				if len(backups) > 0 {
					if rbErr := restoreEditBackups(backups); rbErr != nil {
						return nil, fmt.Errorf("%w (rollback failed: %v)", hookErr, rbErr)
					}
				}
				return nil, hookErr
			} else if len(hookRes) > 0 {
				out["hooks"] = hookRes
			}
		}
		if boolValue(args["diagnostics"]) && !dryRun && app.lsp != nil && len(res.Files) > 0 {
			diagCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			diags := make([]any, 0, min(len(res.Files), 5))
			for i, f := range res.Files {
				if i >= 5 {
					break
				}
				fd, diagErr := app.lsp.DiagnosticsForFile(diagCtx, f.Path)
				if diagErr != nil {
					diags = append(diags, map[string]any{"path": f.Path, "error": diagErr.Error()})
					continue
				}
				diags = append(diags, fd)
			}
			out["diagnostics"] = diags
		}
		return out, nil
	case "test_run":
		return devtools.RunTests(ctx, cfg.WorkspaceRoot, devtools.TestRunOptions{
			RepoPath:   stringValue(args["repo_path"]),
			Runner:     stringValue(args["runner"]),
			Command:    stringValue(args["command"]),
			Target:     stringValue(args["target"]),
			Filter:     stringValue(args["filter"]),
			TimeoutSec: intValue(args["timeout_sec"]),
			HostMode:   isHost,
			Executor:   app.runComputeCommand,
		})
	case "web_fetch":
		return devtools.FetchURL(ctx, devtools.WebFetchOptions{
			URL:        stringValue(args["url"]),
			MaxChars:   intValue(args["max_chars"]),
			TimeoutSec: intValue(args["timeout_sec"]),
		})
	case "monitor":
		return devtools.Monitor(ctx, cfg.WorkspaceRoot, devtools.MonitorOptions{
			Kind:       stringValue(args["kind"]),
			Target:     stringValue(args["target"]),
			Pattern:    stringValue(args["pattern"]),
			StatusCode: intValue(args["status_code"]),
			Invert:     boolValue(args["invert"]),
			FromStart:  boolValue(args["from_start"]),
			OnChange:   boolValue(args["on_change"]),
			TimeoutSec: intValue(args["timeout_sec"]),
			IntervalMs: intValue(args["interval_ms"]),
			HostMode:   isHost,
		})
	default:
		return nil, fmt.Errorf("unknown devtools operation %q", name)
	}
}

func stringValue(raw any) string {
	value, _ := raw.(string)
	return value
}

func intValue(raw any) int {
	value, _ := raw.(int)
	return value
}

func boolValue(raw any) bool {
	value, _ := raw.(bool)
	return value
}

func stringValues(raw any) []string {
	switch values := raw.(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return values
	default:
		return nil
	}
}

func (app *application) jobCommand(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
	command, _ := args["command"].(string)
	cwd, _ := args["cwd"].(string)
	profile, _ := args["env_profile"].(string)
	if profile == "" {
		profile, _ = args["credential_profile"].(string)
	}
	gpu, _ := args["allow_gpu"].(bool)
	return app.compute.Command(ctx, compute.Request{
		Command: command, CWD: cwd, EnvProfile: profile, AllowGPU: gpu, Detached: true,
	})
}

func (app *application) runWorkflow(ctx context.Context, worktree, command string, readOnly bool) (any, error) {
	appCfg := app.currentConfig()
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
	cfg.ExecutionMode = "sandbox"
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
		args["timeout_sec"] = workflowTimeoutSeconds(time.Until(deadline), cfg.MaxTimeoutSec)
	}
	value, err := engine.Call(ctx, "shell_exec", args)
	if err == nil && !callSucceeded(value, nil) {
		var exit any
		if result, ok := value.(map[string]any); ok {
			exit = result["exit_code"]
		}
		err = fmt.Errorf("sandboxed workflow command failed (exit code %v)", exit)
	}
	return value, err
}

func workflowTimeoutSeconds(remaining time.Duration, maximum int) int {
	if remaining <= 0 {
		return 1
	}
	// Round up so the integer timeout does not shorten the context deadline.
	return min(1+int((remaining-1)/time.Second), maximum)
}

func (app *application) callWorkflow(ctx context.Context, name string, args map[string]any) (any, error) {
	cfg := app.currentConfig()
	if name == "project_manage" && ((args["action"] == "upsert" && args["repo_url"] != nil) || args["action"] == "refresh") {
		if !app.projectImport.TryLock() {
			return nil, errors.New("workspace shell, code or job admission is active, or another GitHub project import is in progress; retry when it finishes")
		}
		defer app.projectImport.Unlock()
		if err := app.jobs.CheckIdle(); err != nil {
			return nil, err
		}
	}
	if name == "task_manage" && args["action"] == "session" {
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
	value, err := app.workflow.Call(ctx, name, args)
	if name != "workspace_bootstrap" || err != nil {
		return value, err
	}
	result, ok := value.(map[string]any)
	if !ok {
		return value, nil
	}
	full := boolValue(args["full"])
	result["execution_mode"] = cfg.ExecutionMode
	if app.piext != nil {
		st := app.piext.Status()
		pi := map[string]any{}
		if full {
			if len(st.Tools) > 0 {
				tools := make([]map[string]string, 0, len(st.Tools))
				for _, t := range st.Tools {
					tools = append(tools, map[string]string{"name": "pi:" + t.Name, "description": t.Description})
				}
				pi["tools"] = tools
			}
			if len(st.Commands) > 0 {
				cmds := make([]map[string]string, 0, len(st.Commands))
				for _, c := range st.Commands {
					cmds = append(cmds, map[string]string{"name": c.Name, "description": c.Description})
				}
				pi["commands"] = cmds
			}
			if len(st.Skills) > 0 {
				skills := make([]map[string]string, 0, len(st.Skills))
				for _, sk := range st.Skills {
					skills = append(skills, map[string]string{"name": sk.Name, "description": sk.Description, "scope": sk.Scope})
				}
				pi["skills"] = skills
			}
		} else {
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
				names := make([]string, 0, len(st.Skills))
				for _, sk := range st.Skills {
					names = append(names, sk.Name)
				}
				pi["skill_count"] = len(names)
				pi["skill_names"] = names
			}
		}
		if len(pi) > 0 {
			result["pi_extensions"] = pi
		}
	}
	if full {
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
			gpuCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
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
	} else {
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
	}
	if state, ok := result["state"].(map[string]any); ok {
		jobList, jobErr := app.callJobs(ctx, "job_inspect", map[string]any{"tail_lines": 0})
		if jobErr == nil {
			running := make([]map[string]any, 0)
			for _, job := range firstRows(jobList, "jobs", 30) {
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
	return result, nil
}

func (app *application) callSessionHandoff(ctx context.Context, _ string, args map[string]any) (any, error) {
	cfg := app.currentConfig()
	projectID := strings.TrimSpace(stringValue(args["project_id"]))
	repoPath := strings.TrimSpace(stringValue(args["repo_path"]))
	if repoPath == "" {
		repoPath = "."
	}
	handoff := map[string]any{
		"ok":             true,
		"generated_at":   time.Now().UTC().Format(time.RFC3339),
		"workspace_root": cfg.WorkspaceRoot,
		"execution_mode": cfg.ExecutionMode,
	}
	var projectRows []map[string]any
	if projects, err := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"}); err == nil {
		projectRows = firstRows(projects, "projects", 30)
		handoff["projects"] = projectRows
	}
	taskArgs := map[string]any{"action": "list"}
	if projectID != "" {
		taskArgs["project_id"] = projectID
	}
	if tasks, err := app.workflow.Call(ctx, "task_manage", taskArgs); err == nil {
		handoff["tasks"] = firstRows(tasks, "tasks", 30)
	}
	jobArgs := map[string]any{"tail_lines": 0}
	if projectID != "" {
		jobArgs["project_id"] = projectID
	}
	if jobsRes, err := app.callJobs(ctx, "job_inspect", jobArgs); err == nil {
		handoff["jobs"] = compactHandoffJobs(firstRows(jobsRes, "jobs", 200))
	}
	if app.locks != nil {
		if active := app.locks.ActiveLeases(); len(active) > 0 {
			handoff["active_locks"] = active
		}
	}
	if repoRoot, err := hostpath.Resolve(cfg.WorkspaceRoot, repoPath, cfg.ExecutionMode == "host"); err == nil {
		if repo, err := gitops.New(repoRoot); err == nil {
			gitSummary := map[string]any{"repo_path": repoPath}
			if st, err := repo.Status(ctx, gitops.StatusOptions{}); err == nil {
				if st.Entries == nil {
					st.Entries = []gitops.StatusEntry{}
				}
				gitSummary["status"] = st
			}
			if diff, err := repo.Diff(ctx, gitops.DiffOptions{Stat: true}); err == nil {
				gitSummary["diff_files"] = diff.Files
			}
			if logRes, err := repo.Log(ctx, gitops.LogOptions{MaxCount: 5}); err == nil {
				gitSummary["recent_commits"] = logRes.Entries
			}
			handoff["git"] = gitSummary
		}
	}
	if _, hasGit := handoff["git"]; !hasGit && projectID == "" && repoPath == "." && len(projectRows) > 0 {
		projectGit := make([]map[string]any, 0, 5)
		for _, proj := range projectRows {
			if len(projectGit) >= 5 {
				break
			}
			pRoot := strings.TrimSpace(stringValue(proj["root_path"]))
			if pRoot == "" {
				continue
			}
			resolved, err := hostpath.Resolve(cfg.WorkspaceRoot, pRoot, cfg.ExecutionMode == "host")
			if err != nil {
				continue
			}
			repo, err := gitops.New(resolved)
			if err != nil {
				continue
			}
			entry := map[string]any{"repo_path": pRoot}
			if pid := strings.TrimSpace(stringValue(proj["id"])); pid != "" {
				entry["project_id"] = pid
			}
			if pname := strings.TrimSpace(stringValue(proj["name"])); pname != "" {
				entry["name"] = pname
			}
			if st, err := repo.Status(ctx, gitops.StatusOptions{}); err == nil {
				if st.Entries == nil {
					st.Entries = []gitops.StatusEntry{}
				}
				entry["status"] = st
			}
			if diff, err := repo.Diff(ctx, gitops.DiffOptions{Stat: true}); err == nil && len(diff.Files) > 0 {
				entry["diff_files"] = diff.Files
			}
			projectGit = append(projectGit, entry)
		}
		if len(projectGit) > 0 {
			handoff["git"] = map[string]any{"projects": projectGit}
		}
	}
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
		if len(st.Extensions) > 0 {
			pi["extensions"] = st.Extensions
		}
		if len(st.Tools) > 0 {
			pi["tools"] = st.Tools
		}
		if len(st.Commands) > 0 {
			pi["commands"] = st.Commands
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
			handoff["pi_extensions"] = pi
		}
	}
	if app.lsp != nil {
		all := app.lsp.Snapshot()
		active := make([]lsp.ServerStatus, 0, len(all))
		for _, srv := range all {
			if srv.Running || srv.Available {
				active = append(active, srv)
			}
		}
		handoff["lsp_servers"] = active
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
	return handoff, nil
}

func compactHandoffJobs(rows []map[string]any) []map[string]any {
	active := make([]map[string]any, 0)
	terminal := make([]map[string]any, 0, 5)
	for _, job := range rows {
		status := strings.TrimSpace(stringValue(job["status"]))
		isActive := status == "running" || status == "starting" || status == "queued"
		if !isActive && len(terminal) >= 5 {
			continue
		}
		compact := make(map[string]any, 7)
		for _, key := range []string{"id", "name", "status", "project_id", "started_at", "ended_at"} {
			if val := strings.TrimSpace(stringValue(job[key])); val != "" {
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

func (app *application) readFile(ctx context.Context, _ string, args map[string]any) (any, error) {
	start, exists := args["StartLine"].(int)
	if !exists {
		start = 1
	}
	converted := map[string]any{"path": args["Path"], "start_line": start}
	if end, exists := args["EndLine"].(int); exists {
		if start < 1 || end < start || end > 1<<30 || end-start >= 10000 {
			return nil, errors.New("read_file requires 1 ≤ StartLine ≤ EndLine ≤ 1073741824 and at most 10,000 lines")
		}
		converted["max_lines"] = end - start + 1
	}
	return app.compute.Call(ctx, "file_read", converted)
}

func newDesktop(cfg config) (*desktop.Manager, error) {
	socket := cfg.socketPath()
	legacySocket := filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "desktop-ipc", "cua-driver.sock")
	if socket == "" || filepath.Clean(socket) == legacySocket {
		socket = filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "desktop-go-ipc", "cua.sock")
	}
	return desktop.New(desktop.Config{Root: cfg.WorkspaceRoot, Display: cfg.DesktopDisplay, Resolution: cfg.DesktopResolution,
		ImageMode: cfg.CuaImageMode, SocketPath: socket, JPEGQuality: cfg.CuaJPEGQuality, MaxImageWidth: cfg.CuaMaxImageWidth})
}

func desktopEntrypoint(args []string) (int, bool) {
	handled, err := desktop.RunInternal(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1, true
	}
	return 0, handled
}

type desktopResult struct{ desktop.Result }

func (r desktopResult) ToolFailed() bool { return r.IsError }

func (r desktopResult) MCPToolResponse() gateway.ToolResponse {
	content := r.Content
	if content == nil {
		content = []desktop.Content{}
	}
	result := gateway.ToolResponse{Content: content, IsError: r.IsError}
	if r.StructuredContent != nil {
		result.StructuredContent = r.StructuredContent
		return result
	}
	var text []string
	for _, block := range content {
		if block.Type == "text" && block.Text != "" {
			text = append(text, block.Text)
		}
	}
	if len(text) == 1 {
		jsonText := json.RawMessage(text[0])
		if strings.HasPrefix(strings.TrimSpace(text[0]), "{") && json.Valid(jsonText) {
			result.StructuredContent = jsonText
			return result
		}
	}
	if len(text) != 0 {
		result.StructuredContent = map[string]string{"result": strings.Join(text, "\n")}
	}
	return result
}

func (app *application) callDesktop(ctx context.Context, name string, args map[string]any) (any, error) {
	if app.desktop == nil {
		if name == "desktop_manage" && args["action"] == "status" {
			return map[string]any{"ok": true, "running": false, "enabled": false}, nil
		}
		return nil, errors.New("desktop is disabled")
	}
	if taskID, _ := args["task_id"].(string); taskID != "" && strings.HasPrefix(name, "cua_") {
		if _, err := app.workflow.Call(ctx, "task_manage", map[string]any{"action": "get", "task_id": taskID}); err != nil {
			return nil, err
		}
		ctx = desktop.WithTaskID(ctx, taskID)
		delete(args, "task_id")
	}
	value, err := app.desktop.Call(ctx, name, args)
	if result, ok := value.(desktop.Result); ok {
		return desktopResult{result}, err
	}
	return value, err
}

func desktopCommand(ctx context.Context, cfg config, action, target string, out io.Writer) (int, error) {
	action, err := displayAction(action)
	if err != nil {
		return 2, err
	}
	if err := ensureStateDir(cfg); err != nil {
		return 1, err
	}
	manager, err := newDesktop(cfg)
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
	return commandResult(printJSON(out, value))
}

func (app *application) currentConfig() config {
	app.cfgMu.RLock()
	defer app.cfgMu.RUnlock()
	return app.cfg
}

func (app *application) updatePolicy(executionMode string, allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error {
	if executionMode == "" {
		executionMode = "sandbox"
	}
	trimmedCDPURL := strings.TrimSpace(cdpURL)
	if trimmedCDPURL != "" {
		if err := cdp.ValidateLoopbackURL(trimmedCDPURL); err != nil {
			return err
		}
	}
	if err := app.compute.SetPolicy(executionMode, allowNetwork, allowGPU, allowGit); err != nil {
		return err
	}
	if app.cdp != nil && trimmedCDPURL != "" {
		if err := app.cdp.SetURL(trimmedCDPURL); err != nil {
			return err
		}
	}
	app.cfgMu.Lock()
	app.cfg.ExecutionMode = executionMode
	app.cfg.AllowNetwork = allowNetwork
	app.cfg.AllowGPU = allowGPU
	app.cfg.AllowGit = allowGit
	if trimmedCDPURL != "" {
		app.cfg.CDPURL = strings.TrimRight(trimmedCDPURL, "/")
	}
	cfgSnapshot := app.cfg
	cfgPath := app.configPath
	app.cfgMu.Unlock()
	if persist && cfgPath != "" {
		if err := writeConfig(cfgSnapshot, cfgPath, true); err != nil {
			return fmt.Errorf("save config.toml: %w", err)
		}
	}
	if app.dispatch != nil {
		app.dispatch.record("policy_update", "", true, time.Now())
	}
	return nil
}

func (app *application) reloadConfig() error {
	cur := app.currentConfig()
	next, _, err := loadConfig(cur.WorkspaceRoot, app.configPath, os.Getenv)
	if err != nil {
		if app.dispatch != nil {
			app.dispatch.record("config_reload_error", "", false, time.Now())
		}
		return err
	}
	if err := app.updatePolicy(next.ExecutionMode, next.AllowNetwork, next.AllowGPU, next.AllowGit, next.CDPURL, false); err != nil {
		return err
	}
	if app.dispatch != nil {
		app.dispatch.record("config_reload", "", true, time.Now())
	}
	return nil
}

func (app *application) health(context.Context) (any, error) {
	cfg := app.currentConfig()
	_, bwrapErr := exec.LookPath("bwrap")
	hostMode := cfg.ExecutionMode == "host"
	ok := hostMode || bwrapErr == nil
	status := "ok"
	if !ok {
		status = "degraded"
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
		"ok": ok, "status": status, "execution_mode": cfg.ExecutionMode,
		"allow_git": cfg.AllowGit, "allow_network": cfg.AllowNetwork, "allow_gpu": cfg.AllowGPU,
		"sandbox":         map[string]bool{"bwrap": bwrapErr == nil},
		"pty_active":      ptyActive,
		"lsp_running":     lspRunning,
		"desktop_enabled": app.desktop != nil, "pi_extensions_enabled": app.piext != nil, "emergency_stop": app.dispatch.latch.Err() != nil,
		"uptime_sec": time.Since(app.started).Seconds(),
	}, nil
}

func serve(ctx context.Context, cfg config, configPath string, noDesktop, resetJobStop bool, level string, out io.Writer, ready *os.File) (err error) {
	var gatewayListener net.Listener
	if cfg.UnixSocket != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.UnixSocket), 0o750); err != nil {
			return fmt.Errorf("create unix socket dir: %w", err)
		}
		_ = os.Remove(cfg.UnixSocket)
		gatewayListener, err = net.Listen("unix", cfg.UnixSocket)
		if err != nil {
			return fmt.Errorf("listen for MCP on unix socket: %w", err)
		}
		if chmodErr := os.Chmod(cfg.UnixSocket, 0o660); chmodErr != nil {
			gatewayListener.Close()
			_ = os.Remove(cfg.UnixSocket)
			return fmt.Errorf("chmod unix socket: %w", chmodErr)
		}
		defer os.Remove(cfg.UnixSocket)
	} else {
		gatewayListener, err = net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
		if err != nil {
			return fmt.Errorf("listen for MCP: %w", err)
		}
	}
	defer gatewayListener.Close()
	dashboardPort := cfg.DashboardPort
	if cfg.UnixSocket != "" {
		dashboardPort = 0
	}
	dashboardListener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(dashboardPort)))
	if err != nil {
		return fmt.Errorf("listen for loopback dashboard: %w", err)
	}
	defer dashboardListener.Close()
	if noDesktop {
		cfg.DisableDesktop = true
	}
	app, err := newApplication(cfg, noDesktop)
	if err != nil {
		return err
	}
	app.configPath = configPath
	defer func() { err = errors.Join(err, app.close()) }()
	dashboardAddr := dashboardListener.Addr().String()
	dashboard, err := newDashboardWithActions(dashboardAddr, app.dispatch, app.dashboardData, app.dashboardActions())
	if err != nil {
		return err
	}
	if resetJobStop {
		if err := app.jobs.ResetStop(); err != nil {
			return fmt.Errorf("reset job admission: %w", err)
		}
	}
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	sighup := make(chan os.Signal, 2)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)
	go func() {
		for {
			select {
			case <-base.Done():
				return
			case <-sighup:
				if rErr := app.reloadConfig(); rErr != nil && (level == "debug" || level == "info" || level == "warning") {
					log.Printf("config reload failed: %v", rErr)
				} else if level == "debug" || level == "info" {
					log.Printf("reloaded config live (execution_mode=%s)", app.currentConfig().ExecutionMode)
				}
			}
		}
	}()
	mcpHTTP := httpServer(base, app.gateway)
	localHTTP := httpServer(base, dashboard)
	errs := make(chan error, 2)
	go func() { errs <- mcpHTTP.Serve(gatewayListener) }()
	go func() { errs <- localHTTP.Serve(dashboardListener) }()
	if ready != nil {
		_, writeErr := io.WriteString(ready, "ready\n")
		if err := errors.Join(writeErr, ready.Close()); err != nil {
			return errors.Join(fmt.Errorf("notify supervisor: %w", err), mcpHTTP.Close(), localHTTP.Close())
		}
	}
	app.dispatch.record("server_start", "", true, app.started)
	if level == "info" || level == "debug" {
		fmt.Fprintf(out, "MCP %s/mcp\nDashboard http://%s/\n", localURL(cfg), dashboardAddr)
	}
	desktopStartup := make(chan struct{})
	go func() {
		defer close(desktopStartup)
		if app.desktop != nil {
			started := time.Now()
			call, err := app.dispatch.prepare("desktop_manage", map[string]any{"action": "start"})
			if err == nil {
				var value any
				value, err = app.dispatch.execute(base, call, false)
				if !errors.Is(err, desktop.ErrDriverUnavailable) {
					app.dispatch.record("operation", call.op.Name, callSucceeded(value, err), started)
				}
			}
			if err != nil && base.Err() == nil && app.dispatch.latch.Err() == nil {
				logEnabled := level == "debug" || level == "info" || level == "warning"
				if errors.Is(err, desktop.ErrDriverUnavailable) {
					if logEnabled {
						log.Printf("optional desktop skipped: %v", err)
					}
					return
				}
				app.dispatch.record("desktop_unavailable", "", false, started)
				if logEnabled {
					log.Printf("desktop startup failed: %v", err)
				}
			}
		}
	}()
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	cancel()
	<-desktopStartup
	shutdown, release := context.WithTimeout(context.Background(), 10*time.Second)
	defer release()
	app.dispatch.record("server_shutdown", "", true, time.Now())
	return errors.Join(err, mcpHTTP.Shutdown(shutdown), localHTTP.Shutdown(shutdown))
}

func httpServer(base context.Context, handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return base }}
}
