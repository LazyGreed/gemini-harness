// Package harness composes the Gemini Harness runtime subsystems, dispatcher,
// gateway, dashboard, and lifecycle orchestration.
package harness

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/adaptive"
	"github.com/LazyGreed/gemini-harness/internal/artifacts"
	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/contextmode"
	"github.com/LazyGreed/gemini-harness/internal/dashboard"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/idempotency"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
	"github.com/LazyGreed/gemini-harness/internal/locks"
	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/internal/masking"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/pty"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/receipts"
	"github.com/LazyGreed/gemini-harness/internal/release"
	"github.com/LazyGreed/gemini-harness/internal/routing"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
	"github.com/LazyGreed/gemini-harness/internal/search"
	"github.com/LazyGreed/gemini-harness/internal/semantic"
	"github.com/LazyGreed/gemini-harness/internal/teamboard"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

// Application owns the initialized runtime subsystems and MCP dispatch/gateway pipeline.
type Application struct {
	cfgMu             sync.RWMutex
	settingsMu        sync.Mutex
	cfg               config.Config
	configPath        string
	cliOverrides      map[string]config.CLIOverride
	version           string
	compute           *compute.Engine
	desktop           *desktop.Manager
	jobs              *jobs.Manager
	locks             *locks.Manager
	teamboard         *teamboard.Manager
	workflow          *workflow.Manager
	pty               *pty.Manager
	lsp               *lsp.Manager
	search            *search.Searcher
	cdp               *cdp.Client
	checkpoint        *checkpoint.Manager
	codemode          *codemode.Runner
	piext             *piext.Manager
	quarantineMu      sync.Mutex
	quarantine        *quarantine.Store
	quarantinePath    string
	contextmode       *contextmode.Store
	masking           *masking.RuleSet
	artifacts         *artifacts.Store
	semantic          *semantic.Index
	externalSemantic  map[string]*semantic.Index
	semanticMu        sync.Mutex
	semanticReady     bool
	machines          *routing.MachineRegistry
	machineExec       *routing.MachineExecutor
	adaptive          *adaptive.Planner
	receipts          *receipts.Builder
	idempotency       *idempotency.Store
	secretVault       *masking.SecretVault
	secretMasking     atomic.Bool
	dispatch          atomic.Pointer[dispatch.Dispatcher]
	estopMu           sync.Mutex
	estopEpoch        uint64
	estopStopping     int
	estopStopDone     chan struct{}
	closed            bool
	dispatchOps       []dispatch.Operation
	dispatchPublished []dispatch.Operation
	dispatchAudit     *audit.Log
	gateway           *gateway.Server
	started           time.Time
	jobsStopFailed    atomic.Bool

	projectImport sync.Mutex
}

