package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultSSHConnectTimeout = 10 * time.Second
	defaultMaxExecOutput     = 1 << 20
	maxMachineIDLength       = 64
)

var (
	// ErrInvalidMachine indicates a malformed MachineID, transport, or MachineSpec.
	ErrInvalidMachine = errors.New("routing: invalid machine specification")
	// ErrMachineNotFound indicates the requested MachineID is not registered.
	ErrMachineNotFound = errors.New("routing: machine not found")
	// ErrMachineDisabled indicates the requested machine is registered but disabled.
	ErrMachineDisabled = errors.New("routing: machine is disabled")
)

// MachineID uniquely identifies an execution target machine.
type MachineID string

// Validate checks that MachineID is non-empty and contains only safe identifier characters.
func (id MachineID) Validate() error {
	raw := string(id)
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%w: machine id must be non-empty without surrounding whitespace", ErrInvalidMachine)
	}
	if len(raw) > maxMachineIDLength {
		return fmt.Errorf("%w: machine id exceeds %d characters", ErrInvalidMachine, maxMachineIDLength)
	}
	if raw[0] == '-' || raw[0] == '.' {
		return fmt.Errorf("%w: machine id must not start with %q", ErrInvalidMachine, raw[0])
	}
	for _, r := range raw {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("%w: machine id contains invalid character %q", ErrInvalidMachine, r)
		}
	}
	return nil
}

// MachineTransport identifies how commands are executed on a machine.
type MachineTransport string

const (
	// TransportLocal executes commands natively on the local Linux host.
	TransportLocal MachineTransport = "local"
	// TransportSSH executes commands over non-interactive SSH.
	TransportSSH MachineTransport = "ssh"
)

// Validate checks that MachineTransport is a supported transport value.
func (t MachineTransport) Validate() error {
	switch t {
	case TransportLocal, TransportSSH:
		return nil
	default:
		return fmt.Errorf("%w: unsupported transport %q", ErrInvalidMachine, string(t))
	}
}

// MachineSpec describes a registered execution machine.
type MachineSpec struct {
	ID            MachineID        `json:"id"`
	Label         string           `json:"label,omitempty"`
	Transport     MachineTransport `json:"transport"`
	Host          string           `json:"host,omitempty"`
	User          string           `json:"user,omitempty"`
	Port          int              `json:"port,omitempty"`
	WorkspaceRoot string           `json:"workspace_root,omitempty"`
	Tags          []string         `json:"tags,omitempty"`
	Enabled       bool             `json:"enabled"`
}

// Validate checks that MachineSpec fields are structurally valid and safe against option injection.
func (s MachineSpec) Validate() error {
	if err := s.ID.Validate(); err != nil {
		return err
	}
	if err := s.Transport.Validate(); err != nil {
		return err
	}
	if s.Port < 0 || s.Port > 65535 {
		return fmt.Errorf("%w: port %d out of range", ErrInvalidMachine, s.Port)
	}
	if s.Transport == TransportSSH {
		if err := validateSSHToken("host", s.Host, true); err != nil {
			return err
		}
		if err := validateSSHToken("user", s.User, false); err != nil {
			return err
		}
	}
	if strings.ContainsRune(s.WorkspaceRoot, 0) {
		return fmt.Errorf("%w: workspace_root contains NUL byte", ErrInvalidMachine)
	}
	return nil
}

func validateSSHToken(field, value string, required bool) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if required {
			return fmt.Errorf("%w: ssh %s is required", ErrInvalidMachine, field)
		}
		return nil
	}
	if trimmed != value {
		return fmt.Errorf("%w: ssh %s must not have surrounding whitespace", ErrInvalidMachine, field)
	}
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("%w: ssh %s must not start with '-'", ErrInvalidMachine, field)
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '@' {
			return fmt.Errorf("%w: ssh %s contains invalid character %q", ErrInvalidMachine, field, r)
		}
	}
	return nil
}

func cloneMachineSpec(s MachineSpec) MachineSpec {
	cp := s
	if len(s.Tags) > 0 {
		cp.Tags = append([]string(nil), s.Tags...)
	}
	return cp
}

type persistedMachineRegistry struct {
	Machines []MachineSpec `json:"machines"`
}

