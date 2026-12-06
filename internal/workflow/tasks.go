package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (m *Manager) projects(ctx context.Context, args record) (any, error) {
	id := str(args, "project_id")
	switch act := action(args, "list"); act {
	case "list":
		items := []*project{}
		for _, p := range m.state.Projects {
			items = append(items, p)
		}
		slices.SortFunc(items, func(a, b *project) int { return strings.Compare(a.ID, b.ID) })
		return record{"ok": true, "projects": items, "count": len(items)}, nil
	case "get":
		if p := m.state.Projects[id]; p != nil {
			return record{"ok": true, "project": p}, nil
		}
		return nil, errors.New("unknown project")
	case "delete":
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("project_id required for delete")
		}
		if m.state.Projects[id] == nil {
			return nil, errors.New("unknown project")
		}
		next := m.state
		next.Projects = maps.Clone(next.Projects)
		delete(next.Projects, id)
		body, err := m.encodeState(next, false)
		if err != nil {
			return nil, err
		}
		if err := m.writeState(body); err != nil {
			return nil, err
		}
		m.state = next
		return record{"ok": true, "project_id": id}, nil
	case "refresh":
		return m.refreshProject(ctx, id)
	case "upsert":
		if args["repo_url"] != nil {
			return m.importProject(ctx, args)
		}
		name := strings.TrimSpace(str(args, "name"))
		if name == "" {
			return nil, errors.New("project name required")
		}
		root, err := m.userDir(str(args, "root_path"), false)
		if err != nil {
			return nil, err
		}
		id, err := m.projectID(id, root)
		if err != nil {
			return nil, err
		}
		p := &project{ID: id, Name: name, Root: root, Description: str(args, "description")}
		if previous := m.state.Projects[id]; previous != nil {
			p.RepoURL = previous.RepoURL
		}
		return m.saveProject(p)
	default:
		return nil, fmt.Errorf("unsupported project action %q", act)
	}
}

func (m *Manager) projectID(id, root string) (string, error) {
	if id == "" {
		for _, p := range m.state.Projects {
			if p.Root == root {
				id = p.ID
				break
			}
		}
		if id == "" {
			id = uid()
		}
	}
	if !validID(id) {
		return "", errors.New("invalid project_id")
	}
	if p := m.state.Projects[id]; p != nil && p.Root != root {
		return "", errors.New("project root binding is immutable")
	}
	for _, task := range m.state.Tasks {
		if task.ProjectID == id && task.Root != root {
			return "", errors.New("project root binding is immutable for existing tasks")
		}
	}
	if m.state.Projects[id] == nil && len(m.state.Projects) >= maxTasks {
		return "", errors.New("project limit reached")
	}
	for _, p := range m.state.Projects {
		if p.ID != id && p.Root == root {
			return "", errors.New("project root is already registered")
		}
	}
	return id, nil
}

func (m *Manager) saveProject(p *project) (record, error) {
	m.state.Projects[p.ID] = p
	if err := m.persist(); err != nil {
		return nil, err
	}
	return record{"ok": true, "project": p}, nil
}

func (m *Manager) projectRoot(id string) (string, error) {
	if id == "" {
		return ".", nil
	}
	if p := m.state.Projects[id]; p != nil {
		return m.userDir(p.Root, false)
	}
	return "", errors.New("unknown project")
}

// ValidateTaskState checks task metadata before a batch executes any calls.
func ValidateTaskState(action string, args map[string]any) error {
	switch action {
	case "create", "update", "checkpoint":
		_, err := stateArg(args)
		return err
	default:
		return nil
	}
}

func stateArg(args record) (record, error) {
	field := "state_json"
	packed := str(args, field)
	if len(packed) > maxText || strings.ContainsRune(packed, 0) {
		return nil, errors.New("invalid or oversized argument state_json")
	}
	body := []byte(packed)
	if native, present := args["state"]; present {
		if _, legacy := args[field]; legacy {
			return nil, errors.New("supply only one of state and state_json")
		}
		field = "state"
		var err error
		body, err = json.Marshal(native)
		if err != nil || len(body) > maxText {
			return nil, errors.New("state must be bounded JSON")
		}
	}
	if len(body) == 0 {
		return nil, nil
	}
	var obj record
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s must be a JSON object", field)
	}
	return obj, nil
}

func validTaskStatus(s string) bool {
	return slices.Contains([]string{"pending", "active", "in_progress", "blocked", "done", "cancelled"}, s)
}

