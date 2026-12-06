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

type evidence struct {
	ID           string            `json:"mechanical_evidence_id"`
	TaskID       string            `json:"task_id"`
	StreamID     string            `json:"stream_id"`
	Worktree     string            `json:"worktree_path"`
	Ref          string            `json:"ref"`
	BaseRef      string            `json:"base_ref"`
	Dependencies map[string]string `json:"verified_against"`
	Snapshot     string            `json:"snapshot_sha256"`
	Passed       bool              `json:"passed"`
	Status       string            `json:"status"`
	Checks       []record          `json:"checks"`
	Error        string            `json:"error,omitempty"`
	Independent  bool              `json:"independent_verification"`
}

type verdictRecord struct {
	ID             string            `json:"verdict_id"`
	Verdict        string            `json:"verdict"`
	Reviewer       string            `json:"reviewer_kind"`
	Evidence       string            `json:"mechanical_evidence_id,omitempty"`
	GUIEvidenceIDs []string          `json:"gui_evidence_ids,omitempty"`
	Ref            string            `json:"ref"`
	BaseRef        string            `json:"base_ref"`
	Dependencies   map[string]string `json:"verified_against"`
	Summary        string            `json:"summary,omitempty"`
	Independent    bool              `json:"independent_verification"`
}

type verifyTarget struct {
	Task     *task
	Stream   *stream
	Checkout checkout
	BaseRef  string
	Inputs   map[string]string
}

func (m *Manager) verificationTarget(ctx context.Context, name string, args record) (verifyTarget, error) {
	var result verifyTarget
	t := m.state.Tasks[str(args, "task_id")]
	if t == nil {
		return result, errors.New("verification requires a registered task")
	}
	if t.Status == "done" || t.Status == "cancelled" {
		return result, errors.New("task is closed")
	}
	if name == "v2_verify_integration" {
		return m.integrationTarget(ctx, t, args)
	}
	s := t.Streams[str(args, "stream_id")]
	if s == nil {
		return result, errors.New("verification requires a planned stream")
	}
	if raw := str(args, "worktree_path"); raw != "" {
		rel, err := m.relative(raw)
		if err != nil || filepath.Join(m.root, rel) != s.Worktree {
			return result, errors.New("worktree disagrees with the plan")
		}
	}
	if ref := str(args, "base_ref"); ref != "" && ref != s.BaseRef {
		return result, errors.New("base ref disagrees with the plan")
	}
	if args["write_globs"] != nil || args["write_globs_csv"] != nil {
		writes, err := globArgs(args, "write_globs")
		if err != nil {
			return result, err
		}
		if !slices.Equal(writes, s.Writes) {
			return result, errors.New("write ownership disagrees with the plan")
		}
	}
	c, base, err := m.streamCheckout(ctx, t, s)
	if err != nil {
		return result, err
	}
	if expected := str(args, "expected_ref"); expected != "" && expected != c.Ref {
		return result, errors.New("stale expected ref")
	}
	if flag(args, "landing") {
		if str(args, "expected_ref") == "" {
			return result, errors.New("landing verification requires expected_ref")
		}
		if len(s.Depends) > 0 || len(s.ReadDepends) > 0 {
			return result, errors.New("single-stream landing gate requires a stream without dependencies; use join_check for DAG plans")
		}
		if s.Verdict == nil || s.Verdict.Verdict != "PASS" || s.Verdict.Ref != c.Ref || s.Verdict.BaseRef != s.BaseRef || len(s.Verdict.Dependencies) != 0 {
			return result, errors.New("landing requires a current PASS verdict matching ref, base_ref, and empty verified_against")
		}
	}
	if err := m.clean(ctx, c, false); err != nil {
		return result, err
	}
	require := true
	if value := args["require_changes"]; value != nil {
		var ok bool
		require, ok = value.(bool)
		if !ok {
			return result, errors.New("require_changes must be a boolean")
		}
	}
	if err := linearOwnership(ctx, c, base, s.Writes, require); err != nil {
		return result, err
	}
	inputs, err := m.dependencies(ctx, t, s)
	if err != nil {
		return result, err
	}
	return verifyTarget{Task: t, Stream: s, Checkout: c, BaseRef: s.BaseRef, Inputs: inputs}, nil
}

