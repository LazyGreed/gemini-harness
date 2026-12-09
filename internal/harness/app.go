// Package harness composes the Gemini Harness runtime subsystems, dispatcher,
// gateway, dashboard, and lifecycle orchestration.
package harness

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/idempotency"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
	"github.com/LazyGreed/gemini-harness/internal/locks"
	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/pty"
	"github.com/LazyGreed/gemini-harness/internal/release"
	"github.com/LazyGreed/gemini-harness/internal/routing"
	"github.com/LazyGreed/gemini-harness/internal/search"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

var errProjectImportBusy = errors.New("workspace is importing a GitHub project; retry when it finishes")

// Application owns the initialized runtime subsystems and MCP dispatch/gateway pipeline.
type Application struct {
	cfgMu          sync.RWMutex
	cfg            config.Config
	configPath     string
	version        string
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
	dispatch       *dispatch.Dispatcher
	gateway        *gateway.Server
	started        time.Time
	jobsStopFailed atomic.Bool

	// Publishing a clone adds Git metadata that existing sandbox mounts cannot mask.
	projectImport sync.RWMutex
}

func computeConfig(cfg config.Config, root string) compute.Config {
	return compute.Config{
		Root: root, ExecutionMode: string(cfg.ExecutionMode), AllowGPU: cfg.AllowGPU, AllowNetwork: cfg.AllowNetwork, AllowGit: cfg.AllowGit,
		DefaultTimeoutSec: cfg.DefaultTimeoutSec, MaxTimeoutSec: cfg.MaxTimeoutSec, MaxOutputChars: cfg.MaxOutputChars,
		TasksMax: cfg.TasksMax, MemoryMax: cfg.MemoryMax, TmpSize: cfg.TmpSize, TmpHostPath: cfg.TmpHostPath, CPUQuota: cfg.CPUQuota,
		RequireAggregateLimits: cfg.RequireAggregateLimits,
	}
}

// New initializes all runtime subsystems, builds the operation catalog, and creates the MCP gateway.
func New(cfg config.Config, noDesktop bool) (_ *Application, err error) {
	if err = config.EnsureStateDir(cfg); err != nil {
		return nil, err
	}
	app := &Application{
		cfg:     cfg,
		version: release.Version,
		started: time.Now(),
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, app.Close())
		}
	}()
	if err = app.initCoreSubsystems(cfg, noDesktop); err != nil {
		return nil, err
	}
	if err = app.initPiExtensions(cfg); err != nil {
		return nil, err
	}
	app.wireSubsystemExecutionMode()
	app.initIdempotency(cfg)
	app.wireWorkflowValidators()
	if err = app.initDispatchAndGateway(cfg); err != nil {
		return nil, err
	}
	return app, nil
}

// NewWorkflowTestApp creates a lightweight Application for testing RunWorkflow deadlines in isolation.
func NewWorkflowTestApp(cfg config.Config) *Application {
	return &Application{cfg: cfg, version: release.Version}
}

func (app *Application) initCoreSubsystems(cfg config.Config, noDesktop bool) error {
	primaryCompute := computeConfig(cfg, cfg.WorkspaceRoot)
	primaryCompute.RepositoryRoots = cfg.RepositoryRoots
	var err error
	if app.compute, err = compute.New(primaryCompute); err != nil {
		return err
	}
	if cfg.TrustCloudflare && !config.IsLoopback(cfg.Host) {
		return errors.New("trust_cloudflare requires a loopback MCP listener")
	}
	if !noDesktop && !cfg.DisableDesktop {
		if app.desktop, err = NewDesktop(cfg); err != nil {
			return err
		}
	}
	app.jobs, err = jobs.NewWithOptions(cfg.WorkspaceRoot, app.jobCommand, jobs.Options{
		AllowGPU: cfg.AllowGPU, AllowNetwork: cfg.AllowNetwork, ManageNetwork: true,
		MaxRunning: cfg.MaxRunningJobs, MaxQueued: cfg.MaxQueuedJobs,
		ReleaseCommandFiles: compute.ReleaseCommandFiles,
	})
	if err != nil {
		return err
	}
	if app.locks, err = locks.New(cfg.WorkspaceRoot); err != nil {
		return err
	}
	app.locks.SetJobActiveChecker(app.jobs.IsJobActive)
	if app.workflow, err = workflow.New(cfg.WorkspaceRoot, app.RunWorkflow); err != nil {
		return err
	}
	if app.pty, err = pty.New(cfg.WorkspaceRoot); err != nil {
		return err
	}
	if app.lsp, err = lsp.New(cfg.WorkspaceRoot); err != nil {
		return err
	}
	if app.search, err = search.New(cfg.WorkspaceRoot); err != nil {
		return err
	}
	if app.cdp, err = cdp.New(cfg.WorkspaceRoot, cfg.CDPURL); err != nil {
		return err
	}
	app.checkpoint, err = checkpoint.New(cfg.WorkspaceRoot)
	return err
}