func (m *Manager) tasks(ctx context.Context, args record) (any, error) {
	act := action(args, "list")
	tid, pid := str(args, "task_id"), str(args, "project_id")
	status := str(args, "status")
	if act == "poll" {
		return m.poll(args)
	}
	if act == "cancel" || act == "complete_handoff" || act == "session" {
		return m.sessionAction(ctx, act, args)
	}
	if act == "list" {
		items := []*task{}
		for _, t := range m.state.Tasks {
			if (pid == "" || t.ProjectID == pid) && (status == "" || t.Status == status) {
				items = append(items, t)
			}
		}
		slices.SortFunc(items, func(a, b *task) int { return strings.Compare(a.ID, b.ID) })
		return record{"ok": true, "tasks": items, "count": len(items)}, nil
	}
	if act == "create" {
		root, err := m.projectRoot(pid)
		if err != nil {
			return nil, err
		}
		if raw := str(args, "root_path"); raw != "" {
			root, err = m.userDir(raw, false)
			if err != nil {
				return nil, err
			}
			if pid != "" && root != m.state.Projects[pid].Root {
				return nil, errors.New("task root must match its project")
			}
		}
		if tid == "" {
			tid = uid()
		}
		if !validID(tid) {
			return nil, errors.New("invalid task_id")
		}
		if m.state.Tasks[tid] != nil {
			return nil, errors.New("task ID already exists")
		}
		if len(m.state.Tasks) >= maxTasks {
			return nil, errors.New("task limit reached")
		}
		title := strings.TrimSpace(str(args, "title"))
		if title == "" {
			return nil, errors.New("title required")
		}
		if status == "" {
			status = "pending"
		}
		if !validTaskStatus(status) {
			return nil, errors.New("invalid task status")
		}
		meta, err := stateArg(args)
		if err != nil {
			return nil, err
		}
		t := &task{ID: tid, SessionID: uid(), ProjectID: pid, Root: root, Title: title, Status: status, Goal: str(args, "goal"), Metadata: meta, Streams: map[string]*stream{}}
		m.state.Tasks[tid] = t
		if err := m.persist(); err != nil {
			return nil, err
		}
		return record{"ok": true, "task": t}, nil
	}
	t := m.state.Tasks[tid]
	if t == nil {
		return nil, errors.New("unknown task")
	}
	switch act {
	case "get":
		return record{"ok": true, "task": t, "checkpoints": t.Checkpoints}, nil
	case "list_checkpoints":
		return record{"ok": true, "checkpoints": t.Checkpoints, "count": len(t.Checkpoints)}, nil
	case "schedule", "handoff":
		return m.schedule(ctx, t, act, args)
	case "update":
		for _, key := range []string{"root_path", "project_id", "git_ref", "worktree_path", "write_globs", "session_id"} {
			if args[key] != nil {
				return nil, fmt.Errorf("task binding %s is immutable", key)
			}
		}
		meta, err := stateArg(args)
		if err != nil {
			return nil, err
		}
		if status != "" {
			if !validTaskStatus(status) {
				return nil, errors.New("invalid task status")
			}
			if (t.Status == "done" || t.Status == "cancelled") && t.Status != status {
				return nil, errors.New("task is closed")
			}
			if status == "done" || status == "cancelled" {
				for _, s := range m.state.Sessions {
					if s.TaskID == t.ID && sessionOpen(s.Status) {
						return nil, errors.New("task has open worker sessions")
					}
				}
				for _, s := range t.Streams {
					if m.checking[s.Worktree] {
						return nil, errors.New("task has an active verification")
					}
				}
			}
			t.Status = status
		}
		if title := strings.TrimSpace(str(args, "title")); title != "" {
			t.Title = title
		}
		if args["goal"] != nil {
			t.Goal = str(args, "goal")
		}
		if meta != nil {
			t.Metadata = meta
		}
		if err := m.persist(); err != nil {
			return nil, err
		}
		return record{"ok": true, "task": t}, nil
	case "checkpoint":
		if len(t.Checkpoints) >= 256 {
			return nil, errors.New("checkpoint limit reached")
		}
		label := strings.TrimSpace(str(args, "label"))
		if label == "" {
			return nil, errors.New("checkpoint label required")
		}
		meta, err := stateArg(args)
		if err != nil {
			return nil, err
		}
		ref := str(args, "git_ref")
		if ref != "" {
			branch, _, err := refParts(ref)
			if err != nil {
				return nil, err
			}
			repo, err := m.repo(ctx, t.Root)
			if err != nil {
				return nil, err
			}
			if _, err = checkBase(ctx, repo, ref); err != nil {
				return nil, fmt.Errorf("checkpoint %s: %w", branch, err)
			}
		}
		ck := record{"checkpoint_id": uid(), "task_id": t.ID, "label": label, "git_ref": ref, "state": meta, "created_at": now()}
		t.Checkpoints = append(t.Checkpoints, ck)
		if err := m.persist(); err != nil {
			return nil, err
		}
		return record{"ok": true, "checkpoint": ck}, nil
	default:
		return nil, fmt.Errorf("unsupported task action %q", act)
	}
}

