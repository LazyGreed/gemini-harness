// Package workflow owns local workflow state and dispatches operator-supplied commands.
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

// Manager coordinates persisted workflow state, Git worktrees, stream plans,
// mechanical verification, recovery ledgers, and workspace skills.
type Manager struct {
	store            *stateStore
	runner           Runner
	homeDir          string
	quarantine       *quarantine.Store
	ctx              context.Context
	cancel           context.CancelFunc
	mu               sync.Mutex
	wg               sync.WaitGroup
	stopped          bool
	closed           bool
	closeOnce        sync.Once
	closeErr         error
	importingProject bool
	active           map[string]context.CancelFunc
	checking         map[string]bool

	guiEvidenceValidator    func(ctx context.Context, taskID string, evidenceIDs []string) error
	worktreeRootValidator   func(repoRoot string) error
	projectMetadataEnroller func(ctx context.Context, slug, stagedCheckout string) error
}

// New opens a single-writer local state store under the workspace. Legacy SQL
// state is quarantined in place by the versioned namespace and never trusted as
// Go workflow evidence.
func New(root string, runner Runner, opts ...Option) (*Manager, error) {
	cfg := managerConfig{
		maxStateBytes:  MaxStateBytes,
		maxStoredBytes: MaxStoredStateBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	store, err := newStateStore(root, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		store:      store,
		runner:     runner,
		homeDir:    cfg.homeDir,
		quarantine: cfg.quarantineStore,
		ctx:        ctx,
		cancel:     cancel,
		active:     map[string]context.CancelFunc{},
		checking:   map[string]bool{},
	}
	if err := m.reconcileOnOpen(); err != nil {
		cancel()
		_ = store.close()
		return nil, err
	}
	m.mu.Lock()
	(taskService{m: m}).dispatch()
	err = m.store.failure
	m.mu.Unlock()
	if err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
}

func (m *Manager) reconcileOnOpen() error {
	ts := taskService{m: m}
	changed := false
	for _, s := range m.store.state.Sessions {
		if s.Status == string(SessionRunning) || s.Status == string(SessionCancelling) {
			ts.transition(s, string(SessionInterrupted), "previous manager exited before the runner reported a terminal result")
			changed = true
		}
	}
	if changed {
		return m.persistTerminal()
	}
	return nil
}

// WorkspaceRoot returns the canonical workspace root directory.
func (m *Manager) WorkspaceRoot() string {
	return m.store.root
}

// StateDir returns the workspace-relative state directory path.
func (m *Manager) StateDir() string {
	return m.store.dir
}

// StateStats returns a snapshot of current persisted and reserved state byte counts.
func (m *Manager) StateStats() StateStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.stats()
}

// Project returns a copy of the registered project for id, if present in memory.
func (m *Manager) Project(id string) (Project, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.store.state.Projects[id]
	if p == nil {
		return Project{}, false
	}
	return *p, true
}

// GuidanceForPath resolves directory-scoped guidance files (AGENTS.md, GEMINI.md,
// CLAUDE.md) along the ancestor chain from the project or workspace root down to
// targetPath in outermost-to-innermost order.
func (m *Manager) GuidanceForPath(projectID, targetPath string) ([]NestedGuidanceDocument, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerStopped
	}
	if m.store.failure != nil {
		return nil, m.store.failure
	}
	root, err := (projectService{m: m}).rootFor(projectID)
	if err != nil {
		return nil, err
	}
	return (workspaceService{m: m}).guidanceForPath(root, targetPath)
}