func computeConfig(cfg config.Config, root string) compute.Config {
	return compute.Config{
		Root: root, ExecutionMode: string(cfg.ExecutionMode.Normalize()),
		AllowGPU: cfg.AllowGPU, AllowNetwork: cfg.AllowNetwork, AllowGit: cfg.AllowGit,
		DefaultTimeoutSec: cfg.DefaultTimeoutSec, MaxTimeoutSec: cfg.MaxTimeoutSec, MaxOutputChars: cfg.MaxOutputChars,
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
	app.secretMasking.Store(cfg.EnableSecretMasking)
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
	app := &Application{cfg: cfg, version: release.Version}
	app.secretMasking.Store(cfg.EnableSecretMasking)
	return app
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
	if !noDesktop && !cfg.DisableDesktop && cfg.IsHostMode() {
		if app.desktop, err = NewDesktop(cfg); err != nil {
			return err
		}
	}
	app.jobs, err = jobs.NewWithOptions(cfg.WorkspaceRoot, app.jobCommand, jobs.Options{
		AllowGPU: cfg.AllowGPU, AllowNetwork: cfg.AllowNetwork, ManageNetwork: true,
		AutoResumeUnclean: cfg.AutoResumeUnclean,
		MaxRunning:        cfg.MaxRunningJobs, MaxQueued: cfg.MaxQueuedJobs,
		ReleaseCommandFiles: compute.ReleaseCommandFiles,
	})
	if err != nil {
		return err
	}
	if app.jobs.UncleanAutoRecovered() {
		log.Printf("jobs: auto-resumed unclean shutdown (0 active jobs remaining)")
	}
	if app.locks, err = locks.New(cfg.WorkspaceRoot); err != nil {
		return err
	}
	app.locks.SetJobActiveChecker(app.jobs.IsJobActive)
	if app.teamboard, err = teamboard.New(cfg.WorkspaceRoot, teamboard.Options{
		MaxMessages:        cfg.TeamBoardMaxMessages,
		DefaultLeaseTTLSec: cfg.TeamBoardDefaultLeaseSec,
	}); err != nil {
		return err
	}
	app.quarantinePath = filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "contract-pins.json")
	if app.quarantine, err = quarantine.OpenStore(app.quarantinePath, quarantine.PolicyAutoBaseline); err != nil {
		return fmt.Errorf("init quarantine store: %w", err)
	}
	if app.workflow, err = workflow.New(cfg.WorkspaceRoot, app.RunWorkflow, workflow.WithQuarantineStore(app.quarantine)); err != nil {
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
	if app.checkpoint, err = checkpoint.New(cfg.WorkspaceRoot); err != nil {
		return err
	}
	return app.initCapabilitySubsystems(cfg)
}

func (app *Application) initCapabilitySubsystems(cfg config.Config) error {
	stateRoot := filepath.Join(cfg.WorkspaceRoot, ".harness", "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return fmt.Errorf("init state root: %w", err)
	}
	_ = os.Chmod(stateRoot, 0o700)
	var err error
	if app.contextmode, err = contextmode.NewStore(filepath.Join(stateRoot, "contextmode"), contextmode.DefaultIndexOptions()); err != nil {
		return fmt.Errorf("init contextmode store: %w", err)
	}
	app.masking = masking.DefaultRuleSet()
	if app.artifacts, err = artifacts.NewStore(filepath.Join(stateRoot, "artifacts")); err != nil {
		return fmt.Errorf("init artifacts store: %w", err)
	}
	if app.semantic, err = semantic.NewIndex(semantic.IndexOptions{
		Root:      cfg.WorkspaceRoot,
		StatePath: filepath.Join(stateRoot, "semantic-index.json"),
	}); err != nil {
		return fmt.Errorf("init semantic index: %w", err)
	}
	if app.machines, err = routing.NewMachineRegistry(filepath.Join(stateRoot, "machines.json")); err != nil {
		return fmt.Errorf("init machine registry: %w", err)
	}
	app.machineExec = routing.NewMachineExecutor(app.machines)
	app.adaptive = adaptive.DefaultPlanner()
	app.secretVault = masking.NewSecretVault()
	logStore, err := receipts.NewLogStore(filepath.Join(stateRoot, "receipts"))
	if err != nil {
		return fmt.Errorf("init receipts log store: %w", err)
	}
	app.receipts = receipts.NewBuilder(receipts.WithLogStore(logStore))
	return nil
}

func (app *Application) initPiExtensions(cfg config.Config) error {
	if !cfg.EnablePiExtensions {
		return nil
	}
	var err error
	app.piext, err = piext.New(piext.Config{
		WorkspaceRoot:  cfg.WorkspaceRoot,
		ExtensionPaths: cfg.PiExtensionPaths,
		ExecutionMode:  string(cfg.ExecutionMode.Normalize()),
	})
	if err != nil {
		return err
	}
	if store := app.QuarantineStore(); store != nil {
		app.piext.SetQuarantineStore(store)
	}
	reloadCtx, reloadCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer reloadCancel()
	if rErr := app.piext.Reload(reloadCtx); rErr != nil {
		log.Printf("piext initial reload failed: %v", rErr)
	}
	return nil
}

// ExecutionMode returns the active execution mode for this process.
func (app *Application) ExecutionMode() config.ExecutionMode {
	app.cfgMu.RLock()
	defer app.cfgMu.RUnlock()
	return app.cfg.ExecutionMode.Normalize()
}

func (app *Application) hostModeFunc() func() bool {
	return func() bool { return app.ExecutionMode().IsHost() }
}

func (app *Application) wireSubsystemExecutionMode() {
	hostMode := app.hostModeFunc()
	app.jobs.SetHostMode(hostMode)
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

func (app *Application) buildCatalog(cfg config.Config) ([]dispatch.Operation, []dispatch.Operation, map[string]dispatch.Operation, error) {
	ops := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(cfg.DefaultTimeoutSec, cfg.ExecutionMode.Normalize()), cfg)
	if !cfg.DisableDesktop && cfg.IsHostMode() {
		cuaOps, err := dispatch.DesktopCatalog(desktop.Names())
		if err != nil {
			return nil, nil, nil, err
		}
		ops = append(ops, cuaOps...)
	}
	if cfg.ToolMode == "antigravity" {
		ops = append(ops, dispatch.ReadFileSignature())
	}
	catalog := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		if _, exists := catalog[op.Name]; exists {
			return nil, nil, nil, fmt.Errorf("duplicate operation %s", op.Name)
		}
		catalog[op.Name] = op
	}
	published := dispatch.ToolSignatures(cfg.ToolMode, catalog)
	return ops, published, catalog, nil
}

