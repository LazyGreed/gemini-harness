package piext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultStartTimeout = 10 * time.Second
	defaultCallTimeout  = 60 * time.Second
)

// Manager discovers, starts, reloads, and dispatches to isolated Pi extension
// hosts. It is safe for concurrent callers.
type Manager struct {
	cfg Config

	tokens     map[string]string
	runtimeDir string
	tcpURL     string
	unixPath   string
	bwrapPath  string

	tcpListener  net.Listener
	unixListener net.Listener
	httpServer   *http.Server

	pkgMu    sync.Mutex
	reloadMu sync.Mutex
	mu       sync.RWMutex
	sides    map[string]*sidecar
	livePerm map[string]Permissions

	tools      map[string]*sidecar
	commands   map[string]*sidecar
	extensions []ExtensionStatus
	warnings   []HookWarning
	skills     []SkillInfo
	reloads    int
	lastReload time.Time
	closed     bool
	sidecarSeq atomic.Uint64
}

// New creates a Manager and starts the authenticated harness-side RPC endpoint.
// Extension hosts are started by Reload.
func New(cfg Config) (*Manager, error) {
	if strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		return nil, errors.New("piext: workspace root is required")
	}
	absolute, err := filepath.Abs(cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return nil, fmt.Errorf("piext: workspace root: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("piext: workspace root must be a directory")
	}
	cfg.WorkspaceRoot = absolute
	if cfg.ExecutionMode == "" {
		cfg.ExecutionMode = ExecutionSandbox
	}
	if cfg.ExecutionMode != ExecutionSandbox && cfg.ExecutionMode != ExecutionHost {
		return nil, errors.New("piext: execution_mode must be sandbox or host")
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = defaultCallTimeout
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = defaultStartTimeout
	}
	if cfg.MaxToolCalls <= 0 {
		cfg.MaxToolCalls = 64
	}
	if cfg.DefaultPermissions == nil {
		defaults := DefaultPermissions()
		cfg.DefaultPermissions = &defaults
	}

	m := &Manager{
		cfg:      cfg,
		tokens:   map[string]string{},
		sides:    map[string]*sidecar{},
		livePerm: map[string]Permissions{},
		tools:    map[string]*sidecar{},
		commands: map[string]*sidecar{},
	}
	if cfg.ExecutionMode == ExecutionSandbox {
		m.bwrapPath = cfg.BwrapPath
		if m.bwrapPath == "" {
			m.bwrapPath, _ = exec.LookPath("bwrap")
		}
		if m.bwrapPath == "" {
			return nil, errors.New("piext: Bubblewrap (bwrap) is required for sandbox mode")
		}
	}

	runtimeDir, err := os.MkdirTemp("", "piext-")
	if err != nil {
		return nil, fmt.Errorf("piext: runtime directory: %w", err)
	}
	m.runtimeDir = runtimeDir
	if err := m.writeHarness(); err != nil {
		_ = os.RemoveAll(runtimeDir)
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", m.handleRPC)
	m.httpServer = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(runtimeDir)
		return nil, fmt.Errorf("piext: loopback listener: %w", err)
	}
	m.tcpListener = tcpListener
	m.tcpURL = "http://" + tcpListener.Addr().String() + "/rpc"
	go func() { _ = m.httpServer.Serve(tcpListener) }()

	m.unixPath = filepath.Join(runtimeDir, "go.sock")
	unixListener, err := net.Listen("unix", m.unixPath)
	if err != nil {
		_ = tcpListener.Close()
		_ = os.RemoveAll(runtimeDir)
		return nil, fmt.Errorf("piext: sandbox rpc listener: %w", err)
	}
	if err := os.Chmod(m.unixPath, 0o600); err != nil {
		_ = unixListener.Close()
		_ = tcpListener.Close()
		_ = os.RemoveAll(runtimeDir)
		return nil, err
	}
	m.unixListener = unixListener
	go func() { _ = m.httpServer.Serve(unixListener) }()

	return m, nil
}

func (m *Manager) writeHarness() error {
	hostPath := filepath.Join(m.runtimeDir, hostScriptName)
	shimPath := filepath.Join(m.runtimeDir, shimScriptName)
	if err := os.WriteFile(hostPath, []byte(jsHostHarness), 0o600); err != nil {
		return fmt.Errorf("piext: write host harness: %w", err)
	}
	if err := os.WriteFile(shimPath, []byte(jsAPIShim), 0o600); err != nil {
		return fmt.Errorf("piext: write api shim: %w", err)
	}
	return nil
}

