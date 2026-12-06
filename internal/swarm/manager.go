package swarm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultMaxConcurrency = 5
	defaultTimeoutSec     = 300
	maxTimeoutSec         = 1800
	maxOutputBytes        = 64 << 10
)

// AgentInfo summarizes a spawned subagent for MCP responses and the dashboard FleetView.
type AgentInfo struct {
	ID         string    `json:"agent_id"`
	GroupID    string    `json:"group_id,omitempty"`
	Name       string    `json:"name,omitempty"`
	Role       string    `json:"role"`
	Runner     string    `json:"runner"`
	Model      string    `json:"model,omitempty"`
	CWD          string    `json:"cwd"`
	WorktreePath string    `json:"worktree_path,omitempty"`
	ReadOnly     bool      `json:"read_only"`
	Status     string    `json:"status"` // queued, running, completed, failed, canceled
	PID        int       `json:"pid,omitempty"`
	ExitCode   *int      `json:"exit_code,omitempty"`
	Error      string    `json:"error,omitempty"`
	SessionDir string    `json:"session_dir,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	DurationS  float64   `json:"duration_sec"`
}

// MailMessage represents a Quintet v2 / swarm peer handoff message (e.g. Felix -> Vera).
type MailMessage struct {
	ID        string    `json:"id"`
	GroupID   string    `json:"group_id,omitempty"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Subject   string    `json:"subject,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// RoleSpec describes a discovered subagent role (from ~/.pi/agent/agents or built-in Quintet).
type RoleSpec struct {
	Name       string `json:"name"`
	Source     string `json:"source"`
	ReadOnly   bool   `json:"read_only"`
	PromptPath string `json:"prompt_path,omitempty"`
}

type agentRun struct {
	info   AgentInfo
	prompt string
	output bytes.Buffer
	stderr bytes.Buffer
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
}

// WorktreeCreator delegates V2 task-bound worktree creation to workflow's worktree_manage.
type WorktreeCreator func(ctx context.Context, repoPath, taskID, streamID string) (string, error)

// Manager orchestrates parallel Pi/CLI subagents, /swarm groups, and Quintet v2 peer mailboxes.
type Manager struct {
	root            string
	stateDir        string
	runnerOverride  string
	maxConcurrency  int
	sem             chan struct{}
	worktreeCreator WorktreeCreator
	hostMode        func() bool

	mu      sync.Mutex
	agents  map[string]*agentRun
	mailbox []MailMessage
	closed  bool
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (m *Manager) SetHostMode(fn func() bool) {
	m.mu.Lock()
	m.hostMode = fn
	m.mu.Unlock()
}

// SetWorktreeCreator wires V2 worktree_manage into swarm_manage when task_id is supplied.
func (m *Manager) SetWorktreeCreator(fn WorktreeCreator) {
	m.mu.Lock()
	m.worktreeCreator = fn
	m.mu.Unlock()
}

// New creates a swarm/subagent manager confined to workspaceRoot.
func New(workspaceRoot string) (*Manager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	stateDir := filepath.Join(abs, ".harness", "private", "swarm")
	return &Manager{
		root:           abs,
		stateDir:       stateDir,
		maxConcurrency: defaultMaxConcurrency,
		sem:            make(chan struct{}, defaultMaxConcurrency),
		agents:         make(map[string]*agentRun),
	}, nil
}

// Call dispatches swarm_manage tool actions.
func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "swarm_manage" {
		return nil, fmt.Errorf("unknown swarm tool %q", name)
	}
	action := strArg(args, "action", "fleet")
	switch action {
	case "roles":
		return map[string]any{"ok": true, "runner": m.detectRunner(), "roles": m.DiscoverRoles()}, nil
	case "fleet", "status":
		if id := strings.TrimSpace(strArg(args, "agent_id", "")); id != "" {
			return m.inspectAgent(id)
		}
		groupID := strings.TrimSpace(strArg(args, "group_id", ""))
		return map[string]any{
			"ok":      true,
			"runner":  m.detectRunner(),
			"agents":  m.Snapshot(groupID),
			"mailbox": m.ReadMailbox(groupID, "", 20),
		}, nil
	case "spawn":
		return m.spawnOne(ctx, args)
	case "swarm":
		return m.spawnSwarm(ctx, args)
	case "wait":
		return m.wait(ctx, args)
	case "steer", "resume":
		return m.steer(ctx, args)
	case "send_message":
		return m.sendMessage(args)
	case "read_mailbox":
		groupID := strings.TrimSpace(strArg(args, "group_id", ""))
		to := strings.TrimSpace(strArg(args, "to", ""))
		limit := intArg(args, "limit", 50, 1, 200)
		msgs := m.ReadMailbox(groupID, to, limit)
		return map[string]any{"ok": true, "messages": msgs, "count": len(msgs)}, nil
	case "stop":
		return m.stopTarget(strArg(args, "agent_id", ""), strArg(args, "group_id", ""))
	default:
		return nil, fmt.Errorf("unsupported swarm_manage action %q", action)
	}
}

// DiscoverRoles lists Quintet/Pi roles from workspace .harness/agents and ~/.pi/agent/agents.
func (m *Manager) DiscoverRoles() []RoleSpec {
	found := map[string]RoleSpec{
		"felix": {Name: "felix", Source: "builtin-quintet", ReadOnly: false},
		"vera":  {Name: "vera", Source: "builtin-quintet", ReadOnly: true},
		"nora":  {Name: "nora", Source: "builtin-quintet", ReadOnly: true},
		"iris":  {Name: "iris", Source: "builtin-quintet", ReadOnly: true},
	}
	dirs := []struct {
		dir    string
		source string
	}{
		{filepath.Join(userHome(), ".pi", "agent", "agents"), "pi-global"},
		{filepath.Join(m.root, ".harness", "agents"), "workspace"},
	}
	for _, d := range dirs {
		entries, err := os.ReadDir(d.dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			roleName := strings.ToLower(strings.TrimSuffix(e.Name(), ".md"))
			ro := roleName == "vera" || roleName == "nora" || roleName == "iris" || roleName == "reviewer" || roleName == "scout" || roleName == "explore"
			found[roleName] = RoleSpec{
				Name:       roleName,
				Source:     d.source,
				ReadOnly:   ro,
				PromptPath: filepath.Join(d.dir, e.Name()),
			}
		}
	}
	out := make([]RoleSpec, 0, len(found))
	for _, r := range found {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Snapshot returns sorted subagent statuses (optionally filtered by groupID).
func (m *Manager) Snapshot(groupID string) []AgentInfo {
	m.mu.Lock()
	runs := make([]*agentRun, 0, len(m.agents))
	for _, r := range m.agents {
		runs = append(runs, r)
	}
	m.mu.Unlock()

	out := make([]AgentInfo, 0, len(runs))
	for _, r := range runs {
		info := r.snapshot()
		if groupID != "" && info.GroupID != groupID {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

// OutputOf returns the captured output and metadata for a subagent (used by dashboard & inspect).
func (m *Manager) OutputOf(agentID string) (string, string, AgentInfo, error) {
	r, err := m.get(agentID)
	if err != nil {
		return "", "", AgentInfo{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.output.String(), r.stderr.String(), r.snapshotLocked(), nil
}

// ReadMailbox returns recent peer messages filtered by groupID and/or recipient.
func (m *Manager) ReadMailbox(groupID, to string, limit int) []MailMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MailMessage, 0, len(m.mailbox))
	for _, msg := range m.mailbox {
		if groupID != "" && msg.GroupID != groupID {
			continue
		}
		if to != "" && !strings.EqualFold(msg.To, to) && msg.To != "*" {
			continue
		}
		out = append(out, msg)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Stop cancels all active subagents (called by emergency stop).
func (m *Manager) Stop() {
	m.mu.Lock()
	runs := make([]*agentRun, 0, len(m.agents))
	for _, r := range m.agents {
		runs = append(runs, r)
	}
	m.mu.Unlock()
	for _, r := range runs {
		r.stop()
	}
}

// Close cancels all active subagents and prevents new spawns.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.Stop()
	return nil
}

func (m *Manager) detectRunner() string {
	if m.runnerOverride != "" {
		return m.runnerOverride
	}
	for _, cand := range []string{"pi", filepath.Join(userHome(), ".local", "bin", "pi"), "claude", "codex"} {
		if path, err := exec.LookPath(cand); err == nil {
			return path
		}
	}
	return ""
}

func (m *Manager) inspectAgent(id string) (any, error) {
	out, errOut, info, err := m.OutputOf(id)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":     true,
		"agent":  info,
		"output": out,
		"stderr": errOut,
	}, nil
}

func (m *Manager) spawnOne(ctx context.Context, args map[string]any) (any, error) {
	r, err := m.launchAgent(args, "")
	if err != nil {
		return nil, err
	}
	if boolArg(args, "wait", false) {
		waitSec := intArg(args, "wait_sec", 120, 1, maxTimeoutSec)
		waitCtx, cancel := context.WithTimeout(ctx, time.Duration(waitSec)*time.Second)
		defer cancel()
		select {
		case <-r.done:
		case <-waitCtx.Done():
		}
		out, errOut, info, _ := m.OutputOf(r.info.ID)
		return map[string]any{"ok": info.Status == "completed", "agent": info, "output": out, "stderr": errOut}, nil
	}
	return map[string]any{"ok": true, "agent": r.snapshot()}, nil
}

func (m *Manager) spawnSwarm(ctx context.Context, args map[string]any) (any, error) {
	rawAgents, ok := args["agents"].([]any)
	if !ok || len(rawAgents) == 0 {
		if rawStr, ok := args["agents_json"].(string); ok && strings.TrimSpace(rawStr) != "" {
			if err := json.Unmarshal([]byte(rawStr), &rawAgents); err != nil {
				return nil, fmt.Errorf("invalid agents_json: %w", err)
			}
		}
	}
	if len(rawAgents) == 0 {
		return nil, errors.New("agents array is required for swarm")
	}
	if len(rawAgents) > 16 {
		return nil, errors.New("swarm supports at most 16 agents per call")
	}
	groupID := strings.TrimSpace(strArg(args, "group_id", ""))
	if groupID == "" {
		groupID = newID("swm")
	}
	defaultIsolate := boolArg(args, "isolate_worktree", false)
	defaultTaskID := strings.TrimSpace(strArg(args, "task_id", ""))
	launched := make([]*agentRun, 0, len(rawAgents))
	for _, item := range rawAgents {
		spec, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("each swarm agent entry must be an object")
		}
		if defaultIsolate {
			if _, has := spec["isolate_worktree"]; !has {
				spec["isolate_worktree"] = true
			}
		}
		if defaultTaskID != "" {
			if _, has := spec["task_id"]; !has {
				spec["task_id"] = defaultTaskID
			}
		}
		r, err := m.launchAgent(spec, groupID)
		if err != nil {
			return nil, err
		}
		launched = append(launched, r)
	}
	if boolArg(args, "wait", false) {
		waitSec := intArg(args, "wait_sec", 180, 1, maxTimeoutSec)
		return m.waitForRuns(ctx, launched, groupID, time.Duration(waitSec)*time.Second)
	}
	infos := make([]AgentInfo, 0, len(launched))
	for _, r := range launched {
		infos = append(infos, r.snapshot())
	}
	return map[string]any{"ok": true, "group_id": groupID, "agents": infos, "count": len(infos)}, nil
}

func (m *Manager) launchAgent(args map[string]any, defaultGroup string) (*agentRun, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("swarm manager is closed")
	}
	m.mu.Unlock()

	prompt := strings.TrimSpace(strArg(args, "prompt", ""))
	if prompt == "" {
		return nil, errors.New("prompt is required")
	}
	role := strings.ToLower(strings.TrimSpace(strArg(args, "role", "felix")))
	name := strings.TrimSpace(strArg(args, "name", role))
	groupID := strings.TrimSpace(strArg(args, "group_id", defaultGroup))
	model := strings.TrimSpace(strArg(args, "model", ""))
	cwdRel := strings.TrimSpace(strArg(args, "cwd", "."))
	cwdAbs, cwdClean, err := m.resolveCWD(cwdRel)
	if err != nil {
		return nil, err
	}
	timeoutSec := intArg(args, "timeout_sec", defaultTimeoutSec, 5, maxTimeoutSec)

	runner := m.detectRunner()
	if runner == "" {
		return nil, errors.New("no supported subagent CLI runner found (expected pi, claude, or codex in PATH)")
	}

	var roleSpec RoleSpec
	for _, rs := range m.DiscoverRoles() {
		if rs.Name == role {
			roleSpec = rs
			break
		}
	}
	readOnly := roleSpec.ReadOnly
	if v, ok := args["read_only"].(bool); ok {
		readOnly = v
	}

	id := newID("agt")
	worktreeRel := ""
	if boolArg(args, "isolate_worktree", false) {
		taskID := strings.TrimSpace(strArg(args, "task_id", ""))
		streamID := strings.TrimSpace(strArg(args, "stream_id", name))
		if streamID == "" {
			streamID = id
		}
		m.mu.Lock()
		creator := m.worktreeCreator
		m.mu.Unlock()
		if taskID != "" && creator != nil {
			wtRel, err := creator(context.Background(), cwdClean, taskID, streamID)
			if err != nil {
				return nil, fmt.Errorf("isolate_worktree (v2): %w", err)
			}
			wtAbs, wtClean, err := m.resolveCWD(wtRel)
			if err != nil {
				return nil, fmt.Errorf("isolate_worktree (v2): %w", err)
			}
			cwdAbs, cwdClean, worktreeRel = wtAbs, wtClean, wtClean
		} else {
			wtAbs, wtRel, err := m.createIsolatedWorktree(cwdAbs, groupID, id, name)
			if err != nil {
				return nil, fmt.Errorf("isolate_worktree: %w", err)
			}
			cwdAbs, cwdClean, worktreeRel = wtAbs, wtRel, wtRel
		}
	}
	sessionDir := filepath.Join(m.stateDir, id)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	run := &agentRun{
		info: AgentInfo{
			ID:           id,
			GroupID:      groupID,
			Name:         name,
			Role:         role,
			Runner:       filepath.Base(runner),
			Model:        model,
			CWD:          cwdClean,
			WorktreePath: worktreeRel,
			ReadOnly:     readOnly,
			Status:       "queued",
			SessionDir:   sessionDir,
			StartedAt:    time.Now().UTC(),
		},
		prompt: prompt,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	m.mu.Lock()
	m.agents[id] = run
	m.mu.Unlock()

	go m.executeRun(runCtx, run, runner, cwdAbs, roleSpec, false)
	return run, nil
}

func (m *Manager) steer(ctx context.Context, args map[string]any) (any, error) {
	id := strings.TrimSpace(strArg(args, "agent_id", ""))
	prompt := strings.TrimSpace(strArg(args, "prompt", ""))
	if id == "" || prompt == "" {
		return nil, errors.New("agent_id and prompt are required for steer/resume")
	}
	prev, err := m.get(id)
	if err != nil {
		return nil, err
	}
	prevInfo := prev.snapshot()
	if prevInfo.Status == "running" || prevInfo.Status == "queued" {
		prev.stop()
		<-prev.done
	}
	cwdAbs, _, err := m.resolveCWD(prevInfo.CWD)
	if err != nil {
		return nil, err
	}
	runner := m.detectRunner()
	if runner == "" {
		return nil, errors.New("no supported subagent CLI runner found")
	}
	var roleSpec RoleSpec
	for _, rs := range m.DiscoverRoles() {
		if rs.Name == prevInfo.Role {
			roleSpec = rs
			break
		}
	}
	timeoutSec := intArg(args, "timeout_sec", defaultTimeoutSec, 5, maxTimeoutSec)
	runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	next := &agentRun{
		info: AgentInfo{
			ID:         newID("agt"),
			GroupID:    prevInfo.GroupID,
			Name:       prevInfo.Name,
			Role:       prevInfo.Role,
			Runner:     filepath.Base(runner),
			Model:      prevInfo.Model,
			CWD:        prevInfo.CWD,
			ReadOnly:   prevInfo.ReadOnly,
			Status:     "queued",
			SessionDir: prevInfo.SessionDir,
			StartedAt:  time.Now().UTC(),
		},
		prompt: prompt,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	m.mu.Lock()
	m.agents[next.info.ID] = next
	m.mu.Unlock()

	go m.executeRun(runCtx, next, runner, cwdAbs, roleSpec, true)
	if boolArg(args, "wait", false) {
		waitSec := intArg(args, "wait_sec", 120, 1, maxTimeoutSec)
		waitCtx, wCancel := context.WithTimeout(ctx, time.Duration(waitSec)*time.Second)
		defer wCancel()
		select {
		case <-next.done:
		case <-waitCtx.Done():
		}
		out, errOut, info, _ := m.OutputOf(next.info.ID)
		return map[string]any{"ok": info.Status == "completed", "agent": info, "output": out, "stderr": errOut}, nil
	}
	return map[string]any{"ok": true, "agent": next.snapshot(), "resumed_from": id}, nil
}

func (m *Manager) executeRun(ctx context.Context, run *agentRun, runner, cwdAbs string, roleSpec RoleSpec, continueSession bool) {
	defer close(run.done)
	defer run.cancel()

	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		run.finish("canceled", -1, ctx.Err().Error())
		return
	}

	cmd := buildRunnerCommand(ctx, runner, run, roleSpec, continueSession)
	cmd.Dir = cwdAbs
	cmd.Env = append(os.Environ(), "QUINTET_ROLE="+run.info.Role, "QUINTET_AGENT_ID="+run.info.ID)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return os.ErrProcessDone
	}

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &boundedWriter{buf: &outBuf, max: maxOutputBytes}
	cmd.Stderr = &boundedWriter{buf: &errBuf, max: maxOutputBytes}

	if err := cmd.Start(); err != nil {
		run.finish("failed", -1, err.Error())
		return
	}
	run.mu.Lock()
	run.info.Status = "running"
	run.info.PID = cmd.Process.Pid
	run.mu.Unlock()

	err := cmd.Wait()
	run.mu.Lock()
	run.output.Write(outBuf.Bytes())
	run.stderr.Write(errBuf.Bytes())
	run.mu.Unlock()

	if errors.Is(ctx.Err(), context.Canceled) {
		run.finish("canceled", 130, "canceled")
		return
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		run.finish("failed", 124, "timed out")
		return
	}
	if err != nil {
		code := 1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
		run.finish("failed", code, err.Error())
		return
	}
	run.finish("completed", 0, "")
}

func buildRunnerCommand(ctx context.Context, runner string, run *agentRun, roleSpec RoleSpec, continueSession bool) *exec.Cmd {
	base := filepath.Base(runner)
	switch base {
	case "pi":
		args := []string{"-p", "--session-dir", run.info.SessionDir}
		if continueSession {
			args = append(args, "-c")
		}
		if run.info.Model != "" {
			args = append(args, "--model", run.info.Model)
		}
		if roleSpec.PromptPath != "" {
			args = append(args, "--append-system-prompt", roleSpec.PromptPath)
		}
		if run.info.ReadOnly {
			args = append(args, "--tools", "read,grep,find,ls")
		}
		args = append(args, "--", run.prompt)
		return exec.CommandContext(ctx, runner, args...)
	case "claude":
		args := []string{"-p", run.prompt}
		if run.info.Model != "" {
			args = append(args, "--model", run.info.Model)
		}
		return exec.CommandContext(ctx, runner, args...)
	case "codex":
		args := []string{"exec", run.prompt}
		return exec.CommandContext(ctx, runner, args...)
	default:
		// Custom test or operator runner receives prompt via argv[1].
		return exec.CommandContext(ctx, runner, run.prompt)
	}
}

func (m *Manager) wait(ctx context.Context, args map[string]any) (any, error) {
	agentID := strings.TrimSpace(strArg(args, "agent_id", ""))
	groupID := strings.TrimSpace(strArg(args, "group_id", ""))
	waitSec := intArg(args, "wait_sec", 120, 1, maxTimeoutSec)

	var targets []*agentRun
	if agentID != "" {
		r, err := m.get(agentID)
		if err != nil {
			return nil, err
		}
		targets = []*agentRun{r}
	} else if groupID != "" {
		m.mu.Lock()
		for _, r := range m.agents {
			if r.info.GroupID == groupID {
				targets = append(targets, r)
			}
		}
		m.mu.Unlock()
		if len(targets) == 0 {
			return nil, fmt.Errorf("no agents found for group %q", groupID)
		}
	} else {
		return nil, errors.New("agent_id or group_id is required for wait")
	}
	return m.waitForRuns(ctx, targets, groupID, time.Duration(waitSec)*time.Second)
}

func (m *Manager) waitForRuns(ctx context.Context, runs []*agentRun, groupID string, timeout time.Duration) (any, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, r := range runs {
		select {
		case <-r.done:
		case <-waitCtx.Done():
		}
	}
	results := make([]map[string]any, 0, len(runs))
	allOK := true
	for _, r := range runs {
		out, errOut, info, _ := m.OutputOf(r.info.ID)
		if info.Status != "completed" {
			allOK = false
		}
		results = append(results, map[string]any{
			"agent":  info,
			"output": out,
			"stderr": errOut,
		})
	}
	return map[string]any{"ok": allOK, "group_id": groupID, "results": results, "count": len(results)}, nil
}

func (m *Manager) sendMessage(args map[string]any) (any, error) {
	from := strings.TrimSpace(strArg(args, "from", "coordinator"))
	to := strings.TrimSpace(strArg(args, "to", ""))
	body := strings.TrimSpace(strArg(args, "body", ""))
	if to == "" || body == "" {
		return nil, errors.New("to and body are required for send_message")
	}
	msg := MailMessage{
		ID:        newID("msg"),
		GroupID:   strings.TrimSpace(strArg(args, "group_id", "")),
		From:      from,
		To:        to,
		Subject:   strings.TrimSpace(strArg(args, "subject", "")),
		Body:      body,
		CreatedAt: time.Now().UTC(),
	}
	m.mu.Lock()
	m.mailbox = append(m.mailbox, msg)
	if len(m.mailbox) > 500 {
		m.mailbox = m.mailbox[len(m.mailbox)-500:]
	}
	m.mu.Unlock()
	return map[string]any{"ok": true, "message": msg}, nil
}

func (m *Manager) stopTarget(agentID, groupID string) (any, error) {
	agentID = strings.TrimSpace(agentID)
	groupID = strings.TrimSpace(groupID)
	stopped := 0
	m.mu.Lock()
	var targets []*agentRun
	for _, r := range m.agents {
		if (agentID != "" && r.info.ID == agentID) || (groupID != "" && r.info.GroupID == groupID) || (agentID == "" && groupID == "") {
			targets = append(targets, r)
		}
	}
	m.mu.Unlock()
	for _, r := range targets {
		r.stop()
		stopped++
	}
	return map[string]any{"ok": true, "stopped": stopped}, nil
}

func (m *Manager) createIsolatedWorktree(cwdAbs, groupID, agentID, name string) (string, string, error) {
	topCmd := exec.Command("git", "-C", cwdAbs, "rev-parse", "--show-toplevel")
	topOut, err := topCmd.Output()
	if err != nil {
		return "", "", errors.New("cwd is not inside a git repository")
	}
	repoTop := strings.TrimSpace(string(topOut))
	if resolved, err := filepath.EvalSymlinks(repoTop); err == nil {
		repoTop = resolved
	}
	relTop, err := filepath.Rel(m.root, repoTop)
	if err != nil || relTop == ".." || strings.HasPrefix(relTop, ".."+string(filepath.Separator)) {
		return "", "", errors.New("git repository escapes workspace root")
	}
	bucket := sanitizeSegment(groupID)
	if bucket == "" {
		bucket = "single"
	}
	leaf := sanitizeSegment(name)
	if leaf == "" {
		leaf = agentID
	} else {
		leaf = leaf + "-" + strings.TrimPrefix(agentID, "agt_")[:4]
	}
	wtAbs := filepath.Join(repoTop, ".wt", "swarm", bucket, leaf)
	if err := os.MkdirAll(filepath.Dir(wtAbs), 0o755); err != nil {
		return "", "", err
	}
	addCmd := exec.Command("git", "-C", repoTop, "worktree", "add", "--detach", wtAbs, "HEAD")
	if out, err := addCmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(string(out)))
	}
	wtRel, err := filepath.Rel(m.root, wtAbs)
	if err != nil {
		wtRel = wtAbs
	}
	return wtAbs, wtRel, nil
}

func sanitizeSegment(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

func (m *Manager) get(id string) (*agentRun, error) {
	m.mu.Lock()
	r, ok := m.agents[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", id)
	}
	return r, nil
}

func (m *Manager) resolveCWD(raw string) (string, string, error) {
	if strings.TrimSpace(raw) == "" {
		raw = "."
	}
	m.mu.Lock()
	isHost := m.hostMode != nil && m.hostMode()
	m.mu.Unlock()
	if isHost {
		p := raw
		if p == "~" || strings.HasPrefix(p, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if p == "~" {
					p = home
				} else {
					p = filepath.Join(home, p[2:])
				}
			}
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(m.root, p)
		}
		p = filepath.Clean(p)
		harnessDir := filepath.Join(m.root, ".harness")
		if p == harnessDir || strings.HasPrefix(p, harnessDir+string(filepath.Separator)) {
			return "", "", errors.New("cwd cannot enter .harness")
		}
		info, err := os.Stat(p)
		if err != nil || !info.IsDir() {
			return "", "", fmt.Errorf("invalid cwd %q", raw)
		}
		return p, p, nil
	}
	if filepath.IsAbs(raw) {
		return "", "", errors.New("cwd must be relative to workspace")
	}
	cleaned := filepath.Clean(raw)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", errors.New("cwd escapes workspace")
	}
	for _, part := range strings.Split(cleaned, string(filepath.Separator)) {
		if part == ".harness" {
			return "", "", errors.New("cwd cannot enter .harness")
		}
	}
	full := filepath.Join(m.root, cleaned)
	info, err := os.Stat(full)
	if err != nil || !info.IsDir() {
		return "", "", fmt.Errorf("invalid cwd %q", raw)
	}
	return full, cleaned, nil
}

func (r *agentRun) stop() {
	if r.cancel != nil {
		r.cancel()
	}
}

func (r *agentRun) finish(status string, code int, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info.Status = status
	r.info.ExitCode = &code
	r.info.Error = errMsg
	r.info.FinishedAt = time.Now().UTC()
	r.info.DurationS = r.info.FinishedAt.Sub(r.info.StartedAt).Seconds()
}

func (r *agentRun) snapshot() AgentInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked()
}

func (r *agentRun) snapshotLocked() AgentInfo {
	cp := r.info
	if cp.FinishedAt.IsZero() {
		cp.DurationS = time.Since(cp.StartedAt).Seconds()
	}
	return cp
}

type boundedWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	rem := w.max - w.buf.Len()
	if rem > 0 {
		n := min(len(p), rem)
		_, _ = w.buf.Write(p[:n])
	}
	return len(p), nil
}

func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

func newID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func strArg(args map[string]any, key, def string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return def
}

func boolArg(args map[string]any, key string, def bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return def
}

func intArg(args map[string]any, key string, def, lo, hi int) int {
	v := def
	switch n := args[key].(type) {
	case int:
		v = n
	case int64:
		v = int(n)
	case float64:
		v = int(n)
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