func (app *Application) initDispatchAndGateway(cfg config.Config) error {
	ops, published, _, err := app.buildCatalog(cfg)
	if err != nil {
		return err
	}
	app.dispatchOps = ops
	app.dispatchPublished = published
	app.dispatchAudit = audit.NewForConfig(cfg)
	if truncated, recErr := app.dispatchAudit.Recover(); recErr != nil {
		log.Printf("audit: recovery warning: %v", recErr)
	} else if truncated > 0 {
		log.Printf("audit: truncated %d corrupt/torn tail bytes during recovery", truncated)
	}
	if app.jobs != nil && app.jobs.UncleanAutoRecovered() {
		if err := app.dispatchAudit.WriteDurable("jobs_unclean_auto_recovered", "jobs", true, time.Now(), 0); err != nil {
			log.Printf("audit: record unclean job recovery failed: %v", err)
		}
	}
	app.initCodeMode(cfg)
	app.dispatch.Store(app.buildDispatcher(ops, published, app.dispatchAudit))
	app.gateway, err = gateway.New(gateway.Config{
		Root: cfg.WorkspaceRoot, PublicURL: cfg.PublicURL, Hosts: GatewayHosts(cfg), Tools: dispatch.GatewayTools(published, cfg.StructuredOutput),
		Call: func(ctx context.Context, tool string, args map[string]any) (any, error) {
			return app.Dispatch().Call(ctx, tool, args)
		}, Piggyback: app.teamBoardPiggyback, Resources: WorkspaceResources, ResourceTemplates: WorkspaceResourceTemplates,
		ReadResource: app.ReadResource, ListPrompts: app.ListPrompts, GetPrompt: app.GetPrompt, Health: app.Health,
		StaticRedirectURIs: cfg.StaticRedirectURIs, TrustCloudflare: cfg.TrustCloudflare, TrustedProxy: cfg.TrustedProxy, UnixSocket: cfg.UnixSocket, TrustedProxyToken: cfg.TrustedProxyToken,
	})
	return err
}

func (app *Application) buildDispatcher(ops, published []dispatch.Operation, auditLog *audit.Log) *dispatch.Dispatcher {
	d := dispatch.New(ops, published, map[string]dispatch.CallBackend{
		"compute": app.callCompute, "code": app.callCompute, "read_file": app.readFile,
		"jobs": app.callJobs, "locks": app.locks.Call, "teamboard": app.callTeamBoard, "workflow": app.CallWorkflow, "desktop": app.callDesktop,
		"pty": app.callPTY, "lsp": app.lsp.Call, "cdp": app.callCDP,
		"checkpoint": app.checkpoint.Call, "codemode": app.codemode.Call,
		"gitops": app.callGitOps, "search": app.search.Call, "piext": app.CallPiExt,
		"piext_direct": app.callPiExtDirect, "pi_compat": app.callPiCompat,
		"config_reload": app.callConfigReload, "handoff": app.CallSessionHandoff, "devtools": app.callDevTools,
		"contextmode": app.callContextMode, "artifacts": app.callArtifacts,
		"semantic": app.callSemantic, "machine_route": app.callMachineRoute,
		"adaptive": app.callAdaptive,
	}, auditLog, app.Stop)
	d.SetIdempotency(app.idempotency)
	d.SetProjectRouter(func(ctx context.Context, opName string, args map[string]any) (map[string]any, error) {
		if app.secretVault != nil && app.SecretMaskingEnabled() && args != nil {
			if unmasked, ok := app.secretVault.UnmaskValue(args).(map[string]any); ok {
				args = unmasked
			}
		}
		return routing.ApplyProjectRouting(ctx, opName, args, app.ResolveProjectRoot)
	})
	d.SetPostProcessor(app.PostProcessOutput)
	d.SetBatchSpiller(app.spillBatchItem)
	if app.piext != nil {
		app.wirePiExtHooks(d)
	}
	return d
}