// MachineRegistry stores and resolves MachineSpec definitions with atomic JSON persistence.
type MachineRegistry struct {
	statePath string
	mu        sync.RWMutex
	machines  map[MachineID]MachineSpec
	sortedIDs []MachineID
	tagIndex  map[string][]MachineID
}

// NewMachineRegistry creates a MachineRegistry backed by statePath.
// Existing state is loaded if statePath already exists.
func NewMachineRegistry(statePath string) (*MachineRegistry, error) {
	trimmed := strings.TrimSpace(statePath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return nil, fmt.Errorf("%w: state path is required", ErrInvalidMachine)
	}
	cleaned := filepath.Clean(trimmed)
	reg := &MachineRegistry{
		statePath: cleaned,
		machines:  map[MachineID]MachineSpec{},
	}
	data, err := os.ReadFile(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return reg, nil
		}
		return nil, fmt.Errorf("routing: read machine registry: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return reg, nil
	}
	var persisted persistedMachineRegistry
	if err := json.Unmarshal(data, &persisted); err != nil {
		return nil, fmt.Errorf("routing: decode machine registry: %w", err)
	}
	for _, spec := range persisted.Machines {
		if err := spec.Validate(); err != nil {
			return nil, fmt.Errorf("routing: persisted machine %q: %w", spec.ID, err)
		}
		reg.machines[spec.ID] = cloneMachineSpec(spec)
	}
	reg.rebuildIndexesLocked()
	return reg, nil
}

// Register validates and persists a MachineSpec (inserting or updating by ID).
func (r *MachineRegistry) Register(spec MachineSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	prev, existed := r.machines[spec.ID]
	r.machines[spec.ID] = cloneMachineSpec(spec)
	r.rebuildIndexesLocked()
	if err := r.saveLocked(); err != nil {
		if existed {
			r.machines[spec.ID] = prev
		} else {
			delete(r.machines, spec.ID)
		}
		r.rebuildIndexesLocked()
		return err
	}
	return nil
}

// Unregister removes a registered machine by ID and persists the updated registry.
func (r *MachineRegistry) Unregister(id MachineID) error {
	if err := id.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	prev, ok := r.machines[id]
	if !ok {
		return fmt.Errorf("%w: %q", ErrMachineNotFound, id)
	}
	delete(r.machines, id)
	r.rebuildIndexesLocked()
	if err := r.saveLocked(); err != nil {
		r.machines[id] = prev
		r.rebuildIndexesLocked()
		return err
	}
	return nil
}

// List returns all registered machines sorted by MachineID.
func (r *MachineRegistry) List() []MachineSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.listLocked()
}

// Resolve looks up an enabled machine by ID.
func (r *MachineRegistry) Resolve(id MachineID) (MachineSpec, error) {
	if err := id.Validate(); err != nil {
		return MachineSpec{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	spec, ok := r.machines[id]
	if !ok {
		return MachineSpec{}, fmt.Errorf("%w: %q", ErrMachineNotFound, id)
	}
	if !spec.Enabled {
		return MachineSpec{}, fmt.Errorf("%w: %q", ErrMachineDisabled, id)
	}
	return cloneMachineSpec(spec), nil
}

// ResolveByTag returns all enabled machines carrying the given tag, sorted by MachineID.
func (r *MachineRegistry) ResolveByTag(tag string) []MachineSpec {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	ids := r.tagIndex[tag]
	if len(ids) == 0 {
		return nil
	}
	out := make([]MachineSpec, 0, len(ids))
	for _, id := range ids {
		if spec, ok := r.machines[id]; ok && spec.Enabled {
			out = append(out, cloneMachineSpec(spec))
		}
	}
	return out
}

func (r *MachineRegistry) rebuildIndexesLocked() {
	ids := make([]MachineID, 0, len(r.machines))
	for id := range r.machines {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return ids[i] < ids[j]
	})
	r.sortedIDs = ids

	tagIdx := make(map[string][]MachineID)
	for _, id := range ids {
		spec := r.machines[id]
		if !spec.Enabled || len(spec.Tags) == 0 {
			continue
		}
		var seen map[string]struct{}
		if len(spec.Tags) > 1 {
			seen = make(map[string]struct{}, len(spec.Tags))
		}
		for _, t := range spec.Tags {
			if seen != nil {
				if _, dup := seen[t]; dup {
					continue
				}
				seen[t] = struct{}{}
			}
			tagIdx[t] = append(tagIdx[t], id)
		}
	}
	r.tagIndex = tagIdx
}

func (r *MachineRegistry) listLocked() []MachineSpec {
	out := make([]MachineSpec, 0, len(r.sortedIDs))
	for _, id := range r.sortedIDs {
		out = append(out, cloneMachineSpec(r.machines[id]))
	}
	return out
}

func (r *MachineRegistry) saveLocked() error {
	dir := filepath.Dir(r.statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("routing: create registry directory: %w", err)
	}
	payload := persistedMachineRegistry{Machines: r.listLocked()}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("routing: encode machine registry: %w", err)
	}
	data = append(data, '\n')
	if err := safefs.WriteFileAtomic(r.statePath, data, 0o600); err != nil {
		return fmt.Errorf("routing: persist machine registry: %w", err)
	}
	return nil
}