func (m *Manager) verify(parent context.Context, name string, args record) (any, error) {
	cmds, err := listArg(args, "check_commands")
	if err != nil {
		return nil, err
	}
	if len(cmds) == 0 || len(cmds) > 12 {
		return nil, errors.New("provide between one and twelve explicit check commands")
	}
	if flag(args, "allow_gpu") {
		return nil, errors.New("workflow checks require the unprivileged runner profile")
	}
	seconds, err := integer(args, "timeout_sec", 120, 1, 900)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(seconds)*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	m.mu.Lock()
	if m.stopped || m.ctx.Err() != nil {
		m.mu.Unlock()
		return nil, errManagerStopped
	}
	if m.failure != nil || m.runner == nil {
		m.mu.Unlock()
		return nil, errors.New("workflow verification runner unavailable")
	}
	if len(m.active)+len(m.checking) >= maxWorkers || len(m.state.Evidence)+len(m.checking) >= 1024 {
		m.mu.Unlock()
		return nil, errors.New("verification limit reached")
	}
	target, err := m.verificationTarget(ctx, name, args)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	c := target.Checkout
	if m.pathBusy(c.Path) {
		m.mu.Unlock()
		return nil, errors.New("checkout already has an open worker or verification")
	}
	snapshot, err := m.snapshot(ctx, c)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	id := "_integration"
	if target.Stream != nil {
		id = target.Stream.ID
	}
	ev := &evidence{ID: uid(), TaskID: target.Task.ID, StreamID: id, Worktree: c.Path, Ref: c.Ref, BaseRef: target.BaseRef,
		Dependencies: target.Inputs, Snapshot: snapshot, Checks: []record{}, Status: "PASS", Passed: true}
	reserve, err := verificationReservation(ev, cmds)
	if err != nil || len(m.committed)+m.evidenceReserved+reserve > maxState {
		m.mu.Unlock()
		return nil, errors.Join(err, errStateCapacity)
	}
	m.evidenceReserved += reserve
	m.checking[c.Path] = true
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()
	for _, cmd := range cmds {
		if ctx.Err() != nil || m.ctx.Err() != nil {
			break
		}
		value, runErr := m.runner(ctx, c.Path, cmd, true)
		check := record{"command": cmd, "passed": runErr == nil, "result": boundedResult(value)}
		if runErr != nil {
			check["error"] = boundedError(runErr)
		}
		ev.Checks = append(ev.Checks, check)
		if ctx.Err() != nil || m.ctx.Err() != nil {
			break
		}
		fresh, readErr := m.linked(ctx, m.taskRepo(target.Task), c.Path)
		var after string
		if readErr == nil {
			after, readErr = m.snapshot(ctx, fresh)
		}
		if readErr != nil || after != snapshot {
			ev.Passed, ev.Status, ev.Error = false, "READONLY_VIOLATION", boundedError(fmt.Errorf("checkout changed or could not be reread: %v", readErr))
			break
		}
		if runErr != nil {
			ev.Passed, ev.Status, ev.Error = false, "FAIL", boundedError(runErr)
			break
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.checking, c.Path)
	m.evidenceReserved -= reserve
	if ctx.Err() == nil && m.ctx.Err() == nil && ev.Passed {
		fresh, err := m.verificationTarget(ctx, name, args)
		if err != nil || fresh.Checkout.Ref != c.Ref || !maps.Equal(fresh.Inputs, target.Inputs) {
			ev.Passed, ev.Status, ev.Error = false, "STALE", boundedError(fmt.Errorf("verification bindings changed during checks: %v", err))
		} else if after, err := m.snapshot(ctx, fresh.Checkout); err != nil || after != snapshot {
			ev.Passed, ev.Status, ev.Error = false, "READONLY_VIOLATION", boundedError(fmt.Errorf("checkout changed before recording evidence: %v", err))
		}
	}
	if m.ctx.Err() != nil {
		cancel()
	}
	if err := ctx.Err(); err != nil {
		ev.Passed, ev.Status, ev.Error = false, "CANCELLED", err.Error()
	}
	m.state.Evidence[ev.ID] = ev
	if err := m.persistTerminal(); err != nil {
		return nil, err
	}
	m.dispatch()
	return detached(record{"ok": ev.Passed, "status": ev.Status, "ref": ev.Ref, "base_ref": ev.BaseRef, "mechanical_evidence_id": ev.ID,
		"independent_verification": false, "evidence": ev})
}

func verificationReservation(ev *evidence, cmds []string) (int, error) {
	initial, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	commands, err := json.Marshal(cmds)
	if err != nil {
		return 0, err
	}
	// JSON can expand each error byte to six bytes. The fixed allowances cover
	// check fields, the evidence map key, and a longer final status string.
	return len(initial) + len(commands) + len(cmds)*(maxRunnerResult+6*maxReason+128) + 6*maxReason + 128, nil
}

func guiEvidenceIDs(args record) ([]string, error) {
	const key = "gui_evidence_ids"
	items, err := listArg(args, key)
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := make(map[string]bool, len(items))
	for _, id := range items {
		if !validID(id) {
			field := key
			if _, legacy := args[key+"_csv"]; legacy {
				field += "_csv"
			}
			return nil, fmt.Errorf("invalid ID in %s", field)
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

func (m *Manager) verdict(ctx context.Context, args record) (any, error) {
	t := m.state.Tasks[str(args, "task_id")]
	if t == nil {
		return nil, errors.New("verdict requires a registered task")
	}
	s := t.Streams[str(args, "stream_id")]
	if s == nil {
		return nil, errors.New("verdict requires a planned stream")
	}
	kind := str(args, "reviewer_kind")
	if kind == "" {
		kind = "self_review"
	}
	if kind != "self_review" && kind != "mechanical_only" {
		return nil, errors.New("independent provenance requires an authenticated external reviewer channel")
	}
	verdict := str(args, "verdict")
	if !slices.Contains([]string{"PASS", "FAIL", "NOT RUN", "BLOCKED"}, verdict) {
		return nil, errors.New("invalid verdict")
	}
	guiIDs, err := guiEvidenceIDs(args)
	if err != nil {
		return nil, err
	}
	if len(guiIDs) > 0 {
		if m.guiEvidenceValidator == nil {
			return nil, errors.New("GUI evidence validator unavailable")
		}
		validationCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(m.ctx, cancel)
		defer stop()
		if err := m.guiEvidenceValidator(validationCtx, t.ID, slices.Clone(guiIDs)); err != nil {
			return nil, fmt.Errorf("validate GUI evidence: %w", err)
		}
		ctx = validationCtx
	}
	v := &verdictRecord{ID: uid(), Verdict: verdict, Reviewer: kind, Evidence: str(args, "mechanical_evidence_id"), GUIEvidenceIDs: guiIDs,
		Ref: str(args, "ref"), BaseRef: str(args, "base_ref"), Summary: str(args, "summary")}
	if v.Evidence != "" || verdict == "PASS" {
		ev := m.state.Evidence[v.Evidence]
		if ev == nil || ev.TaskID != t.ID || ev.StreamID != s.ID || ev.Worktree != s.Worktree || ev.Ref != v.Ref || ev.BaseRef != v.BaseRef {
			return nil, errors.New("verdict must bind to its task, stream, ref, base and mechanical evidence")
		}
		v.Dependencies = ev.Dependencies
		if verdict == "PASS" {
			if !ev.Passed || m.pathBusy(s.Worktree) {
				return nil, errors.New("PASS requires successful evidence and an idle checkout")
			}
			current, _, err := m.streamCheckout(ctx, t, s)
			if err != nil {
				return nil, err
			}
			snapshot, err := m.snapshot(ctx, current)
			if err != nil || snapshot != ev.Snapshot || current.Ref != ev.Ref {
				return nil, errors.New("verification evidence is stale")
			}
			inputs, err := m.dependencies(ctx, t, s)
			if err != nil || !maps.Equal(inputs, ev.Dependencies) {
				return nil, errors.New("verification dependency evidence is stale")
			}
		}
	}
	if raw := str(args, "verified_against"); raw != "" {
		provided := map[string]string{}
		if raw != "none" {
			for part := range strings.SplitSeq(raw, ",") {
				id, ref, found := strings.Cut(strings.TrimSpace(part), "=")
				if !found || !validID(id) || provided[id] != "" {
					return nil, errors.New("invalid verified_against")
				}
				provided[id] = ref
			}
		}
		if !maps.Equal(provided, v.Dependencies) {
			return nil, errors.New("verified_against disagrees with observed dependencies")
		}
	}
	if m.ctx.Err() != nil {
		return nil, errManagerStopped
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.Verdict = v
	if err := m.persist(); err != nil {
		return nil, err
	}
	m.dispatch()
	return v, m.failure
}

func (m *Manager) integrationTarget(ctx context.Context, t *task, args record) (verifyTarget, error) {
	var result verifyTarget
	order, err := orderStreams(t.Streams, true)
	if err != nil {
		return result, err
	}
	if len(order) == 0 {
		return result, errors.New("no planned streams for integration")
	}
	repo := m.taskRepo(t)
	path, err := checkoutPath(repo, t.ID, "integration", "", 0)
	if err != nil {
		return result, err
	}
	if raw := str(args, "integration_worktree"); raw != "" {
		rel, err := m.relative(raw)
		if err != nil || filepath.Join(m.root, rel) != path {
			return result, errors.New("integration must use its canonical checkout")
		}
	}
	c, err := m.linked(ctx, repo, path)
	if err != nil {
		return result, err
	}
	if str(args, "integration_ref") == "" || str(args, "integration_ref") != c.Ref {
		return result, errors.New("integration_ref must equal the current bound branch and commit")
	}
	baseRef := t.Streams[order[0]].BaseRef
	if ref := str(args, "base_ref"); ref != "" && ref != baseRef {
		return result, errors.New("integration base disagrees with stream plans")
	}
	baseBranch, base, err := refParts(baseRef)
	if err != nil {
		return result, err
	}
	if c.Detached || c.Branch == baseBranch {
		return result, errors.New("integration needs a separate branch")
	}
	if err := m.clean(ctx, c, false); err != nil {
		return result, err
	}
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return result, err
	}
	inputs := map[string]string{}
	memo := map[string]string{}
	for _, id := range order {
		s := t.Streams[id]
		ref, err := m.checkedPass(ctx, t, s, memo)
		if err != nil {
			return result, err
		}
		if c.Branch == s.Branch {
			return result, errors.New("integration branch overlaps stream")
		}
		inputs[id] = ref
	}
	if err := integrationPatch(ctx, c, base, inputs); err != nil {
		return result, err
	}
	return verifyTarget{Task: t, Checkout: c, BaseRef: baseRef, Inputs: inputs}, nil
}

func rawPatch(ctx context.Context, repo, base, head string) (map[string]string, error) {
	raw, err := git(ctx, repo, "diff-tree", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-commit-id", "-r", "-z", base, head, "--")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	changes := map[string]string{}
	if raw == "" {
		return changes, nil
	}
	if len(fields)%2 != 0 {
		return nil, errors.New("malformed Git diff")
	}
	for i := 0; i < len(fields); i += 2 {
		changes[fields[i+1]] = fields[i]
	}
	return changes, nil
}

func integrationPatch(ctx context.Context, c checkout, base string, inputs map[string]string) error {
	commits := map[string]bool{base: true}
	patch := map[string]string{}
	args := []string{"rev-list", "--max-count=1025", "--reverse", "--topo-order", "--parents", c.Head, "^" + base}
	for _, ref := range inputs {
		_, sha, err := refParts(ref)
		if err != nil {
			return err
		}
		if err := ancestor(ctx, c.Path, sha, c.Head); err != nil {
			return err
		}
		commits[sha] = true
		args = append(args, "^"+sha)
		changes, err := rawPatch(ctx, c.Path, base, sha)
		if err != nil {
			return err
		}
		for path, change := range changes {
			if _, exists := patch[path]; exists {
				return fmt.Errorf("integration path belongs to multiple streams: %q", path)
			}
			patch[path] = change
		}
	}
	out, err := git(ctx, c.Path, append(args, "--")...)
	if err != nil {
		return err
	}
	rows := strings.FieldsFunc(out, func(r rune) bool { return r == '\n' })
	if len(rows) > 1024 {
		return errors.New("integration history exceeds limit")
	}
	for _, row := range rows {
		fields := strings.Fields(row)
		if len(fields) < 3 {
			return errors.New("integration contains a non-merge commit outside stream history")
		}
		for _, parent := range fields[1:] {
			if !commits[parent] {
				return fmt.Errorf("integration has unverified merge parent %s", parent)
			}
		}
		commits[fields[0]] = true
	}
	actual, err := rawPatch(ctx, c.Path, base, c.Head)
	if err != nil {
		return err
	}
	if !maps.Equal(actual, patch) {
		return errors.New("integration patch does not match union of observed stream patches")
	}
	return nil
}

func (m *Manager) joinCheck(ctx context.Context, t *task, order []string, args record) (any, error) {
	target, err := m.integrationTarget(ctx, t, args)
	if err != nil {
		return record{"ok": false, "action": "join_check", "order": order, "errors": []string{err.Error()}, "landing_allowed": false}, nil
	}
	if flag(args, "require_combined_verdict") {
		return nil, errors.New("combined independent verdict provenance is unavailable")
	}
	combined := ""
	for id, ev := range m.state.Evidence {
		if ev.TaskID == t.ID && ev.StreamID == "_integration" && ev.Ref == target.Checkout.Ref && ev.BaseRef == target.BaseRef && ev.Passed && maps.Equal(ev.Dependencies, target.Inputs) {
			current, err := m.snapshot(ctx, target.Checkout)
			if err != nil {
				return nil, err
			}
			if current == ev.Snapshot {
				combined = id
				break
			}
		}
	}
	return record{"ok": true, "action": "join_check", "order": order, "integration_ref": target.Checkout.Ref, "verified_against": target.Inputs,
		"combined_mechanical_evidence_id": combined, "independent_verification": false, "landing_allowed": false}, nil
}