func (app *Application) initCodeMode(cfg config.Config) {
	app.codemode = codemode.New(
		cfg.WorkspaceRoot,
		func(ctx context.Context, name string, args map[string]any) (any, error) {
			d := app.Dispatch()
			if _, exists := d.CatalogOperation(name); !exists {
				return nil, d.UnknownOperationError(name)
			}
			call, err := d.Prepare(name, args)
			if err != nil {
				return nil, err
			}
			return d.Execute(ctx, call, true)
		},
		func() []codemode.ToolSpec {
			app.estopMu.Lock()
			ops := app.dispatchOps
			app.estopMu.Unlock()
			catalog := make(map[string]dispatch.Operation, len(ops))
			for _, op := range ops {
				catalog[op.Name] = op
			}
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
			return app.Dispatch().Call(context.Background(), "describe", map[string]any{"name": name})
		},
	)
	app.codemode.SetHostMode(app.hostModeFunc())
}

func (app *Application) refreshCatalogVisibility(cfg config.Config) error {
	ops, published, _, err := app.buildCatalog(cfg)
	if err != nil {
		return err
	}
	app.estopMu.Lock()
	defer app.estopMu.Unlock()
	app.dispatchOps = ops
	app.dispatchPublished = published
	if app.closed {
		return nil
	}
	cur := app.dispatch.Load()
	if cur != nil && cur.IsStopped() {
		return nil
	}
	fresh := app.buildDispatcher(ops, published, app.dispatchAudit)
	app.dispatch.CompareAndSwap(cur, fresh)
	return nil
}