// ExecRequest specifies a command execution routed to a registered machine.
type ExecRequest struct {
	MachineID MachineID
	Command   string
	Args      []string
	WorkDir   string
	Env       []string
	Stdin     string
	Timeout   time.Duration
}

// ExecResult records the outcome of a routed command execution.
type ExecResult struct {
	MachineID MachineID        `json:"machine_id"`
	Transport MachineTransport `json:"transport"`
	ExitCode  int              `json:"exit_code"`
	Stdout    string           `json:"stdout"`
	Stderr    string           `json:"stderr"`
	Duration  time.Duration    `json:"duration"`
}

// MachineExecutorOption configures a MachineExecutor.
type MachineExecutorOption func(*MachineExecutor)

// WithSSHBinary overrides the ssh executable path used for TransportSSH.
func WithSSHBinary(path string) MachineExecutorOption {
	return func(e *MachineExecutor) {
		if strings.TrimSpace(path) != "" {
			e.sshBinary = strings.TrimSpace(path)
		}
	}
}

// WithConnectTimeout configures the SSH ConnectTimeout duration.
func WithConnectTimeout(d time.Duration) MachineExecutorOption {
	return func(e *MachineExecutor) {
		if d > 0 {
			e.connectTimeout = d
		}
	}
}

// WithMaxOutputBytes caps stdout and stderr capture sizes.
func WithMaxOutputBytes(n int) MachineExecutorOption {
	return func(e *MachineExecutor) {
		if n > 0 {
			e.maxOutputBytes = n
		}
	}
}

// WithAllowNetwork configures a policy check invoked before SSH remote execution.
func WithAllowNetwork(fn func() bool) MachineExecutorOption {
	return func(e *MachineExecutor) {
		e.allowNetwork = fn
	}
}

// MachineExecutor executes commands on local or remote SSH machines registered
// in a MachineRegistry.
type MachineExecutor struct {
	registry       *MachineRegistry
	sshBinary      string
	connectTimeout time.Duration
	maxOutputBytes int
	allowNetwork   func() bool
}

