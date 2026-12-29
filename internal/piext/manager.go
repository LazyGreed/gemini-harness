package piext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultStartTimeout      = 10 * time.Second
	defaultCallTimeout       = 60 * time.Second
	defaultMaxRestartsWindow = 3
	defaultRestartWindow     = time.Minute
	defaultRestartBackoff    = 50 * time.Millisecond
	maxRestartBackoff        = 2 * time.Second
)

type restartTracker struct {
	recent    []time.Time
	total     int
	lastCrash time.Time
}

// Manager discovers, starts, reloads, and dispatches to isolated Pi extension
// hosts. It is safe for concurrent callers.
type Manager struct {
	cfg Config

	closeCtx    context.Context
	closeCancel context.CancelFunc

	tokens     map[string]string
	runtimeDir string
	tcpURL     string

	tcpListener net.Listener
	tcpPort     uint16
	httpServer  *http.Server

	pkgMu    sync.Mutex
	reloadMu sync.Mutex
	mu       sync.RWMutex
	sides    map[string]*sidecar
	livePerm map[string]Permissions
	extMu    map[string]*sync.Mutex
	restarts map[string]*restartTracker
	gen      uint64

	maxRestartsPerWindow int
	restartWindow        time.Duration
	restartBaseBackoff   time.Duration

	tools               map[string]*sidecar
	commands            map[string]*sidecar
	quarantineStore     *quarantine.Store
	quarantinePath      string
	quarantinePolicy    quarantine.FirstSeenPolicy
	quarantinedTools    map[string]quarantinedEntry
	quarantinedCommands map[string]quarantinedEntry
	extensions          []ExtensionStatus
	warnings   []HookWarning
	skills     []SkillInfo
	reloads    int
	lastReload time.Time
	closed     bool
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
	switch cfg.ExecutionMode {
	case "":
		cfg.ExecutionMode = ExecutionHost
	case ExecutionHost, ExecutionSandbox:
	default:
		return nil, fmt.Errorf("piext: unsupported execution_mode %q", cfg.ExecutionMode)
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

	restartBackoff := cfg.RestartBackoff
	if restartBackoff <= 0 {
		restartBackoff = defaultRestartBackoff
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:                  cfg,
		closeCtx:             closeCtx,
		closeCancel:          closeCancel,
		tokens:               map[string]string{},
		sides:                map[string]*sidecar{},
		livePerm:             map[string]Permissions{},
		extMu:                map[string]*sync.Mutex{},
		restarts:             map[string]*restartTracker{},
		tools:                map[string]*sidecar{},
		commands:             map[string]*sidecar{},
		quarantinedTools:     map[string]quarantinedEntry{},
		quarantinedCommands:  map[string]quarantinedEntry{},
		maxRestartsPerWindow: defaultMaxRestartsWindow,
		restartWindow:        defaultRestartWindow,
		restartBaseBackoff:   restartBackoff,
	}

	runtimeDir, err := os.MkdirTemp("", "piext-")
	if err != nil {
		closeCancel()
		return nil, fmt.Errorf("piext: runtime directory: %w", err)
	}
	m.runtimeDir = runtimeDir
	if err := m.writeHarness(); err != nil {
		closeCancel()
		_ = os.RemoveAll(runtimeDir)
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", m.HandleRPC)
	m.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}

	tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		closeCancel()
		_ = os.RemoveAll(runtimeDir)
		return nil, fmt.Errorf("piext: loopback listener: %w", err)
	}
	m.tcpListener = tcpListener
	if tcpAddr, ok := tcpListener.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 && tcpAddr.Port <= 65535 {
		m.tcpPort = uint16(tcpAddr.Port)
		netguard.RegisterBlockedLoopbackPort(m.tcpPort)
	}
	m.tcpURL = "http://" + tcpListener.Addr().String() + "/rpc"
	go func() { _ = m.httpServer.Serve(tcpListener) }()

	return m, nil
}

// RPCURL returns the loopback HTTP RPC endpoint URL bound by this manager.
func (m *Manager) RPCURL() string {
	return m.tcpURL
}

// DiscoverSkills discovers skills from configured global, project, and non-skipped package roots.
func (m *Manager) DiscoverSkills() []SkillInfo {
	return m.discoverSkills()
}