func (app *Application) initPiExtensions(cfg config.Config) error {
	if !cfg.EnablePiExtensions {
		return nil
	}
	mode := piext.ExecutionSandbox
	if cfg.ExecutionMode.IsHost() {
		mode = piext.ExecutionHost
	}
	var err error
	app.piext, err = piext.New(piext.Config{
		WorkspaceRoot:  cfg.WorkspaceRoot,
		ExtensionPaths: cfg.PiExtensionPaths,
		ExecutionMode:  mode,
	})
	if err != nil {
		return err
	}
	reloadCtx, reloadCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer reloadCancel()
	if rErr := app.piext.Reload(reloadCtx); rErr != nil {
		log.Printf("piext initial reload failed: %v", rErr)
	}
	return nil
}

// ExecutionMode returns the live typed execution mode reported by compute.
func (app *Application) ExecutionMode() config.ExecutionMode {
	if app.compute == nil {
		return app.Config().ExecutionMode.Normalize()
	}
	mode, _, _, _ := app.compute.Policy()
	return config.ExecutionMode(mode).Normalize()
}

func (app *Application) hostModeFunc() func() bool {
	return func() bool {
		return app.ExecutionMode().IsHost()
	}
}

func (app *Application) wireSubsystemExecutionMode() {
	hostMode := app.hostModeFunc()
	app.pty.SetHostMode(hostMode)
	app.lsp.SetHostMode(hostMode)
	app.cdp.SetHostMode(hostMode)
	app.search.SetHostMode(hostMode)
}

func (app *Application) initIdempotency(cfg config.Config) {
	idemWAL := filepath.Join(cfg.WorkspaceRoot, ".harness", "state", "idempotency.jsonl")
	store, err := idempotency.NewPersistent(idemWAL, 0, 0)
	if err != nil {
		log.Printf("idempotency WAL unavailable (%s), falling back to in-memory store: %v", idemWAL, err)
		app.idempotency = idempotency.New(0, 0)
		return
	}
	app.idempotency = store
}

func (app *Application) wireWorkflowValidators() {
	app.workflow.SetWorktreeRootValidator(app.compute.CheckWorktreeRoot)
	app.workflow.SetProjectMetadataEnroller(app.compute.EnrollProjectMetadata)
	if app.desktop != nil {
		app.workflow.SetGUIEvidenceValidator(app.desktop.ValidateTaskEvidence)
	}
}

func (app *Application) initDispatchAndGateway(cfg config.Config) error {
	ops := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(cfg.DefaultTimeoutSec, cfg.ExecutionMode), cfg)
	if !cfg.DisableDesktop {
		cuaOps, err := dispatch.DesktopCatalog(desktop.Names())
		if err != nil {
			return err
		}
		ops = append(ops, cuaOps...)
	}
	if cfg.ToolMode == "antigravity" {
		ops = append(ops, dispatch.ReadFileSignature())
	}
	catalog := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		if _, exists := catalog[op.Name]; exists {
			return fmt.Errorf("duplicate operation %s", op.Name)
		}
		catalog[op.Name] = op
	}
	published := dispatch.ToolSignatures(cfg.ToolMode, catalog, cfg.ExecutionMode)
	app.initCodeMode(cfg, catalog)
	app.dispatch = dispatch.New(ops, published, map[string]dispatch.CallBackend{
		"compute": app.callCompute, "code": app.callCompute, "read_file": app.readFile,
		"jobs": app.callJobs, "locks": app.locks.Call, "workflow": app.CallWorkflow, "desktop": app.callDesktop,
		"pty": app.pty.Call, "lsp": app.lsp.Call, "cdp": app.cdp.Call,
		"checkpoint": app.checkpoint.Call, "codemode": app.codemode.Call,
		"gitops": app.callGitOps, "search": app.search.Call, "piext": app.CallPiExt,
		"piext_direct": app.callPiExtDirect, "config_reload": app.callConfigReload,
		"handoff": app.CallSessionHandoff, "devtools": app.callDevTools,
	}, audit.NewForConfig(cfg), app.Stop)
	app.dispatch.SetIdempotency(app.idempotency)
	app.dispatch.SetProjectRouter(func(ctx context.Context, opName string, args map[string]any) (map[string]any, error) {
		return routing.ApplyProjectRouting(ctx, opName, args, app.ResolveProjectRoot)
	})
	if app.piext != nil {
		app.wirePiExtHooks()
	}
	var err error
	app.gateway, err = gateway.New(gateway.Config{
		Root: cfg.WorkspaceRoot, PublicURL: cfg.PublicURL, Hosts: GatewayHosts(cfg), Tools: dispatch.GatewayTools(published, cfg.StructuredOutput),
		Call: app.dispatch.Call, Resources: WorkspaceResources, ReadResource: app.ReadResource, Health: app.Health,
		StaticRedirectURIs: cfg.StaticRedirectURIs, TrustCloudflare: cfg.TrustCloudflare, TrustedProxy: cfg.TrustedProxy,
	})
	return err
}