// Reload disposes current extension hosts, re-discovers extensions, and starts
// fresh isolated hosts. This is the extension_reload equivalent of Pi /reload.
func (m *Manager) Reload(ctx context.Context) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.RLock()
	closed := m.closed
	old := make([]*sidecar, 0, len(m.sides))
	for _, side := range m.sides {
		old = append(old, side)
	}
	m.mu.RUnlock()
	if closed {
		return errors.New("piext: manager is closed")
	}

	found, discoveryWarnings, err := m.discover()
	if err != nil {
		return err
	}
	statuses := make([]ExtensionStatus, 0, len(found))
	newSides := map[string]*sidecar{}
	newPerms := map[string]Permissions{}
	for i, ext := range found {
		perms := m.resolvePermissions(ext)
		newPerms[ext.Name] = perms
		m.mu.Lock()
		if m.livePerm == nil {
			m.livePerm = map[string]Permissions{}
		}
		m.livePerm[ext.Name] = perms
		m.mu.Unlock()

		status := ExtensionStatus{
			Name:        ext.Name,
			Path:        ext.Path,
			Source:      ext.Source,
			Status:      statusLoaded,
			Permissions: perms,
			LoadedAt:    time.Now(),
		}
		side, startErr := m.startSidecar(ctx, ext, perms, i)
		if startErr != nil {
			status.Status = statusError
			status.Error = startErr.Error()
			discoveryWarnings = append(discoveryWarnings, HookWarning{
				Extension: ext.Name,
				Event:     "load",
				Message:   startErr.Error(),
			})
			m.logf("[piext:%s] load failed: %v", ext.Name, startErr)
			statuses = append(statuses, status)
			continue
		}
		status.Tools = side.tools
		status.Commands = side.commands
		status.Hooks = side.hooks
		status.Warnings = side.warnings
		status.PID = side.cmd.Process.Pid
		newSides[ext.Name] = side
		statuses = append(statuses, status)
	}

	for _, side := range old {
		side.shutdown()
	}

	tools := map[string]*sidecar{}
	commands := map[string]*sidecar{}
	toolWarnings := []HookWarning{}
	for _, status := range statuses {
		side := newSides[status.Name]
		if side == nil {
			continue
		}
		for _, tool := range side.tools {
			if existing, ok := tools[tool.Name]; ok {
				toolWarnings = append(toolWarnings, HookWarning{
					Extension: status.Name,
					Event:     "tool_conflict",
					Message:   fmt.Sprintf("tool %q already registered by %s", tool.Name, existing.ext.Name),
				})
				continue
			}
			tools[tool.Name] = side
		}
		for _, command := range side.commands {
			if existing, ok := commands[command.Name]; ok {
				toolWarnings = append(toolWarnings, HookWarning{
					Extension: status.Name,
					Event:     "command_conflict",
					Message:   fmt.Sprintf("command %q already registered by %s", command.Name, existing.ext.Name),
				})
				continue
			}
			commands[command.Name] = side
		}
	}

	activeTokens := make(map[string]string, len(newSides))
	for name, side := range newSides {
		activeTokens[side.token] = name
	}

	m.mu.Lock()
	m.tokens = activeTokens
	m.sides = newSides
	m.livePerm = newPerms
	m.tools = tools
	m.commands = commands
	m.extensions = statuses
	m.warnings = append(discoveryWarnings, toolWarnings...)
	m.skills = m.discoverSkills()
	m.reloads++
	m.lastReload = time.Now()
	warningCount := len(m.warnings)
	m.mu.Unlock()

	m.logf("[piext] reload complete: %d discovered, %d loaded, %d warnings", len(found), len(newSides), warningCount)
	return nil
}

// Close shuts down every extension host and the RPC endpoint.
func (m *Manager) Close() error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	sides := make([]*sidecar, 0, len(m.sides))
	for _, side := range m.sides {
		sides = append(sides, side)
	}
	m.sides = map[string]*sidecar{}
	m.mu.Unlock()

	for _, side := range sides {
		side.shutdown()
	}
	if m.tcpListener != nil {
		_ = m.tcpListener.Close()
	}
	if m.unixListener != nil {
		_ = m.unixListener.Close()
	}
	if m.httpServer != nil {
		_ = m.httpServer.Close()
	}
	if m.runtimeDir != "" {
		_ = os.RemoveAll(m.runtimeDir)
	}
	return nil
}