func (app *Application) wirePiExtHooks(d *dispatch.Dispatcher) {
	d.SetBeforeTool(app.interceptPiToolCall)
	d.SetAfterTool(app.processPiToolResult)
	d.SetDescribeExtra(func() map[string]any {
		st := app.piext.Status()
		tools := make([]map[string]string, 0, len(st.Tools))
		for _, t := range st.Tools {
			tools = append(tools, map[string]string{"name": "pi:" + t.Name, "description": dispatch.TruncatePiDescription(t.Description)})
		}
		cmds := make([]map[string]string, 0, len(st.Commands))
		for _, c := range st.Commands {
			cmds = append(cmds, map[string]string{"name": c.Name, "description": dispatch.TruncatePiDescription(c.Description)})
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
	d.SetPiExtLookup(func(toolName string) (dispatch.Operation, bool) {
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

// SecretMaskingEnabled reports whether reversible rule-based secret masking is currently enabled.
func (app *Application) SecretMaskingEnabled() bool {
	return app.secretMasking.Load()
}

// SetConfigPath sets the TOML path used for live reload and policy persistence.
func (app *Application) SetConfigPath(path string) {
	app.cfgMu.Lock()
	defer app.cfgMu.Unlock()
	app.configPath = path
}

// SetCLIOverrides records startup CLI flag overrides for settings provenance tracking.
func (app *Application) SetCLIOverrides(overrides map[string]config.CLIOverride) {
	app.cfgMu.Lock()
	defer app.cfgMu.Unlock()
	if len(overrides) == 0 {
		app.cliOverrides = nil
		return
	}
	cp := make(map[string]config.CLIOverride, len(overrides))
	for k, v := range overrides {
		cp[k] = v
	}
	app.cliOverrides = cp
}

// ConfigPath returns the active config.toml path.
func (app *Application) ConfigPath() string {
	app.cfgMu.RLock()
	defer app.cfgMu.RUnlock()
	return app.configPath
}

// SetVersion sets the version string displayed in the Control Center dashboard.
func (app *Application) SetVersion(version string) {
	app.cfgMu.Lock()
	defer app.cfgMu.Unlock()
	app.version = strings.TrimPrefix(strings.TrimSpace(version), "v")
}

// Dispatch returns the application's tool dispatcher.
func (app *Application) Dispatch() *dispatch.Dispatcher { return app.dispatch.Load() }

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

// QuarantineStore returns the shared RFC-0010 contract quarantine store.
func (app *Application) QuarantineStore() *quarantine.Store {
	app.quarantineMu.Lock()
	defer app.quarantineMu.Unlock()
	return app.quarantine
}

func (app *Application) reloadQuarantineStore() error {
	app.quarantineMu.Lock()
	defer app.quarantineMu.Unlock()
	if app.quarantinePath == "" {
		return nil
	}
	reloaded, err := quarantine.OpenStore(app.quarantinePath, quarantine.PolicyAutoBaseline)
	if err != nil {
		return fmt.Errorf("reload quarantine store: %w", err)
	}
	app.quarantine = reloaded
	if app.workflow != nil {
		app.workflow.SetQuarantineStore(reloaded)
	}
	if app.piext != nil {
		app.piext.SetQuarantineStore(reloaded)
	}
	return nil
}

// TryLockProjectImport acquires an exclusive project-import admission lock if idle.
func (app *Application) TryLockProjectImport() bool { return app.projectImport.TryLock() }

// UnlockProjectImport releases the exclusive project-import admission lock.
func (app *Application) UnlockProjectImport() { app.projectImport.Unlock() }

// EmergencyController returns the dashboard Controller backed by app.
func (app *Application) EmergencyController() dashboard.Controller {
	return appEmergencyController{app: app}
}

type appEmergencyController struct {
	app *Application
}

func (c appEmergencyController) EmergencyStop() {
	c.app.estopMu.Lock()
	defer c.app.estopMu.Unlock()
	c.app.estopEpoch++
	if c.app.closed {
		return
	}
	if d := c.app.dispatch.Load(); d != nil {
		d.EmergencyStop()
	}
}

func (c appEmergencyController) IsStopped() bool {
	d := c.app.Dispatch()
	return d != nil && d.IsStopped()
}

func (c appEmergencyController) StoppedChan() <-chan struct{} {
	if d := c.app.Dispatch(); d != nil {
		return d.StoppedChan()
	}
	ch := make(chan struct{})
	close(ch)
	return ch
}

// ClearEmergencyStop clears both durable job-admission stop and the in-process
// mutating-tool kill switch for local operators without restarting the daemon.
func (app *Application) ClearEmergencyStop(ctx context.Context) (any, error) {
	if gateway.Principal(ctx) != "" {
		return nil, errors.New("emergency stop clear is reserved for local operators")
	}
	app.estopMu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			app.estopMu.Unlock()
		}
	}
	defer unlock()

	relatchJobsStop := func(closed bool) {
		unlock()
		if app.jobs != nil {
			if err := app.jobs.Stop(); err != nil && !closed {
				app.jobsStopFailed.Store(true)
			}
		}
	}

	for {
		if app.closed {
			return nil, errors.New("application is closed")
		}
		cur := app.dispatch.Load()
		if cur != nil && cur.IsStopped() {
			stoppedCh := cur.StoppedChan()
			select {
			case <-stoppedCh:
			default:
				unlock()
				select {
				case <-stoppedCh:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				app.estopMu.Lock()
				locked = true
				continue
			}
		}
		if app.estopStopping > 0 && app.estopStopDone != nil {
			stopDone := app.estopStopDone
			unlock()
			select {
			case <-stopDone:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			app.estopMu.Lock()
			locked = true
			continue
		}

		wasStopped := cur != nil && cur.IsStopped()
		epoch := app.estopEpoch

		// Release estopMu across app.jobs.Call so concurrent EmergencyStop/Close
		// never block on job-manager lock or disk I/O.
		unlock()
		res, err := app.jobs.Call(ctx, "job_control", map[string]any{"action": "resume_admission"})
		if err != nil {
			return nil, err
		}

		app.estopMu.Lock()
		locked = true

		curNow := app.dispatch.Load()
		if app.closed {
			if wasStopped || app.estopEpoch != epoch || app.estopStopping > 0 || (curNow != nil && curNow.IsStopped()) {
				relatchJobsStop(true)
			}
			return nil, errors.New("application is closed")
		}
		if app.estopEpoch != epoch || app.estopStopping > 0 || (!wasStopped && curNow != nil && curNow.IsStopped()) {
			relatchJobsStop(false)
			return nil, dispatch.ErrEmergencyStop
		}
		if wasStopped {
			if curNow == cur {
				fresh := app.buildDispatcher(app.dispatchOps, app.dispatchPublished, app.dispatchAudit)
				if !app.dispatch.CompareAndSwap(cur, fresh) {
					latest := app.dispatch.Load()
					if latest != nil && latest.IsStopped() {
						relatchJobsStop(false)
						return nil, dispatch.ErrEmergencyStop
					}
				} else {
					fresh.Record("emergency_stop_cleared", "", true, time.Now())
				}
			} else if curNow != nil && curNow.IsStopped() {
				relatchJobsStop(false)
				return nil, dispatch.ErrEmergencyStop
			}
		}
		app.jobsStopFailed.Store(false)
		if m, ok := res.(map[string]any); ok {
			out := make(map[string]any, len(m)+2)
			for k, v := range m {
				out[k] = v
			}
			out["emergency_stop"] = false
			out["stopped"] = false
			return out, nil
		}
		return map[string]any{"ok": true, "emergency_stop": false, "stopped": false, "result": res}, nil
	}
}

// NewDashboard constructs the Control Center HTTP handler bound to host.
func (app *Application) NewDashboard(host string, withActions bool) (*dashboard.Dashboard, error) {
	ctrl := appEmergencyController{app: app}
	if withActions {
		return dashboard.NewWithActions(host, ctrl, app.DashboardData, app.DashboardActions())
	}
	return dashboard.New(host, ctrl, app.DashboardData)
}

// Close shuts down all initialized subsystems and returns any joined errors.
func (app *Application) Close() error {
	app.estopMu.Lock()
	app.closed = true
	app.estopEpoch++
	d := app.dispatch.Load()
	stopDone := app.estopStopDone
	app.estopMu.Unlock()

	if d != nil && d.IsStopped() {
		<-d.StoppedChan()
	}
	if stopDone != nil {
		<-stopDone
	}
	var errs []error
	if app.gateway != nil {
		errs = append(errs, app.gateway.Close())
	}
	if app.teamboard != nil {
		errs = append(errs, app.teamboard.Close())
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
	if app.contextmode != nil {
		errs = append(errs, app.contextmode.Close())
	}
	if app.artifacts != nil {
		errs = append(errs, app.artifacts.Close())
	}
	if app.semantic != nil {
		errs = append(errs, app.semantic.Close())
	}
	app.semanticMu.Lock()
	extIndexes := make([]*semantic.Index, 0, len(app.externalSemantic))
	for _, idx := range app.externalSemantic {
		if idx != nil {
			extIndexes = append(extIndexes, idx)
		}
	}
	app.semanticMu.Unlock()
	for _, idx := range extIndexes {
		errs = append(errs, idx.Close())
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
	app.estopMu.Lock()
	app.estopEpoch++
	app.estopStopping++
	if app.estopStopDone == nil {
		app.estopStopDone = make(chan struct{})
	}
	app.estopMu.Unlock()
	defer func() {
		app.estopMu.Lock()
		app.estopStopping--
		if app.estopStopping == 0 && app.estopStopDone != nil {
			close(app.estopStopDone)
			app.estopStopDone = nil
		}
		app.estopMu.Unlock()
	}()

	app.compute.Stop()
	if app.pty != nil {
		app.pty.Stop()
	}
	var stopping sync.WaitGroup
	stopping.Go(func() {
		started := time.Now()
		if err := app.jobs.Stop(); err != nil {
			app.jobsStopFailed.Store(true)
			if d := app.Dispatch(); d != nil {
				d.Record("job_stop_error", "", false, started)
			}
		}
	})
	if app.desktop != nil {
		stopping.Go(func() {
			started := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			value, err := app.desktop.Call(ctx, "desktop_manage", map[string]any{"action": "stop"})
			if !dispatch.CallSucceeded(value, err) {
				if d := app.Dispatch(); d != nil {
					d.Record("stop_error", "", false, started)
				}
			}
		})
	}
	app.workflow.Stop()
	stopping.Wait()
}

// UpdatePolicy validates and applies live execution policy changes without restarting.
func (app *Application) UpdatePolicy(allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error {
	return app.updatePolicy(allowNetwork, allowGPU, allowGit, nil, nil, nil, cdpURL, persist)
}

func (app *Application) updatePolicy(allowNetwork, allowGPU, allowGit bool, allowMachineRoute, allowBrowserCDP, enableSecretMasking *bool, cdpURL string, persist bool) error {
	trimmedCDPURL := strings.TrimSpace(cdpURL)
	if trimmedCDPURL != "" {
		if err := cdp.ValidateLoopbackURL(trimmedCDPURL); err != nil {
			return err
		}
	}
	if err := app.compute.SetPolicy(string(app.ExecutionMode()), allowNetwork, allowGPU, allowGit); err != nil {
		return err
	}
	if app.jobs != nil {
		app.jobs.SetPolicy(allowNetwork, allowGPU)
	}
	if app.cdp != nil && trimmedCDPURL != "" {
		if err := app.cdp.SetURL(trimmedCDPURL); err != nil {
			return err
		}
	}
	app.cfgMu.Lock()
	prevAllowMachineRoute := app.cfg.AllowMachineRoute
	prevAllowBrowserCDP := app.cfg.AllowBrowserCDP
	app.cfg.AllowNetwork = allowNetwork
	app.cfg.AllowGPU = allowGPU
	app.cfg.AllowGit = allowGit
	if allowMachineRoute != nil {
		app.cfg.AllowMachineRoute = *allowMachineRoute
	}
	if allowBrowserCDP != nil {
		app.cfg.AllowBrowserCDP = *allowBrowserCDP
	}
	if enableSecretMasking != nil {
		app.cfg.EnableSecretMasking = *enableSecretMasking
		app.secretMasking.Store(*enableSecretMasking)
	}
	if trimmedCDPURL != "" {
		app.cfg.CDPURL = strings.TrimRight(trimmedCDPURL, "/")
	}
	cfgSnapshot := app.cfg
	cfgPath := app.configPath
	cliOv := app.cliOverrides
	visibilityChanged := prevAllowMachineRoute != cfgSnapshot.AllowMachineRoute || prevAllowBrowserCDP != cfgSnapshot.AllowBrowserCDP
	app.cfgMu.Unlock()
	if visibilityChanged {
		if err := app.refreshCatalogVisibility(cfgSnapshot); err != nil {
			return err
		}
	}
	if persist && cfgPath != "" {
		app.settingsMu.Lock()
		patch := map[string]any{
			"allow_network": allowNetwork,
			"allow_gpu":     allowGPU,
			"allow_git":     allowGit,
		}
		if trimmedCDPURL != "" {
			patch["cdp_url"] = strings.TrimRight(trimmedCDPURL, "/")
		}
		res, err := config.ApplyPatch(cfgSnapshot.WorkspaceRoot, cfgPath, "", patch, os.Getenv, cliOv, false)
		app.settingsMu.Unlock()
		if err != nil {
			return fmt.Errorf("save config.toml: %w", err)
		}
		if !res.Valid {
			return fmt.Errorf("save config.toml: %w", res.Validation.Error())
		}
	}
	if d := app.Dispatch(); d != nil {
		d.Record("policy_update", "", true, time.Now())
	}
	return nil
}

// SettingsSnapshot returns canonical schema metadata, effective/persisted/default values,
// env/CLI override provenance, and read-only launch/external scope details.
func (app *Application) SettingsSnapshot() (config.SettingsSnapshot, error) {
	app.cfgMu.RLock()
	cur := app.cfg
	cfgPath := app.configPath
	cliOv := app.cliOverrides
	app.cfgMu.RUnlock()
	prov, err := config.LoadWithProvenance(cur.WorkspaceRoot, cfgPath, os.Getenv, cliOv)
	if err != nil {
		return config.SettingsSnapshot{}, err
	}
	launchScope := map[string]any{
		"config_path":   prov.ConfigPath,
		"unix_socket":   cur.UnixSocket,
		"trusted_proxy": cur.TrustedProxy,
		"tunnel_cli":    "gemini-harness start --tunnel ...",
		"hub_cli":       "gemini-harness hub --config /etc/gemini-harness/hub.toml",
		"service_cli":   "gemini-harness install-system",
	}
	return config.BuildSnapshot(prov, cur, launchScope), nil
}

// PreviewSettings validates a partial configuration patch and computes its diff without writing.
func (app *Application) PreviewSettings(expectedRevision string, patch map[string]any) (config.PatchResult, error) {
	app.cfgMu.RLock()
	cur := app.cfg
	cfgPath := app.configPath
	cliOv := app.cliOverrides
	app.cfgMu.RUnlock()
	return config.ApplyPatch(cur.WorkspaceRoot, cfgPath, expectedRevision, patch, os.Getenv, cliOv, true)
}

// SaveSettings validates and atomically persists a partial configuration patch to config.toml.
// Live-reloadable policy changes are applied immediately; if live apply fails, config.toml is rolled back.
func (app *Application) SaveSettings(expectedRevision string, patch map[string]any) (config.PatchResult, error) {
	app.settingsMu.Lock()
	defer app.settingsMu.Unlock()
	app.cfgMu.RLock()
	cur := app.cfg
	cfgPath := app.configPath
	cliOv := app.cliOverrides
	app.cfgMu.RUnlock()
	if cfgPath == "" {
		cfgPath = filepath.Join(cur.WorkspaceRoot, ".harness", "config.toml")
	}
	prevBytes, prevErr := os.ReadFile(cfgPath)
	prevExisted := prevErr == nil
	var prevMode os.FileMode = 0o600
	if info, sErr := os.Stat(cfgPath); sErr == nil {
		prevMode = info.Mode().Perm()
	}
	res, err := config.ApplyPatch(cur.WorkspaceRoot, cfgPath, expectedRevision, patch, os.Getenv, cliOv, false)
	if err != nil || !res.Valid {
		if d := app.Dispatch(); d != nil {
			d.Record("settings_save_error", "", false, time.Now())
		}
		return res, err
	}
	if len(res.LiveChanged) > 0 {
		eff := res.Effective
		if applyErr := app.updatePolicy(eff.AllowNetwork, eff.AllowGPU, eff.AllowGit, &eff.AllowMachineRoute, &eff.AllowBrowserCDP, &eff.EnableSecretMasking, eff.CDPURL, false); applyErr != nil {
			if prevExisted {
				_ = safefs.WriteFileAtomic(cfgPath, prevBytes, prevMode)
			} else {
				_ = os.Remove(cfgPath)
			}
			if d := app.Dispatch(); d != nil {
				d.Record("settings_save_rollback", "", false, time.Now())
			}
			return res, fmt.Errorf("live policy apply failed (rolled back config.toml): %w", applyErr)
		}
	}
	if d := app.Dispatch(); d != nil {
		d.Record("settings_save", "", true, time.Now())
	}
	return res, nil
}

// ResetSettings resets all editable configuration keys (except workspace_root and deprecated read-only fields) to defaults.
func (app *Application) ResetSettings(expectedRevision string) (config.PatchResult, error) {
	def := config.ConfigMap(config.Default())
	patch := make(map[string]any, len(def))
	for _, spec := range config.Schema() {
		if spec.ReadOnly || spec.Key == "workspace_root" {
			continue
		}
		patch[spec.Key] = def[spec.Key]
	}
	return app.SaveSettings(expectedRevision, patch)
}

// ReloadConfig reloads config.toml and applies updated policy flags live.
func (app *Application) ReloadConfig() error {
	app.settingsMu.Lock()
	defer app.settingsMu.Unlock()
	app.cfgMu.RLock()
	cur := app.cfg
	cfgPath := app.configPath
	cliOv := app.cliOverrides
	app.cfgMu.RUnlock()
	prov, err := config.LoadWithProvenance(cur.WorkspaceRoot, cfgPath, os.Getenv, cliOv)
	if err != nil {
		if d := app.Dispatch(); d != nil {
			d.Record("config_reload_error", "", false, time.Now())
		}
		return err
	}
	if err := prov.Effective.Validate(); err != nil {
		if d := app.Dispatch(); d != nil {
			d.Record("config_reload_error", "", false, time.Now())
		}
		return err
	}
	next := prov.Effective
	if err := app.updatePolicy(next.AllowNetwork, next.AllowGPU, next.AllowGit, &next.AllowMachineRoute, &next.AllowBrowserCDP, &next.EnableSecretMasking, next.CDPURL, false); err != nil {
		return err
	}
	if d := app.Dispatch(); d != nil {
		d.Record("config_reload", "", true, time.Now())
	}
	return nil
}

// Health returns a runtime health summary for the /healthz endpoint.
func (app *Application) Health(context.Context) (any, error) {
	cfg := app.Config()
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
		"ok": true, "status": "ok", "runtime": "native",
		"execution_mode": string(cfg.ExecutionMode.Normalize()),
		"allow_git":      cfg.AllowGit, "allow_network": cfg.AllowNetwork, "allow_gpu": cfg.AllowGPU,
		"allow_machine_route": cfg.AllowMachineRoute, "allow_browser_cdp": cfg.AllowBrowserCDP,
		"pty_active":      ptyActive,
		"lsp_running":     lspRunning,
		"desktop_enabled": app.desktop != nil, "pi_extensions_enabled": app.piext != nil,
		"emergency_stop": app.Dispatch().IsStopped(),
		"uptime_sec":     time.Since(app.started).Seconds(),
	}, nil
}