func (app *Application) initCodeMode(cfg config.Config, catalog map[string]dispatch.Operation) {
	app.codemode = codemode.New(
		cfg.WorkspaceRoot,
		func(ctx context.Context, name string, args map[string]any) (any, error) {
			if _, exists := app.dispatch.CatalogOperation(name); !exists {
				return nil, app.dispatch.UnknownOperationError(name)
			}
			call, err := app.dispatch.Prepare(name, args)
			if err != nil {
				return nil, err
			}
			started := time.Now()
			val, callErr := app.dispatch.Execute(ctx, call, call.Op.ReadOnly)
			app.dispatch.RecordValue("operation", name, dispatch.CallSucceeded(val, callErr), started, val)
			return val, callErr
		},
		func() []codemode.ToolSpec {
			specs := make([]codemode.ToolSpec, 0, len(catalog))
			for _, op := range dispatch.SortedOperations(catalog) {
				if op.HideFromDescribe() || op.Name == "codemode" {
					continue
				}
				specs = append(specs, codemode.ToolSpec{Name: op.Name, Description: op.Description, ReadOnly: op.ReadOnly})
			}
			return specs
		},
		func(name string) (any, error) {
			return app.dispatch.Call(context.Background(), "describe", map[string]any{"name": name})
		},
	)
	app.codemode.SetHostMode(app.hostModeFunc())
}

func (app *Application) wirePiExtHooks() {
	app.dispatch.SetBeforeTool(app.interceptPiToolCall)
	app.dispatch.SetAfterTool(app.processPiToolResult)
	app.dispatch.SetDescribeExtra(func() map[string]any {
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
	})
	app.dispatch.SetPiExtLookup(func(toolName string) (dispatch.Operation, bool) {
		for _, t := range app.piext.Tools() {
			if t.Name == toolName {
				desc := t.Description
				if desc == "" {
					desc = "Pi extension tool from " + t.Extension
				}
				return dispatch.NewPiToolOperation(t.Name, desc, t.InputSchema), true
			}
		}
		return dispatch.Operation{}, false
	})
}

// ResolveProjectRoot returns the root path registered for projectID.
func (app *Application) ResolveProjectRoot(ctx context.Context, projectID string) (string, error) {
	return routing.ResolveProjectRoot(ctx, func(ctx context.Context) (any, error) {
		return app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"})
	}, projectID)
}

// Config returns a copy of the live configuration.
func (app *Application) Config() config.Config {
	app.cfgMu.RLock()
	defer app.cfgMu.RUnlock()
	return app.cfg
}

// SetConfigPath sets the TOML path used for live reload and policy persistence.
func (app *Application) SetConfigPath(path string) {
	app.cfgMu.Lock()
	defer app.cfgMu.Unlock()
	app.configPath = path
}

// SetVersion sets the version string displayed in the Control Center dashboard.
func (app *Application) SetVersion(version string) {
	app.cfgMu.Lock()
	defer app.cfgMu.Unlock()
	app.version = strings.TrimPrefix(strings.TrimSpace(version), "v")
}

// Dispatch returns the application's tool dispatcher.
func (app *Application) Dispatch() *dispatch.Dispatcher { return app.dispatch }

// Gateway returns the application's MCP HTTP server.
func (app *Application) Gateway() *gateway.Server { return app.gateway }

// Compute returns the application's compute engine.
func (app *Application) Compute() *compute.Engine { return app.compute }

// Workflow returns the application's workflow manager.
func (app *Application) Workflow() *workflow.Manager { return app.workflow }

// Jobs returns the application's background job manager.
func (app *Application) Jobs() *jobs.Manager { return app.jobs }

// CDP returns the application's Chrome DevTools client.
func (app *Application) CDP() *cdp.Client { return app.cdp }

// PiExt returns the application's Pi extensions manager (nil if disabled).
func (app *Application) PiExt() *piext.Manager { return app.piext }

// TryLockProjectImport acquires an exclusive project-import admission lock if idle.
func (app *Application) TryLockProjectImport() bool { return app.projectImport.TryLock() }

// UnlockProjectImport releases the exclusive project-import admission lock.
func (app *Application) UnlockProjectImport() { app.projectImport.Unlock() }