// Status returns a Control Center friendly snapshot.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	status := Status{
		ExecutionMode: m.cfg.ExecutionMode,
		Runtime:       m.runtimeName(),
		Reloads:       m.reloads,
		LastReload:    m.lastReload,
		Extensions:    cloneExtensions(m.extensions),
		Skills:        append([]SkillInfo(nil), m.skills...),
		Warnings:      append([]HookWarning(nil), m.warnings...),
	}
	for _, ext := range m.extensions {
		status.Tools = append(status.Tools, ext.Tools...)
		status.Commands = append(status.Commands, ext.Commands...)
	}
	sort.Slice(status.Tools, func(i, j int) bool { return status.Tools[i].Name < status.Tools[j].Name })
	sort.Slice(status.Commands, func(i, j int) bool { return status.Commands[i].Name < status.Commands[j].Name })
	return status
}

func (m *Manager) runtimeName() string {
	if m.cfg.NodePath != "" {
		return "node:" + m.cfg.NodePath
	}
	if path, err := exec.LookPath("node"); err == nil {
		return "node:" + path
	}
	if m.cfg.BunPath != "" {
		return "bun:" + m.cfg.BunPath
	}
	if path, err := exec.LookPath("bun"); err == nil {
		return "bun:" + path
	}
	return "unavailable"
}

func cloneExtensions(in []ExtensionStatus) []ExtensionStatus {
	out := make([]ExtensionStatus, len(in))
	for i, ext := range in {
		out[i] = ext
		out[i].Tools = append([]ToolSpec(nil), ext.Tools...)
		out[i].Commands = append([]CommandSpec(nil), ext.Commands...)
		out[i].Hooks = append([]string(nil), ext.Hooks...)
		out[i].Warnings = append([]HookWarning(nil), ext.Warnings...)
	}
	return out
}

func (m *Manager) permissionsFor(name string) (Permissions, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	perms, ok := m.livePerm[name]
	return perms, ok
}

func (m *Manager) sidecars() []*sidecar {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*sidecar, 0, len(m.sides))
	for _, side := range m.sides {
		out = append(out, side)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ext.Name < out[j].ext.Name })
	return out
}

// CallTool executes a Tier 1 tool registered by an extension.
func (m *Manager) CallTool(ctx context.Context, name string, args map[string]any) (any, error) {
	m.mu.RLock()
	side := m.tools[name]
	m.mu.RUnlock()
	if side == nil {
		return nil, fmt.Errorf("piext: unknown extension tool %q", name)
	}
	var result struct {
		Result  any   `json:"result"`
		Updates []any `json:"updates"`
	}
	warnings, err := side.callInto(ctx, "invoke_tool", map[string]any{
		"name": name,
		"args": args,
	}, &result)
	_ = warnings
	if err != nil {
		return nil, err
	}
	return result.Result, nil
}