func (m *Manager) writeHarness() error {
	files := []struct {
		name    string
		content string
		label   string
	}{
		{hostScriptName, jsHostHarness, "host harness"},
		{shimScriptName, jsAPIShim, "api shim"},
		{tuiShimScriptName, jsTUIShim, "tui shim"},
		{aiShimScriptName, jsAIShim, "ai shim"},
		{agentCoreShimScriptName, jsAgentCoreShim, "agent-core shim"},
		{typeboxShimScriptName, jsTypeBoxShim, "typebox shim"},
	}
	for _, f := range files {
		target := filepath.Join(m.runtimeDir, f.name)
		if err := safefs.WriteFileAtomic(target, []byte(f.content), 0o600); err != nil {
			return fmt.Errorf("piext: write %s: %w", f.label, err)
		}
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

	qStore, err := m.reloadQuarantineStore()
	if err != nil {
		return err
	}

	found, discoveryWarnings, err := m.discover()
	if err != nil {
		return err
	}
	statuses := make([]ExtensionStatus, 0, len(found))
	newSides := map[string]*sidecar{}
	newPerms := map[string]Permissions{}
	for i, ext := range found {
		perms, permWarnings := m.resolvePermissionsWithWarnings(ext)
		if len(permWarnings) > 0 {
			discoveryWarnings = append(discoveryWarnings, permWarnings...)
			for _, w := range permWarnings {
				m.logf("[piext:%s] %s", ext.Name, w.Message)
			}
		}
		newPerms[ext.Name] = perms

		status := ExtensionStatus{
			Name:        ext.Name,
			Path:        ext.Path,
			Source:      ext.Source,
			Status:      StatusLoaded,
			Permissions: perms,
			Confinement: NativeRuntimeConfinement(),
			Warnings:    dedupeHookWarnings(permWarnings),
			LoadedAt:    time.Now(),
		}
		cls := ClassifyExtension(ext)
		status.Category = string(cls.Category)
		if cls.AutoSkip && !m.isAutoSkipOverridden(ext.Name) {
			status.Status = StatusSkipped
			status.SkipReason = cls.Reason
			warn := HookWarning{
				Extension: ext.Name,
				Event:     "auto_skip",
				Tier:      3,
				Message:   cls.Reason,
			}
			status.Warnings = dedupeHookWarnings(append(status.Warnings, warn))
			discoveryWarnings = append(discoveryWarnings, warn)
			m.logf("[piext:%s] auto-skipped (%s): %s", ext.Name, cls.Category, cls.Reason)
			statuses = append(statuses, status)
			continue
		}
		side, startErr := m.startSidecar(ctx, ext, perms, i)
		if startErr != nil {
			var incompatErr *tier3IncompatibleError
			if errors.As(startErr, &incompatErr) {
				status.Status = StatusIncompatible
				status.Error = incompatErr.Error()
				warn := HookWarning{
					Extension: ext.Name,
					Event:     "compatibility",
					Tier:      incompatErr.Info.Tier,
					Message:   incompatErr.Error(),
				}
				status.Warnings = dedupeHookWarnings(append(status.Warnings, warn))
				discoveryWarnings = append(discoveryWarnings, warn)
				m.logf("[piext:%s] tier-%d incompatible: %s", ext.Name, incompatErr.Info.Tier, incompatErr.Error())
				statuses = append(statuses, status)
				continue
			}
			status.Status = StatusError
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
		status.Warnings = dedupeHookWarnings(append(status.Warnings, side.warnings...))
		status.PID = side.cmd.Process.Pid
		status.SocketPath = side.socketPath
		newSides[ext.Name] = side
		statuses = append(statuses, status)
	}

	tools := map[string]*sidecar{}
	commands := map[string]*sidecar{}
	quarantinedTools := map[string]quarantinedEntry{}
	quarantinedCommands := map[string]quarantinedEntry{}
	toolWarnings := []HookWarning{}
	for idx := range statuses {
		status := &statuses[idx]
		side := newSides[status.Name]
		if side == nil {
			continue
		}
		approvedTools := make([]ToolSpec, 0, len(side.tools))
		for _, tool := range side.tools {
			if existing, ok := tools[tool.Name]; ok {
				toolWarnings = append(toolWarnings, HookWarning{
					Extension: status.Name,
					Event:     "tool_conflict",
					Message:   fmt.Sprintf("tool %q already registered by %s", tool.Name, existing.ext.Name),
				})
				continue
			}
			if existingQ, ok := quarantinedTools[tool.Name]; ok {
				toolWarnings = append(toolWarnings, HookWarning{
					Extension: status.Name,
					Event:     "tool_conflict",
					Message:   fmt.Sprintf("tool %q already registered by %s", tool.Name, existingQ.extName),
				})
				continue
			}
			if qEntry, quarantined := evaluateToolContract(qStore, side.ext, tool); quarantined {
				quarantinedTools[tool.Name] = qEntry
				warn := HookWarning{
					Extension: status.Name,
					Event:     "quarantine",
					Message:   qEntry.error().Error(),
				}
				status.Warnings = append(status.Warnings, warn)
				toolWarnings = append(toolWarnings, warn)
				m.logf("[piext:%s] %s", status.Name, warn.Message)
				continue
			}
			tools[tool.Name] = side
			approvedTools = append(approvedTools, tool)
		}
		approvedCommands := make([]CommandSpec, 0, len(side.commands))
		for _, command := range side.commands {
			if existing, ok := commands[command.Name]; ok {
				toolWarnings = append(toolWarnings, HookWarning{
					Extension: status.Name,
					Event:     "command_conflict",
					Message:   fmt.Sprintf("command %q already registered by %s", command.Name, existing.ext.Name),
				})
				continue
			}
			if existingQ, ok := quarantinedCommands[command.Name]; ok {
				toolWarnings = append(toolWarnings, HookWarning{
					Extension: status.Name,
					Event:     "command_conflict",
					Message:   fmt.Sprintf("command %q already registered by %s", command.Name, existingQ.extName),
				})
				continue
			}
			if qEntry, quarantined := evaluateCommandContract(qStore, side.ext, command); quarantined {
				quarantinedCommands[command.Name] = qEntry
				warn := HookWarning{
					Extension: status.Name,
					Event:     "quarantine",
					Message:   qEntry.error().Error(),
				}
				status.Warnings = append(status.Warnings, warn)
				toolWarnings = append(toolWarnings, warn)
				m.logf("[piext:%s] %s", status.Name, warn.Message)
				continue
			}
			commands[command.Name] = side
			approvedCommands = append(approvedCommands, command)
		}
		status.Tools = approvedTools
		status.Commands = approvedCommands
		status.Warnings = dedupeHookWarnings(status.Warnings)
		hasQuarantined := false
		for _, qEntry := range quarantinedTools {
			if qEntry.extName == status.Name {
				hasQuarantined = true
				break
			}
		}
		if !hasQuarantined {
			for _, qEntry := range quarantinedCommands {
				if qEntry.extName == status.Name {
					hasQuarantined = true
					break
				}
			}
		}
		if hasQuarantined && len(approvedTools) == 0 && len(approvedCommands) == 0 {
			side.shutdown()
			m.unbindToken(side.token)
			delete(newSides, status.Name)
			status.Status = StatusError
			status.Error = "extension quarantined"
			status.PID = 0
			status.SocketPath = ""
			status.Hooks = nil
		}
	}

	activeTokens := make(map[string]string, len(newSides))
	for name, side := range newSides {
		activeTokens[side.token] = name
	}

	m.mu.Lock()
	m.gen++
	gen := m.gen
	for _, side := range newSides {
		side.gen = gen
	}
	m.tokens = activeTokens
	m.sides = newSides
	m.livePerm = newPerms
	m.tools = tools
	m.commands = commands
	m.quarantinedTools = quarantinedTools
	m.quarantinedCommands = quarantinedCommands
	m.extensions = statuses
	m.warnings = dedupeHookWarnings(append(discoveryWarnings, toolWarnings...))
	m.skills = m.discoverSkills()
	for extName := range m.extMu {
		if _, active := newSides[extName]; !active {
			delete(m.extMu, extName)
		}
	}
	m.restarts = map[string]*restartTracker{}
	m.reloads++
	reloadNum := m.reloads
	m.lastReload = time.Now()
	warningCount := len(m.warnings)
	m.mu.Unlock()

	for _, side := range old {
		side.shutdown()
	}
	for _, side := range newSides {
		m.watchSidecar(side)
	}

	if ws, err := m.EmitLifecycle(ctx, "session_start", map[string]any{
		"workspace": m.cfg.WorkspaceRoot,
		"reload":    reloadNum,
	}); err == nil && len(ws) > 0 {
		m.mu.Lock()
		m.warnings = dedupeHookWarnings(append(m.warnings, ws...))
		warningCount = len(m.warnings)
		m.mu.Unlock()
	}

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
	m.gen++
	if m.closeCancel != nil {
		m.closeCancel()
	}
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
	if m.httpServer != nil {
		_ = m.httpServer.Close()
	}
	if m.tcpPort != 0 {
		netguard.UnregisterBlockedLoopbackPort(m.tcpPort)
		m.tcpPort = 0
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
	var lastReload *time.Time
	if !m.lastReload.IsZero() {
		ts := m.lastReload
		lastReload = &ts
	}
	confinement := NativeRuntimeConfinement()
	status := Status{
		ExecutionMode: m.cfg.ExecutionMode,
		RuntimeMode:   confinement.RuntimeMode,
		Sandboxed:     confinement.Sandboxed,
		Confinement:   confinement,
		Runtime:       m.runtimeName(),
		Reloads:       m.reloads,
		LastReload:    lastReload,
		Extensions:    cloneExtensions(m.extensions),
		Skills:        append([]SkillInfo(nil), m.skills...),
		Warnings:      dedupeHookWarnings(m.warnings),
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
	kind, path, err := m.resolveRuntime()
	if err != nil {
		return "unavailable"
	}
	return kind + ":" + path
}

func cloneExtensions(in []ExtensionStatus) []ExtensionStatus {
	out := make([]ExtensionStatus, len(in))
	for i, ext := range in {
		out[i] = ext
		if out[i].Confinement.RuntimeMode == "" {
			out[i].Confinement = NativeRuntimeConfinement()
		}
		out[i].Tools = append([]ToolSpec(nil), ext.Tools...)
		out[i].Commands = append([]CommandSpec(nil), ext.Commands...)
		out[i].Hooks = append([]string(nil), ext.Hooks...)
		out[i].Warnings = dedupeHookWarnings(ext.Warnings)
		if ext.LastCrash != nil {
			ts := *ext.LastCrash
			out[i].LastCrash = &ts
		}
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

func (m *Manager) getExtMu(name string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.extMu == nil {
		m.extMu = map[string]*sync.Mutex{}
	}
	mu, ok := m.extMu[name]
	if !ok {
		mu = &sync.Mutex{}
		m.extMu[name] = mu
	}
	return mu
}

func (m *Manager) watchSidecar(s *sidecar) {
	go func() {
		select {
		case <-s.done:
		case <-m.closeCtx.Done():
			return
		}
		if s.isClosed() {
			return
		}
		m.mu.RLock()
		closed := m.closed
		current := m.sides[s.ext.Name]
		m.mu.RUnlock()
		if closed || current != s {
			return
		}
		m.logf("[piext:%s] sidecar exited unexpectedly (%v); attempting auto-restart", s.ext.Name, s.getExitErr())
		if _, err := m.restartSidecar(m.closeCtx, s); err != nil {
			m.logf("[piext:%s] auto-restart failed: %v", s.ext.Name, err)
		}
	}()
}

func (m *Manager) restartSidecar(ctx context.Context, crashed *sidecar) (*sidecar, error) {
	if crashed == nil {
		return nil, errors.New("piext: nil sidecar")
	}
	if ctx == nil {
		ctx = m.closeCtx
	}
	name := crashed.ext.Name
	extMu := m.getExtMu(name)
	extMu.Lock()
	defer extMu.Unlock()

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, errors.New("piext: manager is closed")
	}
	cur := m.sides[name]
	maxRestarts := m.maxRestartsPerWindow
	if maxRestarts <= 0 {
		maxRestarts = defaultMaxRestartsWindow
	}
	window := m.restartWindow
	if window <= 0 {
		window = defaultRestartWindow
	}
	baseBackoff := m.restartBaseBackoff
	reloadNum := m.reloads
	m.mu.RUnlock()

	if cur != crashed {
		if cur != nil && !cur.isDead() {
			return cur, nil
		}
		return nil, fmt.Errorf("piext: extension %q is no longer active", name)
	}
	if crashed.isClosed() {
		return nil, fmt.Errorf("piext: extension %q is shutting down", name)
	}

	now := time.Now()
	m.mu.Lock()
	if m.restarts == nil {
		m.restarts = map[string]*restartTracker{}
	}
	tracker := m.restarts[name]
	if tracker == nil {
		tracker = &restartTracker{}
		m.restarts[name] = tracker
	}
	cutoff := now.Add(-window)
	pruned := tracker.recent[:0]
	for _, ts := range tracker.recent {
		if ts.After(cutoff) {
			pruned = append(pruned, ts)
		}
	}
	tracker.recent = pruned
	tracker.lastCrash = now
	recentCount := len(tracker.recent)
	if recentCount >= maxRestarts {
		errMsg := fmt.Sprintf("sidecar crashed and exceeded max restarts (%d per %s)", maxRestarts, window)
		for i := range m.extensions {
			if m.extensions[i].Name == name {
				m.extensions[i].Status = StatusError
				m.extensions[i].Error = errMsg
				m.extensions[i].Restarts = tracker.total
				ts := now
				m.extensions[i].LastCrash = &ts
				break
			}
		}
		m.mu.Unlock()
		return nil, fmt.Errorf("piext: extension %q %s", name, errMsg)
	}
	m.mu.Unlock()

	if recentCount > 0 && baseBackoff > 0 {
		delay := baseBackoff << (recentCount - 1)
		if delay > maxRestartBackoff {
			delay = maxRestartBackoff
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-m.closeCtx.Done():
			timer.Stop()
			return nil, errors.New("piext: manager is closed")
		}
	}

	startCtx := ctx
	if startCtx.Err() != nil {
		return nil, startCtx.Err()
	}
	newSide, startErr := m.startSidecar(startCtx, crashed.ext, crashed.perms, 0)
	if startErr != nil {
		m.mu.Lock()
		if !m.closed && m.sides[name] == crashed {
			tracker.recent = append(tracker.recent, now)
			tracker.lastCrash = now
			for i := range m.extensions {
				if m.extensions[i].Name == name {
					m.extensions[i].Status = StatusError
					m.extensions[i].Error = startErr.Error()
					m.extensions[i].Restarts = tracker.total
					ts := now
					m.extensions[i].LastCrash = &ts
					break
				}
			}
		}
		m.mu.Unlock()
		return nil, startErr
	}

	qStore, err := m.reloadQuarantineStore()
	if err != nil {
		newSide.shutdown()
		m.unbindToken(newSide.token)
		return nil, err
	}
	approvedTools := make([]ToolSpec, 0, len(newSide.tools))
	restartedQTools := map[string]quarantinedEntry{}
	restartedQWarnings := []HookWarning{}
	for _, tool := range newSide.tools {
		if qEntry, quarantined := evaluateToolContract(qStore, newSide.ext, tool); quarantined {
			restartedQTools[tool.Name] = qEntry
			restartedQWarnings = append(restartedQWarnings, HookWarning{
				Extension: name,
				Event:     "quarantine",
				Message:   qEntry.error().Error(),
			})
			continue
		}
		approvedTools = append(approvedTools, tool)
	}
	approvedCommands := make([]CommandSpec, 0, len(newSide.commands))
	restartedQCommands := map[string]quarantinedEntry{}
	for _, cmd := range newSide.commands {
		if qEntry, quarantined := evaluateCommandContract(qStore, newSide.ext, cmd); quarantined {
			restartedQCommands[cmd.Name] = qEntry
			restartedQWarnings = append(restartedQWarnings, HookWarning{
				Extension: name,
				Event:     "quarantine",
				Message:   qEntry.error().Error(),
			})
			continue
		}
		approvedCommands = append(approvedCommands, cmd)
	}

	m.mu.Lock()
	if m.closed || m.sides[name] != crashed {
		active := m.sides[name]
		closed := m.closed
		m.mu.Unlock()
		newSide.shutdown()
		m.unbindToken(newSide.token)
		if !closed && active != nil && !active.isDead() {
			return active, nil
		}
		return nil, errors.New("piext: manager state changed during sidecar restart")
	}

	quarantinedAll := (len(restartedQTools) > 0 || len(restartedQCommands) > 0) && len(approvedTools) == 0 && len(approvedCommands) == 0
	newSide.gen = crashed.gen
	delete(m.tokens, crashed.token)
	if !quarantinedAll {
		m.tokens[newSide.token] = name
		m.sides[name] = newSide
	} else {
		delete(m.sides, name)
	}
	for toolName, owner := range m.tools {
		if owner == crashed {
			delete(m.tools, toolName)
		}
	}
	for toolName, qEntry := range m.quarantinedTools {
		if qEntry.extName == name {
			delete(m.quarantinedTools, toolName)
		}
	}
	for _, tool := range approvedTools {
		if _, exists := m.tools[tool.Name]; !exists {
			if _, qExists := m.quarantinedTools[tool.Name]; !qExists {
				m.tools[tool.Name] = newSide
			}
		}
	}
	for toolName, qEntry := range restartedQTools {
		if _, exists := m.tools[toolName]; !exists {
			if _, qExists := m.quarantinedTools[toolName]; !qExists {
				m.quarantinedTools[toolName] = qEntry
			}
		}
	}
	for cmdName, owner := range m.commands {
		if owner == crashed {
			delete(m.commands, cmdName)
		}
	}
	for cmdName, qEntry := range m.quarantinedCommands {
		if qEntry.extName == name {
			delete(m.quarantinedCommands, cmdName)
		}
	}
	for _, cmd := range approvedCommands {
		if _, exists := m.commands[cmd.Name]; !exists {
			if _, qExists := m.quarantinedCommands[cmd.Name]; !qExists {
				m.commands[cmd.Name] = newSide
			}
		}
	}
	for cmdName, qEntry := range restartedQCommands {
		if _, exists := m.commands[cmdName]; !exists {
			if _, qExists := m.quarantinedCommands[cmdName]; !qExists {
				m.quarantinedCommands[cmdName] = qEntry
			}
		}
	}
	tracker.total++
	totalRestarts := tracker.total
	tracker.recent = append(tracker.recent, now)
	tracker.lastCrash = now
	for i := range m.extensions {
		if m.extensions[i].Name == name {
			if quarantinedAll {
				m.extensions[i].Status = StatusError
				m.extensions[i].Error = "restarted extension quarantined"
				m.extensions[i].PID = 0
				m.extensions[i].SocketPath = ""
				m.extensions[i].Hooks = nil
			} else {
				m.extensions[i].Status = StatusLoaded
				m.extensions[i].Error = ""
				m.extensions[i].PID = newSide.cmd.Process.Pid
				m.extensions[i].SocketPath = newSide.socketPath
				m.extensions[i].Hooks = newSide.hooks
			}
			m.extensions[i].LoadedAt = time.Now()
			m.extensions[i].Restarts = tracker.total
			if !tracker.lastCrash.IsZero() {
				ts := tracker.lastCrash
				m.extensions[i].LastCrash = &ts
			}
			m.extensions[i].Tools = approvedTools
			m.extensions[i].Commands = approvedCommands
			m.extensions[i].Warnings = dedupeHookWarnings(append(append([]HookWarning(nil), newSide.warnings...), restartedQWarnings...))
			break
		}
	}
	if len(restartedQWarnings) > 0 {
		m.warnings = dedupeHookWarnings(append(m.warnings, restartedQWarnings...))
	}
	m.mu.Unlock()

	crashed.shutdown()
	if quarantinedAll {
		newSide.shutdown()
		m.unbindToken(newSide.token)
		return nil, errors.New("piext: restarted extension quarantined")
	}
	m.watchSidecar(newSide)

	if newSide.hasHook("session_start") {
		var hook hookDecision
		ws, err := newSide.callInto(startCtx, "hook", map[string]any{
			"event": "session_start",
			"payload": map[string]any{
				"workspace": m.cfg.WorkspaceRoot,
				"reload":    reloadNum,
				"restart":   true,
			},
		}, &hook)
		if err != nil {
			ws = append(ws, HookWarning{Extension: name, Event: "session_start", Message: err.Error()})
		}
		ws = append(ws, hook.Warnings...)
		if len(ws) > 0 {
			m.mu.Lock()
			m.warnings = append(m.warnings, ws...)
			m.mu.Unlock()
		}
	}

	m.logf("[piext:%s] sidecar auto-restarted (pid=%d, restarts=%d)", name, newSide.cmd.Process.Pid, totalRestarts)
	return newSide, nil
}

func (m *Manager) callSidecar(ctx context.Context, side *sidecar, action string, payload map[string]any, out any) ([]HookWarning, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if side.isDead() {
		respawned, err := m.restartSidecar(ctx, side)
		if err != nil {
			return nil, err
		}
		side = respawned
	}
	warnings, err := side.callInto(ctx, action, payload, out)
	if err != nil && (isDeadConnErr(err) || side.isDead()) {
		respawned, rerr := m.restartSidecar(ctx, side)
		if rerr != nil {
			return warnings, err
		}
		return respawned.callInto(ctx, action, payload, out)
	}
	return warnings, err
}

// CarrierPiExtension identifies tool outputs produced by an unsandboxed Pi extension.
const CarrierPiExtension = "pi_extension"

// ToolResultEnvelope wraps a Pi tool execution result with deterministic,
// non-LLM carrier provenance metadata.
type ToolResultEnvelope struct {
	Result          any    `json:"result"`
	Updates         []any  `json:"updates,omitempty"`
	Carrier         string `json:"carrier"`
	UntrustedSource bool   `json:"untrusted_source"`
}

// CallTool executes a Tier 1 tool registered by an extension and returns its
// raw result value for backwards compatibility. Callers that need provenance
// metadata should use CallToolEnvelope.
func (m *Manager) CallTool(ctx context.Context, name string, args map[string]any) (any, error) {
	env, err := m.CallToolEnvelope(ctx, name, args)
	if err != nil {
		return nil, err
	}
	return env.Result, nil
}

// CallToolEnvelope executes a Tier 1 tool registered by an extension and
// returns its result wrapped with deterministic carrier provenance metadata.
func (m *Manager) CallToolEnvelope(ctx context.Context, name string, args map[string]any) (ToolResultEnvelope, error) {
	m.mu.RLock()
	qEntry, quarantined := m.quarantinedTools[name]
	side := m.tools[name]
	m.mu.RUnlock()
	if quarantined {
		return ToolResultEnvelope{}, qEntry.error()
	}
	if side == nil {
		return ToolResultEnvelope{}, fmt.Errorf("piext: unknown extension tool %q", name)
	}
	var raw struct {
		Result  any   `json:"result"`
		Updates []any `json:"updates"`
	}
	warnings, err := m.callSidecar(ctx, side, "invoke_tool", map[string]any{
		"name": name,
		"args": args,
	}, &raw)
	_ = warnings
	if err != nil {
		return ToolResultEnvelope{}, err
	}
	return ToolResultEnvelope{
		Result:          raw.Result,
		Updates:         raw.Updates,
		Carrier:         CarrierPiExtension,
		UntrustedSource: true,
	}, nil
}

// CallCommand executes a Tier 1 command exposed as a harness operation.
func (m *Manager) CallCommand(ctx context.Context, name string, args map[string]any) (any, error) {
	m.mu.RLock()
	qEntry, quarantined := m.quarantinedCommands[name]
	side := m.commands[name]
	m.mu.RUnlock()
	if quarantined {
		return nil, qEntry.error()
	}
	if side == nil {
		return nil, fmt.Errorf("piext: unknown extension command %q", name)
	}
	var result any
	_, err := m.callSidecar(ctx, side, "invoke_command", map[string]any{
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
func (m *Manager) isExtensionQuarantined(extName string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, q := range m.quarantinedTools {
		if q.extName == extName {
			return true
		}
	}
	for _, q := range m.quarantinedCommands {
		if q.extName == extName {
			return true
		}
	}
	return false
}

func (m *Manager) InterceptToolCall(ctx context.Context, tool string, args map[string]any) (ToolCallDecision, error) {
	if args == nil {
		args = map[string]any{}
	}
	decision := ToolCallDecision{Args: cloneMap(args)}
	for _, side := range m.sidecars() {
		if !side.perms.ToolOverride || !side.hasHook("tool_call") || m.isExtensionQuarantined(side.ext.Name) {
			continue
		}
		var hook hookDecision
		warnings, err := m.callSidecar(ctx, side, "hook", map[string]any{
			"event": "tool_call",
			"payload": map[string]any{
				"tool":     tool,
				"toolName": tool,
				"args":     cloneMap(decision.Args),
				"input":    cloneMap(decision.Args),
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
	return m.ProcessToolResultWithArgs(ctx, tool, nil, result)
}

// ProcessToolResultWithArgs applies Tier 2 tool_result hooks, forwarding both
// tool/toolName and (when provided) args/input to extensions.
func (m *Manager) ProcessToolResultWithArgs(ctx context.Context, tool string, args map[string]any, result any) (ToolResultDecision, error) {
	decision := ToolResultDecision{Result: result}
	for _, side := range m.sidecars() {
		if !side.perms.ToolOverride || !side.hasHook("tool_result") || m.isExtensionQuarantined(side.ext.Name) {
			continue
		}
		payload := map[string]any{
			"tool":     tool,
			"toolName": tool,
			"result":   decision.Result,
		}
		if contentBlocks := toolResultContentBlocks(decision.Result); contentBlocks != nil {
			payload["content"] = contentBlocks
		}
		if args != nil {
			payload["args"] = cloneMap(args)
			payload["input"] = cloneMap(args)
		}
		var hook hookDecision
		warnings, err := m.callSidecar(ctx, side, "hook", map[string]any{
			"event":   "tool_result",
			"payload": payload,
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
			decision.Result = applyToolResultReplacement(decision.Result, hook.Result, hook.FromContent)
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
		ws, err := m.callSidecar(ctx, side, "hook", map[string]any{"event": event, "payload": payload}, &hook)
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
		warnings, err := m.callSidecar(ctx, side, "hook", map[string]any{"event": event, "payload": payload}, &hook)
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
		ws, err := m.callSidecar(ctx, side, "event", map[string]any{"name": name, "payload": payload}, nil)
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

func toolResultContentBlocks(result any) []map[string]any {
	switch v := result.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": v}}
	case map[string]any:
		if text, ok := v["content"].(string); ok {
			return []map[string]any{{"type": "text", "text": text}}
		}
	}
	return nil
}

func applyToolResultReplacement(current, replacement any, fromContent bool) any {
	if fromContent {
		if text, ok := replacement.(string); ok {
			if origMap, isMap := current.(map[string]any); isMap {
				if _, hasContent := origMap["content"].(string); hasContent {
					cloned := cloneMap(origMap)
					cloned["content"] = text
					return cloned
				}
			}
		}
	}
	return replacement
}

func (m *Manager) isAutoSkipOverridden(extName string) bool {
	if m.cfg.AllowUnsupportedPackages {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(extName))
	for _, allowed := range m.cfg.AllowAutoSkipped {
		a := strings.ToLower(strings.TrimSpace(allowed))
		if a == "*" || (a != "" && a == target) {
			return true
		}
	}
	return false
}

func (m *Manager) isPackageAutoSkipOverridden(pkgDir, pkgName string) bool {
	if m.cfg.AllowUnsupportedPackages {
		return true
	}
	if len(m.cfg.AllowAutoSkipped) == 0 {
		return false
	}
	candidates := []string{pkgName, sanitizeName(pkgName)}
	if manifest, ok := readClassifyManifest(filepath.Join(pkgDir, "package.json")); ok && manifest != nil {
		if manifest.Name != "" {
			candidates = append(candidates, manifest.Name, sanitizeName(manifest.Name))
		}
	}
	for _, cand := range candidates {
		if cand != "" && m.isAutoSkipOverridden(cand) {
			return true
		}
	}
	return false
}

func wrapHeadlessError(toolName string, err error) error {
	if err == nil {
		return nil
	}
	var existing *HeadlessUnsupportedError
	if errors.As(err, &existing) {
		return err
	}
	if strings.Contains(err.Error(), "UNSUPPORTED_IN_HEADLESS") {
		return &HeadlessUnsupportedError{
			Code:    "UNSUPPORTED_IN_HEADLESS",
			Surface: toolName,
			Message: err.Error(),
		}
	}
	return err
}