// SetGUIEvidenceValidator installs the app's validator for GUI evidence references.
// The validator runs with the manager locked and must not call back into it.
// A nil validator disables GUI evidence references.
func (m *Manager) SetGUIEvidenceValidator(validate func(ctx context.Context, taskID string, evidenceIDs []string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.guiEvidenceValidator = validate
}

// SetWorktreeRootValidator installs the app's admission check for managed
// checkout creation and recovery. The validator receives the absolute primary
// repo root while the manager is locked and must not call back into it.
// A nil validator allows creation under the manager's usual Git checks.
func (m *Manager) SetWorktreeRootValidator(validate func(repoRoot string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.worktreeRootValidator = validate
}

// SetProjectMetadataEnroller installs the app callback that reserves the Git
// metadata path of a validated project before publication or registration.
// The workspace-relative staged checkout is empty for an existing checkout.
// The callback runs under the manager lock and must not call back into it.
func (m *Manager) SetProjectMetadataEnroller(enroll func(ctx context.Context, slug, stagedCheckout string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.projectMetadataEnroller = enroll
}

// SetQuarantineStore installs or clears the RFC-0010 contract quarantine store
// used to evaluate discovered skills on list, bootstrap, and read operations.
func (m *Manager) SetQuarantineStore(store *quarantine.Store) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.quarantine = store
}

// QuarantineStore returns the configured RFC-0010 contract quarantine store, or nil.
func (m *Manager) QuarantineStore() *quarantine.Store {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.quarantine
}

// Stop cancels active runners, verifications, and imports, records cancellation,
// and waits for active goroutines to finish.
func (m *Manager) Stop() {
	m.cancel()
	m.mu.Lock()
	if !m.stopped {
		m.stopped = true
		ts := taskService{m: m}
		changed := false
		for _, s := range m.store.state.Sessions {
			switch SessionStatus(s.Status) {
			case SessionQueued, SessionAwaitingHandoff:
				ts.transition(s, string(SessionCancelled), "manager stopped")
				changed = true
			case SessionRunning:
				ts.transition(s, string(SessionCancelling), "manager stopped")
				changed = true
			}
		}
		if changed {
			// Any persistence error is recorded in m.store.failure and returned by Close.
			_ = m.persistTerminal()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Close stops active work and releases the workflow state lock and root handle.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.Stop()
		m.mu.Lock()
		defer m.mu.Unlock()
		m.closed = true
		m.closeErr = m.store.close()
	})
	return m.closeErr
}

func (m *Manager) persist() error {
	return m.store.persist(m.cancel)
}

func (m *Manager) persistTerminal() error {
	return m.store.persistTerminal(m.cancel)
}

func (m *Manager) pathBusy(path string) bool {
	if m.checking[path] {
		return true
	}
	for _, s := range m.store.state.Sessions {
		if s.Worktree == path && SessionStatus(s.Status).IsOpen() {
			return true
		}
	}
	return false
}

func (m *Manager) pathBound(path string) bool {
	for _, t := range m.store.state.Tasks {
		if TaskStatus(t.Status).IsClosed() {
			continue
		}
		if integration, err := checkoutPath(m.taskRepo(t), t.ID, "integration", "", 0); err == nil && integration == path {
			return true
		}
		for _, s := range t.Streams {
			if s.Worktree == path {
				return true
			}
		}
	}
	return false
}

func (m *Manager) taskRepo(t *Task) string {
	return filepath.Join(m.store.root, t.Root)
}

// readOnlyAfterStop lists inspection operations that stay available after Stop.
// Keep action defaults in sync with their handlers.
func readOnlyAfterStop(name string, args map[string]any) bool {
	switch name {
	case "project_manage":
		return slices.Contains([]string{"list", "get"}, actionArg(args, "list"))
	case "task_manage", "worker_manage":
		return slices.Contains([]string{"list", "get", "list_checkpoints", "poll", "session"}, actionArg(args, "list"))
	case "worktree_manage":
		return slices.Contains([]string{"list", "verify"}, actionArg(args, "list"))
	case "v2_stream_plan":
		return actionArg(args, "list") == "list"
	case "recovery_ledger":
		return actionArg(args, "status") == "status"
	case "skill_manage":
		return slices.Contains([]string{"list", "read", "read_file", "quarantine_status", "quarantine_diff"}, actionArg(args, "read"))
	case "workspace_bootstrap", "skill_list":
		return true
	default:
		return false
	}
}

// Call dispatches an MCP/tool request to the corresponding workflow domain service.
func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(args)
	if err != nil || len(body) > 2*MaxTextBytes {
		return nil, errors.New("workflow arguments must be bounded JSON")
	}
	for key, value := range args {
		if s, ok := value.(string); ok && (len(s) > MaxTextBytes || strings.ContainsRune(s, 0)) {
			return nil, fmt.Errorf("invalid or oversized argument %s", key)
		}
	}
	if name == "v2_verify_stream" || name == "v2_verify_integration" {
		return (verifyService{m: m}).verify(ctx, name, args)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || ((m.stopped || m.ctx.Err() != nil) && !readOnlyAfterStop(name, args)) {
		return nil, ErrManagerStopped
	}
	if m.store.failure != nil {
		return nil, m.store.failure
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var output any
	switch name {
	case "project_manage":
		output, err = (projectService{m: m}).handle(ctx, args)
	case "task_manage", "worker_manage":
		output, err = (taskService{m: m}).handle(ctx, args)
	case "worktree_manage":
		output, err = (worktreeService{m: m}).handle(ctx, args)
	case "workspace_bootstrap":
		output, err = (workspaceService{m: m}).bootstrap(args)
	case "skill_list":
		output, err = (workspaceService{m: m}).listSkills(args)
	case "skill_manage":
		output, err = (workspaceService{m: m}).manageSkill(args)
	case "v2_stream_plan":
		output, err = (planService{m: m}).handle(ctx, args)
	case "v2_record_verdict":
		output, err = (verifyService{m: m}).recordVerdict(ctx, args)
	case "recovery_ledger":
		output, err = (recoveryService{m: m}).handle(args)
	default:
		return nil, fmt.Errorf("unknown workflow tool %q", name)
	}
	if err != nil {
		return nil, err
	}
	// Never publish state pointers that a caller could mutate after unlocking.
	return detached(output)
}

func detached(value any) (any, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var result any
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}
	return result, nil
}