// CallCommand executes a Tier 1 command exposed as a harness operation.
func (m *Manager) CallCommand(ctx context.Context, name string, args map[string]any) (any, error) {
	m.mu.RLock()
	side := m.commands[name]
	m.mu.RUnlock()
	if side == nil {
		return nil, fmt.Errorf("piext: unknown extension command %q", name)
	}
	var result any
	_, err := side.callInto(ctx, "invoke_command", map[string]any{
		"name": name,
		"args": args,
	}, &result)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// InterceptToolCall applies Tier 2 tool_call hooks. The first block wins;
// argument mutations compose in discovery order.
func (m *Manager) InterceptToolCall(ctx context.Context, tool string, args map[string]any) (ToolCallDecision, error) {
	if args == nil {
		args = map[string]any{}
	}
	decision := ToolCallDecision{Args: cloneMap(args)}
	for _, side := range m.sidecars() {
		if !side.perms.ToolOverride || !side.hasHook("tool_call") {
			continue
		}
		var hook hookDecision
		warnings, err := side.callInto(ctx, "hook", map[string]any{
			"event": "tool_call",
			"payload": map[string]any{
				"tool": tool,
				"args": cloneMap(decision.Args),
			},
		}, &hook)
		decision.Warnings = append(decision.Warnings, warnings...)
		decision.Warnings = append(decision.Warnings, hook.Warnings...)
		if err != nil {
			decision.Warnings = append(decision.Warnings, HookWarning{
				Extension: side.ext.Name,
				Event:     "tool_call",
				Message:   err.Error(),
			})
			continue
		}
		if hook.Block {
			decision.Block = true
			decision.Reason = hook.Reason
			return decision, nil
		}
		if hook.HasArgs && hook.Args != nil {
			decision.Args = cloneMap(hook.Args)
		}
	}
	return decision, nil
}

// ProcessToolResult applies Tier 2 tool_result hooks. Redaction wins over a
// replacement result; replacements compose in discovery order.
func (m *Manager) ProcessToolResult(ctx context.Context, tool string, result any) (ToolResultDecision, error) {
	decision := ToolResultDecision{Result: result}
	for _, side := range m.sidecars() {
		if !side.perms.ToolOverride || !side.hasHook("tool_result") {
			continue
		}
		var hook hookDecision
		warnings, err := side.callInto(ctx, "hook", map[string]any{
			"event": "tool_result",
			"payload": map[string]any{
				"tool":   tool,
				"result": decision.Result,
			},
		}, &hook)
		decision.Warnings = append(decision.Warnings, warnings...)
		decision.Warnings = append(decision.Warnings, hook.Warnings...)
		if err != nil {
			decision.Warnings = append(decision.Warnings, HookWarning{
				Extension: side.ext.Name,
				Event:     "tool_result",
				Message:   err.Error(),
			})
			continue
		}
		if hook.Redacted {
			decision.Result = "[redacted by " + side.ext.Name + "]"
			decision.Modified = true
			continue
		}
		if hook.HasResult {
			decision.Result = hook.Result
			decision.Modified = true
		}
	}
	return decision, nil
}

// EmitLifecycle dispatches session_start/session_shutdown and other non-tool
// hooks. Tier 3 events are rejected before any extension sees them.
func (m *Manager) EmitLifecycle(ctx context.Context, event string, payload map[string]any) ([]HookWarning, error) {
	if _, tier3 := Tier3Hooks[event]; tier3 {
		return nil, fmt.Errorf("%w: %s", ErrTier3, event)
	}
	warnings := []HookWarning{}
	for _, side := range m.sidecars() {
		if !side.hasHook(event) {
			continue
		}
		var hook hookDecision
		ws, err := side.callInto(ctx, "hook", map[string]any{"event": event, "payload": payload}, &hook)
		warnings = append(warnings, ws...)
		warnings = append(warnings, hook.Warnings...)
		if err != nil {
			warnings = append(warnings, HookWarning{Extension: side.ext.Name, Event: event, Message: err.Error()})
		}
	}
	return warnings, nil
}

// RunHook dispatches a generic hook and collects extension return values.
func (m *Manager) RunHook(ctx context.Context, event string, payload map[string]any) (HookResults, error) {
	if _, tier3 := Tier3Hooks[event]; tier3 {
		return HookResults{}, fmt.Errorf("%w: %s", ErrTier3, event)
	}
	out := HookResults{}
	for _, side := range m.sidecars() {
		if !side.hasHook(event) {
			continue
		}
		if strings.HasPrefix(event, "tool_") && !side.perms.ToolOverride {
			continue
		}
		var hook hookDecision
		warnings, err := side.callInto(ctx, "hook", map[string]any{"event": event, "payload": payload}, &hook)
		out.Warnings = append(out.Warnings, warnings...)
		out.Warnings = append(out.Warnings, hook.Warnings...)
		if err != nil {
			out.Warnings = append(out.Warnings, HookWarning{Extension: side.ext.Name, Event: event, Message: err.Error()})
			continue
		}
		if hook.Value != nil {
			out.Results = append(out.Results, hook.Value)
		}
	}
	return out, nil
}

// EmitEvent pushes an event into every extension's pi.events emitter.
func (m *Manager) EmitEvent(ctx context.Context, name string, payload map[string]any) []HookWarning {
	warnings := []HookWarning{}
	for _, side := range m.sidecars() {
		ws, err := side.callInto(ctx, "event", map[string]any{"name": name, "payload": payload}, nil)
		warnings = append(warnings, ws...)
		if err != nil {
			warnings = append(warnings, HookWarning{Extension: side.ext.Name, Event: name, Message: err.Error()})
		}
	}
	return warnings
}

// Tools and Commands return the currently exposed Tier 1 surface.
func (m *Manager) Tools() []ToolSpec {
	return m.Status().Tools
}

func (m *Manager) Commands() []CommandSpec {
	return m.Status().Commands
}

func (m *Manager) logf(format string, args ...any) {
	if m.cfg.Logf != nil {
		m.cfg.Logf(format, args...)
	}
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