// NewMachineExecutor creates a MachineExecutor backed by registry.
func NewMachineExecutor(registry *MachineRegistry, opts ...MachineExecutorOption) *MachineExecutor {
	e := &MachineExecutor{
		registry:       registry,
		sshBinary:      "ssh",
		connectTimeout: defaultSSHConnectTimeout,
		maxOutputBytes: defaultMaxExecOutput,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// Execute resolves req.MachineID and runs req.Command on that machine.
func (e *MachineExecutor) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if e == nil || e.registry == nil {
		return ExecResult{}, fmt.Errorf("%w: machine registry is required", ErrInvalidMachine)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.Command) == "" {
		return ExecResult{}, fmt.Errorf("%w: command is required", ErrInvalidMachine)
	}
	spec, err := e.registry.Resolve(req.MachineID)
	if err != nil {
		return ExecResult{}, err
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	start := time.Now()
	var cmd *exec.Cmd
	switch spec.Transport {
	case TransportLocal:
		cmd, err = e.buildLocalCommand(runCtx, spec, req)
	case TransportSSH:
		if e.allowNetwork != nil && !e.allowNetwork() {
			return ExecResult{}, errors.New("routing: ssh execution is disabled by allow_network=false policy")
		}
		cmd, err = e.buildSSHCommand(runCtx, spec, req)
	default:
		return ExecResult{}, fmt.Errorf("%w: unsupported transport %q", ErrInvalidMachine, spec.Transport)
	}
	if err != nil {
		return ExecResult{}, err
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond
	if req.Stdin != "" {
		cmd.Stdin = strings.NewReader(req.Stdin)
	}

	stdout := safefs.NewLimitedBuffer(e.maxOutputBytes)
	stderr := safefs.NewLimitedBuffer(e.maxOutputBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	elapsed := time.Since(start)
	res := ExecResult{
		MachineID: spec.ID,
		Transport: spec.Transport,
		Stdout:    stdout.StringUTF8(),
		Stderr:    stderr.StringUTF8(),
		Duration:  elapsed,
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && runCtx.Err() == nil {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		if runCtx.Err() != nil {
			return res, fmt.Errorf("routing: execute on %q: %w", spec.ID, runCtx.Err())
		}
		return res, fmt.Errorf("routing: execute on %q: %w", spec.ID, runErr)
	}
	return res, nil
}

func (e *MachineExecutor) buildLocalCommand(ctx context.Context, spec MachineSpec, req ExecRequest) (*exec.Cmd, error) {
	workDir, err := resolveLocalWorkDir(spec.WorkspaceRoot, req.WorkDir)
	if err != nil {
		return nil, err
	}
	env, err := buildSafeLocalEnv(os.Environ(), req.Env)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, req.Command, req.Args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = env
	return cmd, nil
}

func (e *MachineExecutor) buildSSHCommand(ctx context.Context, spec MachineSpec, req ExecRequest) (*exec.Cmd, error) {
	args, err := BuildSSHArgs(spec, req, e.connectTimeout)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, e.sshBinary, args...)
	cmd.Env = filterBaseEnv(os.Environ(), true)
	return cmd, nil
}

func resolveLocalWorkDir(workspaceRoot, workDir string) (string, error) {
	baseRoot := strings.TrimSpace(workspaceRoot)
	if baseRoot == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("%w: resolve current directory: %v", ErrInvalidMachine, err)
		}
		baseRoot = cwd
	}
	resolved, err := hostpath.Resolve(baseRoot, workDir, false)
	if err != nil {
		return "", fmt.Errorf("%w: work_dir: %v", ErrInvalidMachine, err)
	}
	if seg := protectedWorkDirSegment(resolved); seg != "" {
		return "", fmt.Errorf("%w: work_dir cannot access protected %s directory", ErrInvalidMachine, seg)
	}
	return resolved, nil
}

func protectedWorkDirSegment(p string) string {
	for _, part := range strings.Split(filepath.Clean(p), string(filepath.Separator)) {
		if part == ".harness" || part == ".git" || part == ".wt" {
			return part
		}
	}
	return ""
}

func buildSafeLocalEnv(base []string, extra []string) ([]string, error) {
	env := filterBaseEnv(base, false)
	for _, entry := range extra {
		if strings.ContainsRune(entry, 0) {
			return nil, fmt.Errorf("%w: env entry contains NUL byte", ErrInvalidMachine)
		}
		key, _, hasEq := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		if !hasEq || key == "" {
			return nil, fmt.Errorf("%w: invalid env entry %q", ErrInvalidMachine, entry)
		}
		if isBlockedOverrideEnvKey(key) {
			return nil, fmt.Errorf("%w: forbidden env override %q", ErrInvalidMachine, key)
		}
		env = append(env, entry)
	}
	return env, nil
}

func filterBaseEnv(base []string, allowSSHAgent bool) []string {
	out := make([]string, 0, len(base))
	hasPath := false
	for _, entry := range base {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || key == "" {
			continue
		}
		if isSensitiveEnvKey(key, allowSSHAgent) {
			continue
		}
		if key == "PATH" {
			hasPath = true
		}
		out = append(out, entry)
	}
	if !hasPath {
		out = append(out, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	return out
}

func isBlockedOverrideEnvKey(key string) bool {
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "LD_PRELOAD", "LD_AUDIT", "DYLD_INSERT_LIBRARIES", "BASH_ENV", "ENV", "PROMPT_COMMAND":
		return true
	default:
		return false
	}
}

func isSensitiveEnvKey(key string, allowSSHAgent bool) bool {
	k := strings.ToUpper(strings.TrimSpace(key))
	if k == "" {
		return true
	}
	if isBlockedOverrideEnvKey(k) {
		return true
	}
	if !allowSSHAgent && (k == "SSH_AUTH_SOCK" || k == "SSH_AGENT_PID" || k == "GPG_AGENT_INFO") {
		return true
	}
	for _, prefix := range []string{
		"GEMINI_", "MCP_", "HARNESS_", "NIGHTCORD_", "CUA_",
		"AWS_", "AZURE_", "GCP_", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_",
		"OPENAI_", "ANTHROPIC_", "HUGGING_FACE_", "HF_TOKEN",
		"GITHUB_", "GH_TOKEN", "GITLAB_", "BITBUCKET_",
		"NPM_TOKEN", "PYPI_", "CARGO_REGISTRY_TOKEN", "DOCKER_", "KUBECONFIG",
		"STRIPE_", "TWILIO_", "SLACK_", "DISCORD_", "TELEGRAM_",
	} {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	for _, sub := range []string{
		"SECRET", "TOKEN", "PASSWORD", "PASSWD",
		"API_KEY", "APIKEY", "PRIVATE_KEY", "CREDENTIAL",
		"AUTH", "COOKIE", "SESSION", "SIGNING", "ENCRYPTION",
		"BEARER", "OAUTH", "ACCESS_KEY", "DATABASE_URL", "DSN",
	} {
		if allowSSHAgent && k == "SSH_AUTH_SOCK" {
			continue
		}
		if strings.Contains(k, sub) {
			return true
		}
	}
	return false
}

// BuildSSHArgs builds non-interactive SSH arguments enforcing BatchMode=yes,
// ConnectTimeout, and safe shell-quoting of the remote command.
func BuildSSHArgs(spec MachineSpec, req ExecRequest, connectTimeout time.Duration) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if spec.Transport != TransportSSH {
		return nil, fmt.Errorf("%w: machine %q transport is %q, not ssh", ErrInvalidMachine, spec.ID, spec.Transport)
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, fmt.Errorf("%w: command is required", ErrInvalidMachine)
	}
	timeoutSecs := int(connectTimeout / time.Second)
	if timeoutSecs <= 0 {
		timeoutSecs = int(defaultSSHConnectTimeout / time.Second)
	}

	args := []string{
		"-o", "BatchMode=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", timeoutSecs),
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-T",
	}
	if spec.Port > 0 {
		args = append(args, "-p", strconv.Itoa(spec.Port))
	}
	target := spec.Host
	if spec.User != "" {
		target = spec.User + "@" + spec.Host
	}
	remoteCmd := buildRemoteShellCommand(spec.WorkspaceRoot, req)
	args = append(args, "--", target, remoteCmd)
	return args, nil
}

func resolveWorkDir(workspaceRoot, workDir string) string {
	ws := strings.TrimSpace(workspaceRoot)
	wd := strings.TrimSpace(workDir)
	if wd == "" || wd == "." {
		return ws
	}
	if filepath.IsAbs(wd) || ws == "" {
		return wd
	}
	return filepath.Join(ws, wd)
}

func buildRemoteShellCommand(workspaceRoot string, req ExecRequest) string {
	var parts []string
	if wd := resolveWorkDir(workspaceRoot, req.WorkDir); wd != "" {
		parts = append(parts, "cd "+shellQuote(wd))
	}

	var cmdParts []string
	if len(req.Env) > 0 {
		cmdParts = append(cmdParts, "env")
		for _, kv := range req.Env {
			cmdParts = append(cmdParts, shellQuote(kv))
		}
	}
	cmdParts = append(cmdParts, shellQuote(req.Command))
	for _, arg := range req.Args {
		cmdParts = append(cmdParts, shellQuote(arg))
	}
	parts = append(parts, strings.Join(cmdParts, " "))
	return strings.Join(parts, " && ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