type session struct {
	ID          string            `json:"session_id"`
	ParentID    string            `json:"parent_session_id"`
	TaskID      string            `json:"task_id"`
	StreamID    string            `json:"stream_id"`
	Root        string            `json:"root_path"`
	Worktree    string            `json:"worktree_path"`
	InitialRef  string            `json:"expected_ref"`
	BaseRef     string            `json:"base_ref"`
	Writes      []string          `json:"write_globs"`
	Depends     map[string]string `json:"verified_against,omitempty"`
	Command     string            `json:"command,omitempty"`
	Handoff     string            `json:"handoff,omitempty"`
	Timeout     int               `json:"timeout_sec,omitempty"`
	Kind        string            `json:"kind"`
	Status      string            `json:"status"`
	Reason      string            `json:"reason,omitempty"`
	Result      any               `json:"result,omitempty"`
	ObservedRef string            `json:"observed_ref,omitempty"`
	Created     uint64            `json:"created_cursor"`
	Updated     uint64            `json:"updated_cursor"`
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func sessionOpen(status string) bool {
	switch status {
	case "queued", "running", "cancelling", "awaiting_handoff":
		return true
	}
	return false
}

func (m *Manager) transition(s *session, status, reason string) {
	m.state.Cursor++
	s.Status, s.Reason, s.Updated = status, reason, m.state.Cursor
	if s.Created == 0 {
		s.Created = s.Updated
	}
	m.state.Events = append(m.state.Events, event{Cursor: s.Updated, TaskID: s.TaskID, StreamID: s.StreamID, SessionID: s.ID, Status: status, Reason: reason, At: now()})
	if n := len(m.state.Events) - maxEvents; n > 0 {
		m.state.Events = slices.Clone(m.state.Events[n:])
	}
}

func (m *Manager) schedule(ctx context.Context, t *task, act string, args record) (any, error) {
	if t.Status == "done" || t.Status == "cancelled" {
		return nil, errors.New("task is closed")
	}
	if len(m.state.Sessions) >= maxEvents {
		return nil, errors.New("session limit reached")
	}
	stream := t.Streams[str(args, "stream_id")]
	if stream == nil {
		return nil, errors.New("unknown stream")
	}
	if _, err := orderStreams(t.Streams, true); err != nil {
		return nil, err
	}
	if m.pathBusy(stream.Worktree) {
		return nil, errors.New("worktree already has an open worker or verification")
	}
	pending := 0
	for _, other := range m.state.Sessions {
		if !sessionOpen(other.Status) {
			continue
		}
		pending++
		if other.Root == t.Root && overlapping(other.Writes, stream.Writes) {
			return nil, errors.New("write ownership overlaps an open worker")
		}
	}
	if pending >= maxPending {
		return nil, errors.New("open worker limit reached")
	}
	c, base, err := m.streamCheckout(ctx, t, stream)
	if err != nil {
		return nil, err
	}
	if expected := str(args, "expected_ref"); expected == "" || c.Ref != expected {
		return nil, fmt.Errorf("expected_ref must equal observed worktree ref %s", c.Ref)
	}
	if err := m.clean(ctx, c, false); err != nil {
		return nil, err
	}
	if err := linearOwnership(ctx, c, base, stream.Writes, false); err != nil {
		return nil, err
	}
	s := &session{ID: uid(), ParentID: t.SessionID, TaskID: t.ID, StreamID: stream.ID, Root: t.Root, Worktree: c.Path,
		InitialRef: c.Ref, BaseRef: stream.BaseRef, Writes: slices.Clone(stream.Writes)}
	status := "queued"
	if act == "handoff" {
		s.Kind, s.Handoff = "external_chat", strings.TrimSpace(str(args, "handoff"))
		if s.Handoff == "" {
			return nil, errors.New("explicit external chat handoff required")
		}
		s.Depends, err = m.dependencies(ctx, t, stream)
		if err != nil {
			return nil, err
		}
		status = "awaiting_handoff"
	} else {
		if m.runner == nil {
			return nil, errors.New("sandbox runner unavailable")
		}
		s.Kind, s.Command = "operator_command", strings.TrimSpace(str(args, "command"))
		if s.Command == "" {
			return nil, errors.New("explicit operator command required")
		}
		s.Timeout, err = integer(args, "timeout_sec", 120, 1, 900)
		if err != nil {
			return nil, err
		}
	}
	m.state.Sessions[s.ID] = s
	m.transition(s, status, "")
	if err := m.persist(); err != nil {
		return nil, err
	}
	m.dispatch()
	if m.failure != nil {
		return nil, m.failure
	}
	s = m.state.Sessions[s.ID]
	return record{"ok": true, "session": s, "cursor": s.Updated, "independent_verification": false}, nil
}

func (m *Manager) poll(args record) (any, error) {
	cursor, err := integer(args, "cursor", 0, 0, 1<<53-1)
	if err != nil {
		return nil, err
	}
	limit, err := integer(args, "limit", 50, 1, 200)
	if err != nil {
		return nil, err
	}
	sid, tid := str(args, "session_id"), str(args, "task_id")
	if uint64(cursor) > m.state.Cursor {
		return nil, errors.New("poll cursor is ahead of state")
	}
	if tid != "" && m.state.Tasks[tid] == nil {
		return nil, errors.New("unknown task")
	}
	if sid != "" && (m.state.Sessions[sid] == nil || (tid != "" && m.state.Sessions[sid].TaskID != tid)) {
		return nil, errors.New("unknown session for task")
	}
	start, _ := slices.BinarySearchFunc(m.state.Events, uint64(cursor)+1, func(e event, next uint64) int {
		switch {
		case e.Cursor < next:
			return -1
		case e.Cursor > next:
			return 1
		default:
			return 0
		}
	})
	next := uint64(cursor)
	rows := []event{}
	i := start
	for ; i < len(m.state.Events) && len(rows) < limit; i++ {
		e := m.state.Events[i]
		next = e.Cursor
		if (sid == "" || e.SessionID == sid) && (tid == "" || e.TaskID == tid) {
			rows = append(rows, e)
		}
	}
	out := record{"ok": true, "cursor": next, "latest_cursor": m.state.Cursor, "events": rows, "has_more": i < len(m.state.Events),
		"history_truncated": len(m.state.Events) > 0 && uint64(cursor)+1 < m.state.Events[0].Cursor}
	if sid != "" {
		out["session"] = m.state.Sessions[sid]
	}
	return out, nil
}

func (m *Manager) sessionAction(ctx context.Context, act string, args record) (any, error) {
	s := m.state.Sessions[str(args, "session_id")]
	if s == nil || (str(args, "task_id") != "" && str(args, "task_id") != s.TaskID) {
		return nil, errors.New("unknown session for task")
	}
	switch act {
	case "session":
		return record{"ok": true, "session": s, "independent_verification": false}, nil
	case "cancel":
		switch s.Status {
		case "running":
			m.transition(s, "cancelling", "cancel requested")
		case "queued", "awaiting_handoff":
			m.transition(s, "cancelled", "cancel requested")
		case "cancelling":
			return record{"ok": true, "session": s}, nil
		default:
			return nil, errors.New("session is already terminal")
		}
		if err := m.persistTerminal(); err != nil {
			return nil, err
		}
		if cancel := m.active[s.ID]; cancel != nil {
			cancel()
		}
	case "complete_handoff":
		if s.Status != "awaiting_handoff" {
			return nil, errors.New("session has no open external chat handoff")
		}
		result := str(args, "result")
		summary := strings.TrimSpace(str(args, "summary"))
		if summary == "" || len(summary) > maxReason || (result != "reported_complete" && result != "reported_failed") {
			return nil, errors.New("handoff requires a summary of 1–1024 bytes and reported_complete or reported_failed")
		}
		if result == "reported_complete" {
			c, err := m.validateSessionEnd(ctx, s, true)
			if err != nil {
				return nil, err
			}
			if str(args, "expected_ref") != c.Ref {
				return nil, fmt.Errorf("expected_ref must equal observed worktree ref %s", c.Ref)
			}
			s.ObservedRef = c.Ref
		}
		m.transition(s, result, summary)
		if err := m.persistTerminal(); err != nil {
			return nil, err
		}
	}
	m.dispatch()
	if m.failure != nil {
		return nil, m.failure
	}
	return record{"ok": true, "session": m.state.Sessions[s.ID], "independent_verification": false}, nil
}

func (m *Manager) dispatch() {
	if m.stopped || m.failure != nil || m.runner == nil {
		return
	}
	queued := []*session{}
	for _, s := range m.state.Sessions {
		if s.Status == "queued" {
			queued = append(queued, s)
		}
	}
	slices.SortFunc(queued, func(a, b *session) int {
		if a.Created < b.Created {
			return -1
		}
		if a.Created > b.Created {
			return 1
		}
		return 0
	})
	for _, queuedSession := range queued {
		s := m.state.Sessions[queuedSession.ID]
		if len(m.active)+len(m.checking) >= maxWorkers || m.ctx.Err() != nil {
			return
		}
		t := m.state.Tasks[s.TaskID]
		stream := t.Streams[s.StreamID]
		c, base, err := m.streamCheckout(m.ctx, t, stream)
		if err == nil && c.Ref != s.InitialRef {
			err = fmt.Errorf("stale queued ref: %s moved to %s", s.InitialRef, c.Ref)
		}
		if err == nil {
			err = m.clean(m.ctx, c, false)
		}
		if err == nil {
			err = linearOwnership(m.ctx, c, base, s.Writes, false)
		}
		if err != nil {
			m.transition(s, "blocked", boundedError(err))
			if m.persistTerminal() != nil {
				return
			}
			continue
		}
		bindings, err := m.dependencies(m.ctx, t, stream)
		if err != nil {
			continue
		}
		s.Depends = bindings
		m.transition(s, "running", "")
		if err := m.persist(); err != nil {
			if !errors.Is(err, errStateCapacity) {
				return
			}
			s = m.state.Sessions[s.ID]
			m.transition(s, "blocked", "state capacity prevents recording worker launch bindings")
			if m.persistTerminal() != nil {
				return
			}
			continue
		}
		ctx, cancel := context.WithTimeout(m.ctx, time.Duration(s.Timeout)*time.Second)
		m.active[s.ID] = cancel
		m.wg.Add(1)
		go m.run(ctx, s.ID, s.Worktree, s.Command)
	}
}

func (m *Manager) run(ctx context.Context, id, worktree, command string) {
	defer m.wg.Done()
	result, runErr := m.runner(ctx, worktree, command, false)
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state.Sessions[id]
	cancel := m.active[id]
	defer cancel()
	delete(m.active, id)
	s.Result = boundedResult(result)
	var c checkout
	if ctx.Err() == nil && runErr == nil {
		c, runErr = m.validateSessionEnd(ctx, s, false)
	}
	ctxErr := ctx.Err()
	switch {
	case s.Status == "cancelling" || errors.Is(ctxErr, context.Canceled):
		m.transition(s, "cancelled", "runner returned after cancellation")
	case errors.Is(ctxErr, context.DeadlineExceeded):
		m.transition(s, "timed_out", "command or checkout validation exceeded its timeout")
	case runErr != nil:
		m.transition(s, "failed", boundedError(runErr))
	default:
		s.ObservedRef = c.Ref
		m.transition(s, "succeeded", "command exited successfully and checkout bindings and visible writes passed")
	}
	if m.persistTerminal() == nil {
		m.dispatch()
	}
}

const (
	maxRunnerResult = 8192
	maxReason       = 1024
)

func boundedResult(result any) any {
	b, err := json.Marshal(result)
	if err != nil || len(b) > maxRunnerResult {
		return record{"omitted": true, "reason": "runner result exceeded the JSON limit or could not be encoded"}
	}
	return json.RawMessage(b)
}

func boundedError(err error) string {
	s := err.Error()
	if len(s) > maxReason {
		s = s[:maxReason]
	}
	return s
}

func (m *Manager) validateSessionEnd(ctx context.Context, s *session, advance bool) (checkout, error) {
	t := m.state.Tasks[s.TaskID]
	stream := t.Streams[s.StreamID]
	c, base, err := m.streamCheckout(ctx, t, stream)
	if err != nil {
		return checkout{}, err
	}
	depends, err := m.dependencies(ctx, t, stream)
	if err != nil || !maps.Equal(s.Depends, depends) {
		return checkout{}, fmt.Errorf("dependency bindings changed during session: %v", err)
	}
	if advance {
		_, old, _ := refParts(s.InitialRef)
		if err := ancestor(ctx, c.Path, old, c.Head); err != nil {
			return checkout{}, err
		}
		if err := m.clean(ctx, c, false); err != nil {
			return checkout{}, err
		}
		return c, linearOwnership(ctx, c, base, s.Writes, false)
	}
	if c.Ref != s.InitialRef {
		return checkout{}, errors.New("worker changed a read-only Git ref")
	}
	paths, err := m.worktreeChanges(ctx, c, false)
	if err != nil {
		return checkout{}, err
	}
	for _, path := range paths {
		if !matchesAny(path, s.Writes) {
			return checkout{}, fmt.Errorf("worker wrote an out-of-ownership path %q", path)
		}
	}
	return c, nil
}

func (m *Manager) taskRepo(t *task) string { return filepath.Join(m.root, t.Root) }
