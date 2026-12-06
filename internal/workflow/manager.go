// Package workflow owns local workflow state and dispatches operator-supplied commands.
package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
)

// Runner executes an explicit operator command inside the server's sandbox. It
// must terminate the whole process tree on cancellation and return an error on
// cancellation or nonzero exit. Bind the workspace read-only, hide private and
// control-plane state, and give workers write access only to worktree files.
// Keep shared Git metadata read-only and disable networking and credentials.
// Read-only checks receive no writable checkout mount.
type Runner func(ctx context.Context, worktree, command string, readOnly bool) (any, error)

const (
	stateVersion = 1
	maxState     = 32 << 20
	maxText      = 64 << 10
	maxTasks     = 512
	maxStreams   = 64
	maxEvents    = 4096
	maxWorkers   = 4
	maxPending   = 128
	// A terminal session can add a second copy of its bound ref (bounded by
	// the request size), a result, and up to two bounded transition events.
	maxStoredState = maxState + maxPending*(2*maxText+(32<<10))
)

var safeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}$`)

func validID(s string) bool { return safeID.MatchString(s) && !strings.Contains(s, "..") }

type record = map[string]any

type project struct {
	ID          string `json:"project_id"`
	Name        string `json:"name"`
	Root        string `json:"root_path"`
	Description string `json:"description,omitempty"`
	RepoURL     string `json:"repo_url,omitempty"`
}

type task struct {
	ID          string             `json:"task_id"`
	SessionID   string             `json:"session_id"`
	ProjectID   string             `json:"project_id,omitempty"`
	Root        string             `json:"root_path"`
	Title       string             `json:"title"`
	Status      string             `json:"status"`
	Goal        string             `json:"goal,omitempty"`
	Metadata    record             `json:"metadata,omitempty"`
	Checkpoints []record           `json:"checkpoints,omitempty"`
	Streams     map[string]*stream `json:"streams"`
}

type event struct {
	Cursor    uint64 `json:"cursor"`
	TaskID    string `json:"task_id"`
	StreamID  string `json:"stream_id"`
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	At        string `json:"at"`
}

type state struct {
	Version  int                  `json:"version"`
	Projects map[string]*project  `json:"projects"`
	Tasks    map[string]*task     `json:"tasks"`
	Sessions map[string]*session  `json:"sessions"`
	Evidence map[string]*evidence `json:"evidence"`
	Ledgers  map[string]*ledger   `json:"ledgers"`
	Cursor   uint64               `json:"cursor"`
	Events   []event              `json:"events"`
}

type Manager struct {
	root             string
	files            *os.Root
	dir              string
	lock             *os.File
	runner           Runner
	legacy           []string
	ctx              context.Context
	cancel           context.CancelFunc
	mu               sync.Mutex
	wg               sync.WaitGroup
	stopped          bool
	closed           bool
	failure          error
	closeOnce        sync.Once
	closeErr         error
	state            state
	committed        []byte
	evidenceReserved int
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
func New(root string, runner Runner) (*Manager, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	files, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	const dir = ".harness/state/workflow-go-v1"
	m := &Manager{root: abs, files: files, dir: dir, runner: runner, ctx: ctx, cancel: cancel,
		active: map[string]context.CancelFunc{}, checking: map[string]bool{},
		state: state{Version: stateVersion, Projects: map[string]*project{}, Tasks: map[string]*task{},
			Sessions: map[string]*session{}, Evidence: map[string]*evidence{}, Ledgers: map[string]*ledger{}}}
	if err := m.open(); err != nil {
		cancel()
		if m.lock != nil {
			_ = m.lock.Close()
		}
		_ = files.Close()
		return nil, err
	}
	m.mu.Lock()
	m.dispatch()
	err = m.failure
	m.mu.Unlock()
	if err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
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

func (m *Manager) open() error {
	if err := m.makeDirs(m.dir); err != nil {
		return err
	}
	lockName := filepath.Join(m.dir, "lock")
	if err := m.noSymlinks(lockName); err != nil {
		return err
	}
	// O_NOFOLLOW also pins the lock inode against last-component replacement.
	file, err := m.files.OpenFile(lockName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	m.lock = file
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock workflow state: %w", err)
	}
	for _, name := range []string{".harness/state/harness.sqlite3", ".harness/state/ledgers"} {
		if _, err := m.files.Lstat(name); err == nil {
			m.legacy = append(m.legacy, name)
		}
	}
	body, err := m.readBound(filepath.Join(m.dir, "state.json"), maxStoredState)
	if errors.Is(err, os.ErrNotExist) {
		m.committed, err = json.Marshal(m.state)
		return err
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &m.state); err != nil {
		return fmt.Errorf("decode workflow state: %w", err)
	}
	if m.state.Version != stateVersion || m.state.Projects == nil || m.state.Tasks == nil || m.state.Sessions == nil || m.state.Evidence == nil || m.state.Ledgers == nil {
		return errors.New("unsupported or incomplete Go workflow state")
	}
	m.committed = body
	changed := false
	for _, s := range m.state.Sessions {
		if s.Status == "running" || s.Status == "cancelling" {
			m.transition(s, "interrupted", "previous manager exited before the runner reported a terminal result")
			changed = true
		}
	}
	if changed {
		return m.persistTerminal()
	}
	return nil
}

func (m *Manager) Stop() {
	m.cancel()
	m.mu.Lock()
	if !m.stopped {
		m.stopped = true
		changed := false
		for _, s := range m.state.Sessions {
			switch s.Status {
			case "queued", "awaiting_handoff":
				m.transition(s, "cancelled", "manager stopped")
				changed = true
			case "running":
				m.transition(s, "cancelling", "manager stopped")
				changed = true
			}
		}
		if changed {
			_ = m.persistTerminal()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.Stop()
		m.mu.Lock()
		defer m.mu.Unlock()
		m.closed = true
		m.closeErr = errors.Join(m.failure, m.lock.Close(), m.files.Close())
	})
	return m.closeErr
}

var (
	errManagerStopped = errors.New("workflow manager stopped")
	errStateCapacity  = errors.New("workflow state capacity exceeded")
)

func (m *Manager) persist() error {
	return m.commitState(false)
}

func (m *Manager) persistTerminal() error {
	return m.commitState(true)
}

func (m *Manager) commitState(terminal bool) error {
	if m.failure != nil {
		return m.failure
	}
	body, err := m.encodeState(m.state, terminal)
	if err != nil {
		return m.rejectState(err)
	}
	return m.writeState(body)
}

func (m *Manager) encodeState(next state, terminal bool) ([]byte, error) {
	body, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	size := len(body) + m.evidenceReserved
	if size > maxStoredState || !terminal && size > maxState && len(body) >= len(m.committed) {
		return nil, errStateCapacity
	}
	return body, nil
}

func (m *Manager) writeState(body []byte) error {
	if err := m.atomicWrite(filepath.Join(m.dir, "state.json"), body, maxStoredState); err != nil {
		m.failure = fmt.Errorf("persist workflow state: %w", err)
		m.cancel()
		return m.failure
	}
	m.committed = body
	return nil
}

func (m *Manager) rejectState(reason error) error {
	// Decode into a fresh state so a rejected map insertion cannot survive.
	var previous state
	if err := json.Unmarshal(m.committed, &previous); err != nil {
		m.failure = fmt.Errorf("restore committed workflow state: %w", err)
		m.cancel()
		return m.failure
	}
	m.state = previous
	return reason
}

func uid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (m *Manager) atomicWrite(name string, body []byte, limit int) error {
	if len(body) > limit {
		return fmt.Errorf("%s exceeds %d bytes", name, limit)
	}
	if err := m.noSymlinks(name); err != nil {
		return err
	}
	dir := filepath.Dir(name)
	tmp := filepath.Join(dir, ".workflow-"+uid())
	file, err := m.files.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer m.files.Remove(tmp)
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := m.files.Rename(tmp, name); err != nil {
		return err
	}
	d, err := m.files.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (m *Manager) relative(raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return "", errors.New("invalid workspace path")
	}
	if filepath.IsAbs(raw) {
		rel, err := filepath.Rel(m.root, raw)
		if err != nil {
			return "", err
		}
		raw = rel
	}
	clean := filepath.Clean(raw)
	if !filepath.IsLocal(clean) {
		return "", fmt.Errorf("path outside workspace: %q", raw)
	}
	return clean, nil
}

func (m *Manager) noSymlinks(name string) error {
	if !filepath.IsLocal(name) {
		return fmt.Errorf("invalid relative path: %q", name)
	}
	if name == "." {
		return nil
	}
	var prefix string
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		fi, err := m.files.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is disallowed: %s", prefix)
		}
	}
	return nil
}

func (m *Manager) makeDirs(name string) error {
	if err := m.noSymlinks(name); err != nil {
		return err
	}
	return m.files.MkdirAll(name, 0700)
}

func (m *Manager) readBound(name string, limit int) ([]byte, error) {
	if err := m.noSymlinks(name); err != nil {
		return nil, err
	}
	f, err := m.files.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > int64(limit) {
		return nil, fmt.Errorf("not a bounded regular file: %s", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if len(b) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", limit, name)
	}
	return b, err
}

func (m *Manager) userDir(raw string, allowWorktree bool) (string, error) {
	rel, err := m.relative(raw)
	if err != nil {
		return "", err
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == ".git" || part == ".harness" || (!allowWorktree && part == ".wt") {
			return "", fmt.Errorf("restricted workspace path: %q", raw)
		}
	}
	if err := m.noSymlinks(rel); err != nil {
		return "", err
	}
	fi, err := m.files.Stat(rel)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("not a directory: %q", raw)
	}
	return rel, nil
}

func str(args record, key string) string { v, _ := args[key].(string); return v }
func flag(args record, key string) bool  { v, _ := args[key].(bool); return v }
func integer(args record, key string, fallback, lo, hi int) (int, error) {
	v := args[key]
	if v == nil {
		return fallback, nil
	}
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case float64:
		n = int64(x)
		if float64(n) != x {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
	case json.Number:
		var err error
		n, err = x.Int64()
		if err != nil {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if n < int64(lo) || n > int64(hi) {
		return 0, fmt.Errorf("%s must be between %d and %d", key, lo, hi)
	}
	return int(n), nil
}

func action(args record, fallback string) string {
	if s := strings.TrimSpace(str(args, "action")); s != "" {
		return strings.ToLower(s)
	}
	return fallback
}

func listArg(args record, key string) ([]string, error) {
	csvKey := key + "_csv"
	value, native := args[key]
	csvValue, legacy := args[csvKey]
	if native && legacy {
		return nil, fmt.Errorf("supply only one of %s and %s", key, csvKey)
	}
	var items []string
	var err error
	field := key
	switch v := value.(type) {
	case nil:
		if legacy && csvValue != nil {
			csv, ok := csvValue.(string)
			if !ok {
				return nil, fmt.Errorf("%s must be a string", csvKey)
			}
			if csv != "" {
				if strings.Count(csv, ",") >= maxStreams {
					return nil, fmt.Errorf("too many entries for %s", csvKey)
				}
				items = strings.Split(csv, ",")
				field = csvKey
			}
		}
		if raw := str(args, key+"_json"); raw != "" {
			err = json.Unmarshal([]byte(raw), &items)
		}
	case []string:
		items = slices.Clone(v)
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s must contain strings", key)
			}
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("%s must be a list", key)
	}
	if err != nil {
		return nil, err
	}
	if len(items) > maxStreams {
		return nil, fmt.Errorf("too many entries for %s", key)
	}
	for i, s := range items {
		items[i] = strings.TrimSpace(s)
		if items[i] == "" || len(items[i]) > maxText || strings.ContainsRune(s, 0) {
			return nil, fmt.Errorf("invalid item in %s", field)
		}
	}
	return items, nil
}

// readOnlyAfterStop lists inspection operations that stay available after Stop.
// Keep action defaults in sync with their handlers.
func readOnlyAfterStop(name string, args record) bool {
	switch name {
	case "project_manage":
		return slices.Contains([]string{"list", "get"}, action(args, "list"))
	case "task_manage", "worker_manage":
		return slices.Contains([]string{"list", "get", "list_checkpoints", "poll", "session"}, action(args, "list"))
	case "worktree_manage":
		return slices.Contains([]string{"list", "verify"}, action(args, "list"))
	case "v2_stream_plan":
		return action(args, "list") == "list"
	case "recovery_ledger":
		return action(args, "status") == "status"
	case "memory_manage":
		return slices.Contains([]string{"read", "search"}, action(args, "read"))
	case "skill_manage":
		return slices.Contains([]string{"read", "read_file"}, action(args, "read"))
	case "workspace_bootstrap", "skill_list":
		return true
	default:
		return false
	}
}

func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(args)
	if err != nil || len(body) > 2*maxText {
		return nil, errors.New("workflow arguments must be bounded JSON")
	}
	for key, value := range args {
		if s, ok := value.(string); ok && (len(s) > maxText || strings.ContainsRune(s, 0)) {
			return nil, fmt.Errorf("invalid or oversized argument %s", key)
		}
	}
	if name == "v2_verify_stream" || name == "v2_verify_integration" {
		return m.verify(ctx, name, args)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || ((m.stopped || m.ctx.Err() != nil) && !readOnlyAfterStop(name, args)) {
		return nil, errManagerStopped
	}
	if m.failure != nil {
		return nil, m.failure
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var output any
	switch name {
	case "project_manage":
		output, err = m.projects(ctx, args)
	case "task_manage", "worker_manage":
		output, err = m.tasks(ctx, args)
	case "worktree_manage":
		output, err = m.worktrees(ctx, args)
	case "workspace_bootstrap":
		output, err = m.bootstrap(args)
	case "memory_manage":
		output, err = m.memory(args)
	case "skill_list":
		output, err = m.skills(args)
	case "skill_manage":
		output, err = m.skill(args)
	case "v2_stream_plan":
		output, err = m.plans(ctx, args)
	case "v2_record_verdict":
		output, err = m.verdict(ctx, args)
	case "recovery_ledger":
		output, err = m.recovery(args)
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
