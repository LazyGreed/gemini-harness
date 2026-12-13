package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

type taskService struct {
	m *Manager
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (ts taskService) handle(ctx context.Context, args map[string]any) (any, error) {
	act := actionArg(args, "list")
	tid := argutil.Str(args, "task_id", "")
	pid := argutil.Str(args, "project_id", "")
	status := argutil.Str(args, "status", "")
	if act == "poll" {
		return ts.poll(args)
	}
	if act == "cancel" || act == "complete_handoff" || act == "session" {
		return ts.sessionAction(ctx, act, args)
	}
	if act == "list" {
		items := []*Task{}
		for _, t := range ts.m.store.state.Tasks {
			if (pid == "" || t.ProjectID == pid) && (status == "" || t.Status == status) {
				items = append(items, t)
			}
		}
		slices.SortFunc(items, func(a, b *Task) int { return strings.Compare(a.ID, b.ID) })
		return TaskListReport{OK: true, Tasks: items, Count: len(items)}, nil
	}
	if act == "create" {
		return ts.createTask(tid, pid, status, args)
	}
	t := ts.m.store.state.Tasks[tid]
	if t == nil {
		return nil, errors.New("unknown task")
	}
	switch act {
	case "get":
		return TaskGetResult{OK: true, Task: t, Checkpoints: t.Checkpoints}, nil
	case "list_checkpoints":
		return CheckpointListReport{OK: true, Checkpoints: t.Checkpoints, Count: len(t.Checkpoints)}, nil
	case "schedule", "handoff":
		return ts.schedule(ctx, t, act, args)
	case "update":
		return ts.updateTask(t, status, args)
	case "checkpoint":
		return ts.addCheckpoint(ctx, t, args)
	default:
		return nil, fmt.Errorf("unsupported task action %q", act)
	}
}

func (ts taskService) createTask(tid, pid, status string, args map[string]any) (TaskResult, error) {
	root, err := (projectService{m: ts.m}).rootFor(pid)
	if err != nil {
		return TaskResult{}, err
	}
	if raw := argutil.Str(args, "root_path", ""); raw != "" {
		root, err = ts.m.store.userDir(raw, false)
		if err != nil {
			return TaskResult{}, err
		}
		if pid != "" && root != ts.m.store.state.Projects[pid].Root {
			return TaskResult{}, errors.New("task root must match its project")
		}
	}
	if tid == "" {
		tid = uid()
	}
	if !ValidID(tid) {
		return TaskResult{}, errors.New("invalid task_id")
	}
	if ts.m.store.state.Tasks[tid] != nil {
		return TaskResult{}, errors.New("task ID already exists")
	}
	if len(ts.m.store.state.Tasks) >= MaxTasks {
		return TaskResult{}, errors.New("task limit reached")
	}
	title := strings.TrimSpace(argutil.Str(args, "title", ""))
	if title == "" {
		return TaskResult{}, errors.New("title required")
	}
	if status == "" {
		status = string(TaskPending)
	}
	if !TaskStatus(status).Valid() {
		return TaskResult{}, errors.New("invalid task status")
	}
	meta, err := stateArg(args)
	if err != nil {
		return TaskResult{}, err
	}
	t := &Task{
		ID:        tid,
		SessionID: uid(),
		ProjectID: pid,
		Root:      root,
		Title:     title,
		Status:    status,
		Goal:      argutil.Str(args, "goal", ""),
		Metadata:  meta,
		Streams:   map[string]*Stream{},
	}
	ts.m.store.state.Tasks[tid] = t
	if err := ts.m.persist(); err != nil {
		return TaskResult{}, err
	}
	return TaskResult{OK: true, Task: t}, nil
}

func (ts taskService) updateTask(t *Task, status string, args map[string]any) (TaskResult, error) {
	for _, key := range []string{"root_path", "project_id", "git_ref", "worktree_path", "write_globs", "session_id"} {
		if args[key] != nil {
			return TaskResult{}, fmt.Errorf("task binding %s is immutable", key)
		}
	}
	meta, err := stateArg(args)
	if err != nil {
		return TaskResult{}, err
	}
	if status != "" {
		if !TaskStatus(status).Valid() {
			return TaskResult{}, errors.New("invalid task status")
		}
		if TaskStatus(t.Status).IsClosed() && t.Status != status {
			return TaskResult{}, errors.New("task is closed")
		}
		if TaskStatus(status).IsClosed() {
			for _, s := range ts.m.store.state.Sessions {
				if s.TaskID == t.ID && SessionStatus(s.Status).IsOpen() {
					return TaskResult{}, errors.New("task has open worker sessions")
				}
			}
			for _, s := range t.Streams {
				if ts.m.checking[s.Worktree] {
					return TaskResult{}, errors.New("task has an active verification")
				}
			}
		}
		t.Status = status
	}
	if title := strings.TrimSpace(argutil.Str(args, "title", "")); title != "" {
		t.Title = title
	}
	if args["goal"] != nil {
		t.Goal = argutil.Str(args, "goal", "")
	}
	if meta != nil {
		t.Metadata = meta
	}
	if err := ts.m.persist(); err != nil {
		return TaskResult{}, err
	}
	return TaskResult{OK: true, Task: t}, nil
}

func (ts taskService) addCheckpoint(ctx context.Context, t *Task, args map[string]any) (CheckpointResult, error) {
	if len(t.Checkpoints) >= 256 {
		return CheckpointResult{}, errors.New("checkpoint limit reached")
	}
	label := strings.TrimSpace(argutil.Str(args, "label", ""))
	if label == "" {
		return CheckpointResult{}, errors.New("checkpoint label required")
	}
	meta, err := stateArg(args)
	if err != nil {
		return CheckpointResult{}, err
	}
	ref := argutil.Str(args, "git_ref", "")
	if ref != "" {
		branch, _, err := ParseRefParts(ref)
		if err != nil {
			return CheckpointResult{}, err
		}
		repo, err := (worktreeService{m: ts.m}).repo(ctx, t.Root)
		if err != nil {
			return CheckpointResult{}, err
		}
		if _, err = checkBase(ctx, repo, ref); err != nil {
			return CheckpointResult{}, fmt.Errorf("checkpoint %s: %w", branch, err)
		}
	}
	ck := TaskCheckpoint{
		ID:        uid(),
		TaskID:    t.ID,
		Label:     label,
		GitRef:    ref,
		State:     meta,
		CreatedAt: now(),
	}
	t.Checkpoints = append(t.Checkpoints, ck)
	if err := ts.m.persist(); err != nil {
		return CheckpointResult{}, err
	}
	return CheckpointResult{OK: true, Checkpoint: ck}, nil
}

func (ts taskService) transition(s *Session, status, reason string) {
	ts.m.store.state.Cursor++
	s.Status, s.Reason, s.Updated = status, reason, ts.m.store.state.Cursor
	if s.Created == 0 {
		s.Created = s.Updated
	}
	ts.m.store.state.Events = append(ts.m.store.state.Events, Event{
		Cursor:    s.Updated,
		TaskID:    s.TaskID,
		StreamID:  s.StreamID,
		SessionID: s.ID,
		Status:    status,
		Reason:    reason,
		At:        now(),
	})
	if n := len(ts.m.store.state.Events) - MaxEvents; n > 0 {
		ts.m.store.state.Events = slices.Clone(ts.m.store.state.Events[n:])
	}
}

func (ts taskService) schedule(ctx context.Context, t *Task, act string, args map[string]any) (SessionScheduleResult, error) {
	if TaskStatus(t.Status).IsClosed() {
		return SessionScheduleResult{}, errors.New("task is closed")
	}
	if len(ts.m.store.state.Sessions) >= MaxEvents {
		return SessionScheduleResult{}, errors.New("session limit reached")
	}
	stream := t.Streams[argutil.Str(args, "stream_id", "")]
	if stream == nil {
		return SessionScheduleResult{}, errors.New("unknown stream")
	}
	if _, err := OrderStreams(t.Streams, true); err != nil {
		return SessionScheduleResult{}, err
	}
	if ts.m.pathBusy(stream.Worktree) {
		return SessionScheduleResult{}, errors.New("worktree already has an open worker or verification")
	}
	pending := 0
	for _, other := range ts.m.store.state.Sessions {
		if !SessionStatus(other.Status).IsOpen() {
			continue
		}
		pending++
		if other.Root == t.Root && overlapping(other.Writes, stream.Writes) {
			return SessionScheduleResult{}, errors.New("write ownership overlaps an open worker")
		}
	}
	if pending >= MaxPendingSessions {
		return SessionScheduleResult{}, errors.New("open worker limit reached")
	}
	ps := planService{m: ts.m}
	c, base, err := ps.streamCheckout(ctx, t, stream)
	if err != nil {
		return SessionScheduleResult{}, err
	}
	if expected := argutil.Str(args, "expected_ref", ""); expected == "" || c.Ref != expected {
		return SessionScheduleResult{}, fmt.Errorf("expected_ref must equal observed worktree ref %s", c.Ref)
	}
	if err := (worktreeService{m: ts.m}).clean(ctx, c, false); err != nil {
		return SessionScheduleResult{}, err
	}
	if err := LinearOwnership(ctx, c, base, stream.Writes, false); err != nil {
		return SessionScheduleResult{}, err
	}
	s := &Session{
		ID:         uid(),
		ParentID:   t.SessionID,
		TaskID:     t.ID,
		StreamID:   stream.ID,
		Root:       t.Root,
		Worktree:   c.Path,
		InitialRef: c.Ref,
		BaseRef:    stream.BaseRef,
		Writes:     slices.Clone(stream.Writes),
	}
	status := string(SessionQueued)
	if act == "handoff" {
		brief, err := parseHandoffBrief(args, t, stream)
		if err != nil {
			return SessionScheduleResult{}, err
		}
		handoffText := strings.TrimSpace(argutil.Str(args, "handoff", ""))
		if handoffText == "" && brief != nil {
			if brief.Goal == "" {
				return SessionScheduleResult{}, errors.New("handoff brief requires goal")
			}
			handoffText = renderHandoffBrief(brief)
		}
		if handoffText == "" {
			return SessionScheduleResult{}, errors.New("explicit external chat handoff required")
		}
		if len(handoffText) > MaxTextBytes {
			return SessionScheduleResult{}, errors.New("handoff text exceeds maximum length")
		}
		s.Kind, s.Handoff, s.Brief = "external_chat", handoffText, brief
		s.Depends, err = ps.dependencies(ctx, t, stream)
		if err != nil {
			return SessionScheduleResult{}, err
		}
		status = string(SessionAwaitingHandoff)
	} else {
		if ts.m.runner == nil {
			return SessionScheduleResult{}, errors.New("sandbox runner unavailable")
		}
		s.Kind, s.Command = "operator_command", strings.TrimSpace(argutil.Str(args, "command", ""))
		if s.Command == "" {
			return SessionScheduleResult{}, errors.New("explicit operator command required")
		}
		s.Timeout, err = argutil.ParseInt(args, "timeout_sec", 120, 1, 900)
		if err != nil {
			return SessionScheduleResult{}, err
		}
	}
	ts.m.store.state.Sessions[s.ID] = s
	ts.transition(s, status, "")
	if err := ts.m.persist(); err != nil {
		return SessionScheduleResult{}, err
	}
	ts.dispatch()
	if ts.m.store.failure != nil {
		return SessionScheduleResult{}, ts.m.store.failure
	}
	s = ts.m.store.state.Sessions[s.ID]
	return SessionScheduleResult{OK: true, Session: s, Cursor: s.Updated, IndependentVerification: false}, nil
}

func (ts taskService) poll(args map[string]any) (PollReport, error) {
	cursor, err := argutil.ParseInt64(args, "cursor", 0, 0, 1<<53-1)
	if err != nil {
		return PollReport{}, err
	}
	limit, err := argutil.ParseInt(args, "limit", 50, 1, 200)
	if err != nil {
		return PollReport{}, err
	}
	sid := argutil.Str(args, "session_id", "")
	tid := argutil.Str(args, "task_id", "")
	if uint64(cursor) > ts.m.store.state.Cursor {
		return PollReport{}, errors.New("poll cursor is ahead of state")
	}
	if tid != "" && ts.m.store.state.Tasks[tid] == nil {
		return PollReport{}, errors.New("unknown task")
	}
	if sid != "" && (ts.m.store.state.Sessions[sid] == nil || (tid != "" && ts.m.store.state.Sessions[sid].TaskID != tid)) {
		return PollReport{}, errors.New("unknown session for task")
	}
	events := ts.m.store.state.Events
	start, _ := slices.BinarySearchFunc(events, uint64(cursor)+1, func(e Event, next uint64) int {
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
	rows := []Event{}
	i := start
	for ; i < len(events) && len(rows) < limit; i++ {
		e := events[i]
		next = e.Cursor
		if (sid == "" || e.SessionID == sid) && (tid == "" || e.TaskID == tid) {
			rows = append(rows, e)
		}
	}
	report := PollReport{
		OK:               true,
		Cursor:           next,
		LatestCursor:     ts.m.store.state.Cursor,
		Events:           rows,
		HasMore:          i < len(events),
		HistoryTruncated: len(events) > 0 && uint64(cursor)+1 < events[0].Cursor,
	}
	if sid != "" {
		report.Session = ts.m.store.state.Sessions[sid]
	}
	return report, nil
}

func (ts taskService) sessionAction(ctx context.Context, act string, args map[string]any) (SessionResult, error) {
	s := ts.m.store.state.Sessions[argutil.Str(args, "session_id", "")]
	if s == nil || (argutil.Str(args, "task_id", "") != "" && argutil.Str(args, "task_id", "") != s.TaskID) {
		return SessionResult{}, errors.New("unknown session for task")
	}
	independent := false
	switch act {
	case "session":
		return SessionResult{OK: true, Session: s, IndependentVerification: &independent}, nil
	case "cancel":
		switch SessionStatus(s.Status) {
		case SessionRunning:
			ts.transition(s, string(SessionCancelling), "cancel requested")
		case SessionQueued, SessionAwaitingHandoff:
			ts.transition(s, string(SessionCancelled), "cancel requested")
		case SessionCancelling:
			return SessionResult{OK: true, Session: s}, nil
		default:
			return SessionResult{}, errors.New("session is already terminal")
		}
		if err := ts.m.persistTerminal(); err != nil {
			return SessionResult{}, err
		}
		if cancel := ts.m.active[s.ID]; cancel != nil {
			cancel()
		}
	case "complete_handoff":
		if s.Status != string(SessionAwaitingHandoff) {
			return SessionResult{}, errors.New("session has no open external chat handoff")
		}
		result := argutil.Str(args, "result", "")
		summary := strings.TrimSpace(argutil.Str(args, "summary", ""))
		if summary == "" || len(summary) > MaxReasonBytes || (result != string(SessionReportedComplete) && result != string(SessionReportedFailed)) {
			return SessionResult{}, errors.New("handoff requires a summary of 1–1024 bytes and reported_complete or reported_failed")
		}
		if result == string(SessionReportedComplete) {
			c, err := ts.validateSessionEnd(ctx, s, true)
			if err != nil {
				return SessionResult{}, err
			}
			if argutil.Str(args, "expected_ref", "") != c.Ref {
				return SessionResult{}, fmt.Errorf("expected_ref must equal observed worktree ref %s", c.Ref)
			}
			s.ObservedRef = c.Ref
		}
		ts.transition(s, result, summary)
		if err := ts.m.persistTerminal(); err != nil {
			return SessionResult{}, err
		}
	}
	ts.dispatch()
	if ts.m.store.failure != nil {
		return SessionResult{}, ts.m.store.failure
	}
	return SessionResult{OK: true, Session: ts.m.store.state.Sessions[s.ID], IndependentVerification: &independent}, nil
}

func (ts taskService) dispatch() {
	if ts.m.stopped || ts.m.store.failure != nil || ts.m.runner == nil {
		return
	}
	queued := []*Session{}
	for _, s := range ts.m.store.state.Sessions {
		if s.Status == string(SessionQueued) {
			queued = append(queued, s)
		}
	}
	slices.SortFunc(queued, func(a, b *Session) int {
		if a.Created < b.Created {
			return -1
		}
		if a.Created > b.Created {
			return 1
		}
		return 0
	})
	ps := planService{m: ts.m}
	wt := worktreeService{m: ts.m}
	for _, queuedSession := range queued {
		s := ts.m.store.state.Sessions[queuedSession.ID]
		if len(ts.m.active)+len(ts.m.checking) >= MaxWorkers || ts.m.ctx.Err() != nil {
			return
		}
		t := ts.m.store.state.Tasks[s.TaskID]
		stream := t.Streams[s.StreamID]
		c, base, err := ps.streamCheckout(ts.m.ctx, t, stream)
		if err == nil && c.Ref != s.InitialRef {
			err = fmt.Errorf("stale queued ref: %s moved to %s", s.InitialRef, c.Ref)
		}
		if err == nil {
			err = wt.clean(ts.m.ctx, c, false)
		}
		if err == nil {
			err = LinearOwnership(ts.m.ctx, c, base, s.Writes, false)
		}
		if err != nil {
			ts.transition(s, string(SessionBlocked), boundedError(err))
			if ts.m.persistTerminal() != nil {
				return
			}
			continue
		}
		bindings, err := ps.dependencies(ts.m.ctx, t, stream)
		if err != nil {
			continue
		}
		s.Depends = bindings
		ts.transition(s, string(SessionRunning), "")
		if err := ts.m.persist(); err != nil {
			if !errors.Is(err, ErrStateCapacity) {
				return
			}
			s = ts.m.store.state.Sessions[s.ID]
			ts.transition(s, string(SessionBlocked), "state capacity prevents recording worker launch bindings")
			if ts.m.persistTerminal() != nil {
				return
			}
			continue
		}
		ctx, cancel := context.WithTimeout(ts.m.ctx, time.Duration(s.Timeout)*time.Second)
		ts.m.active[s.ID] = cancel
		ts.m.wg.Add(1)
		go ts.run(ctx, s.ID, s.Worktree, s.Command)
	}
}

func (ts taskService) run(ctx context.Context, id, worktree, command string) {
	defer ts.m.wg.Done()
	result, runErr := ts.m.runner(ctx, worktree, command, false)
	ts.m.mu.Lock()
	defer ts.m.mu.Unlock()
	s := ts.m.store.state.Sessions[id]
	cancel := ts.m.active[id]
	defer cancel()
	delete(ts.m.active, id)
	s.Result = boundedResult(result)
	var c Checkout
	if ctx.Err() == nil && runErr == nil {
		c, runErr = ts.validateSessionEnd(ctx, s, false)
	}
	ctxErr := ctx.Err()
	switch {
	case s.Status == string(SessionCancelling) || errors.Is(ctxErr, context.Canceled):
		ts.transition(s, string(SessionCancelled), "runner returned after cancellation")
	case errors.Is(ctxErr, context.DeadlineExceeded):
		ts.transition(s, string(SessionTimedOut), "command or checkout validation exceeded its timeout")
	case runErr != nil:
		ts.transition(s, string(SessionFailed), boundedError(runErr))
	default:
		s.ObservedRef = c.Ref
		ts.transition(s, string(SessionSucceeded), "command exited successfully and checkout bindings and visible writes passed")
	}
	if ts.m.persistTerminal() == nil {
		ts.dispatch()
	}
}

func boundedResult(result any) any {
	b, err := json.Marshal(result)
	if err != nil || len(b) > MaxRunnerResult {
		return OmittedResult{Omitted: true, Reason: "runner result exceeded the JSON limit or could not be encoded"}
	}
	return json.RawMessage(b)
}

func boundedError(err error) string {
	return safefs.TruncateUTF8(err.Error(), MaxReasonBytes)
}

func (ts taskService) validateSessionEnd(ctx context.Context, s *Session, advance bool) (Checkout, error) {
	t := ts.m.store.state.Tasks[s.TaskID]
	stream := t.Streams[s.StreamID]
	ps := planService{m: ts.m}
	c, base, err := ps.streamCheckout(ctx, t, stream)
	if err != nil {
		return Checkout{}, err
	}
	depends, err := ps.dependencies(ctx, t, stream)
	if err != nil {
		return Checkout{}, fmt.Errorf("dependency bindings changed during session: %w", err)
	}
	if !maps.Equal(s.Depends, depends) {
		return Checkout{}, errors.New("dependency bindings changed during session")
	}
	wt := worktreeService{m: ts.m}
	if advance {
		_, old, _ := ParseRefParts(s.InitialRef)
		if err := ancestor(ctx, c.Path, old, c.Head); err != nil {
			return Checkout{}, err
		}
		if err := wt.clean(ctx, c, false); err != nil {
			return Checkout{}, err
		}
		return c, LinearOwnership(ctx, c, base, s.Writes, false)
	}
	if c.Ref != s.InitialRef {
		return Checkout{}, fmt.Errorf("worker session moved bound ref from %s to %s", s.InitialRef, c.Ref)
	}
	if err := wt.checkOperation(c); err != nil {
		return Checkout{}, err
	}
	changes, err := wt.worktreeChanges(ctx, c, false)
	if err != nil {
		return Checkout{}, err
	}
	for _, path := range changes {
		if !matchesAny(path, s.Writes) {
			return Checkout{}, fmt.Errorf("out-of-ownership path %q in %s", path, c.Path)
		}
	}
	return c, LinearOwnership(ctx, c, base, s.Writes, false)
}

func parseHandoffBrief(args map[string]any, t *Task, stream *Stream) (*HandoffBrief, error) {
	goal := strings.TrimSpace(argutil.Str(args, "goal", ""))
	if len(goal) > MaxTextBytes || strings.ContainsRune(goal, 0) {
		return nil, errors.New("invalid or oversized handoff goal")
	}
	scope, err := ParseListArg(args, "scope")
	if err != nil {
		return nil, err
	}
	forbidden, err := ParseListArg(args, "forbidden")
	if err != nil {
		return nil, err
	}
	acceptance, err := ParseListArg(args, "acceptance_commands")
	if err != nil {
		return nil, err
	}
	if len(acceptance) > 12 {
		return nil, errors.New("acceptance_commands allows at most 12 entries")
	}
	if goal == "" && len(scope) == 0 && len(forbidden) == 0 && len(acceptance) == 0 {
		return nil, nil
	}
	if goal == "" && t != nil {
		goal = strings.TrimSpace(t.Goal)
	}
	if len(scope) == 0 && stream != nil && len(stream.Writes) > 0 {
		scope = slices.Clone(stream.Writes)
	}
	return &HandoffBrief{
		Goal:               goal,
		Scope:              scope,
		Forbidden:          forbidden,
		AcceptanceCommands: acceptance,
	}, nil
}

func renderHandoffBrief(b *HandoffBrief) string {
	var sb strings.Builder
	sb.WriteString("Goal: ")
	sb.WriteString(b.Goal)
	if len(b.Scope) > 0 {
		sb.WriteString("\nScope:\n")
		for _, item := range b.Scope {
			sb.WriteString("- ")
			sb.WriteString(item)
			sb.WriteByte('\n')
		}
	}
	if len(b.Forbidden) > 0 {
		sb.WriteString("\nForbidden:\n")
		for _, item := range b.Forbidden {
			sb.WriteString("- ")
			sb.WriteString(item)
			sb.WriteByte('\n')
		}
	}
	if len(b.AcceptanceCommands) > 0 {
		sb.WriteString("\nAcceptance Commands:\n")
		for _, cmd := range b.AcceptanceCommands {
			sb.WriteString("- ")
			sb.WriteString(cmd)
			sb.WriteByte('\n')
		}
	}
	return strings.TrimSpace(sb.String())
}