// TryRLockProjectImport acquires a shared compute/job admission lock if no import is running.
func (app *Application) TryRLockProjectImport() bool { return app.projectImport.TryRLock() }

// RUnlockProjectImport releases a shared compute/job admission lock.
func (app *Application) RUnlockProjectImport() { app.projectImport.RUnlock() }

// NewDashboard constructs the Control Center HTTP handler bound to host.
func (app *Application) NewDashboard(host string, withActions bool) (*dashboard.Dashboard, error) {
	if withActions {
		return dashboard.NewWithActions(host, app.dispatch, app.DashboardData, app.DashboardActions())
	}
	return dashboard.New(host, app.dispatch, app.DashboardData)
}

// Close shuts down all initialized subsystems and returns any joined errors.
func (app *Application) Close() error {
	if app.dispatch != nil && app.dispatch.IsStopped() {
		<-app.dispatch.StoppedChan()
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

// Stop halts active compute, PTYs, jobs, desktop, and workflow execution during emergency stop.
func (app *Application) Stop() {
	app.compute.Stop()
	if app.pty != nil {
		app.pty.Stop()
	}
	var stopping sync.WaitGroup
	stopping.Go(func() {
		started := time.Now()
		if err := app.jobs.Stop(); err != nil {
			app.jobsStopFailed.Store(true)
			app.dispatch.Record("job_stop_error", "", false, started)
		}
	})
	if app.desktop != nil {
		stopping.Go(func() {
			started := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			value, err := app.desktop.Call(ctx, "desktop_manage", map[string]any{"action": "stop"})
			if !dispatch.CallSucceeded(value, err) {
				app.dispatch.Record("stop_error", "", false, started)
			}
		})
	}
	app.workflow.Stop()
	stopping.Wait()
}

// UpdatePolicy validates and applies live execution policy changes without restarting.
func (app *Application) UpdatePolicy(executionMode string, allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error {
	mode := config.ExecutionMode(executionMode).Normalize()
	if !mode.Valid() {
		return errors.New("execution_mode must be sandbox or host")
	}
	trimmedCDPURL := strings.TrimSpace(cdpURL)
	if trimmedCDPURL != "" {
		if err := cdp.ValidateLoopbackURL(trimmedCDPURL); err != nil {
			return err
		}
	}
	if err := app.compute.SetPolicy(string(mode), allowNetwork, allowGPU, allowGit); err != nil {
		return err
	}
	if app.cdp != nil && trimmedCDPURL != "" {
		if err := app.cdp.SetURL(trimmedCDPURL); err != nil {
			return err
		}
	}
	app.cfgMu.Lock()
	app.cfg.ExecutionMode = mode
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
		if err := config.Write(cfgSnapshot, cfgPath, true); err != nil {
			return fmt.Errorf("save config.toml: %w", err)
		}
	}
	if app.dispatch != nil {
		app.dispatch.Record("policy_update", "", true, time.Now())
	}
	return nil
}

// ReloadConfig reloads config.toml and applies updated policy flags live.
func (app *Application) ReloadConfig() error {
	app.cfgMu.RLock()
	cur := app.cfg
	cfgPath := app.configPath
	app.cfgMu.RUnlock()
	next, _, err := config.Load(cur.WorkspaceRoot, cfgPath, os.Getenv)
	if err != nil {
		if app.dispatch != nil {
			app.dispatch.Record("config_reload_error", "", false, time.Now())
		}
		return err
	}
	if err := app.UpdatePolicy(string(next.ExecutionMode), next.AllowNetwork, next.AllowGPU, next.AllowGit, next.CDPURL, false); err != nil {
		return err
	}
	if app.dispatch != nil {
		app.dispatch.Record("config_reload", "", true, time.Now())
	}
	return nil
}

// Health returns a runtime health summary for the /healthz endpoint.
func (app *Application) Health(context.Context) (any, error) {
	cfg := app.Config()
	_, bwrapErr := exec.LookPath("bwrap")
	hostMode := cfg.IsHostMode()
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
		"ok": ok, "status": status, "execution_mode": string(cfg.ExecutionMode),
		"allow_git": cfg.AllowGit, "allow_network": cfg.AllowNetwork, "allow_gpu": cfg.AllowGPU,
		"sandbox":         map[string]bool{"bwrap": bwrapErr == nil},
		"pty_active":      ptyActive,
		"lsp_running":     lspRunning,
		"desktop_enabled": app.desktop != nil, "pi_extensions_enabled": app.piext != nil,
		"emergency_stop": app.dispatch.IsStopped(),
		"uptime_sec":     time.Since(app.started).Seconds(),
	}, nil
}
