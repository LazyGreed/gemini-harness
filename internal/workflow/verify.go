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

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

type verifyService struct {
	m *Manager
}

type verifyTarget struct {
	Task     *Task
	Stream   *Stream
	Checkout Checkout
	BaseRef  string
	Inputs   map[string]string
}

func (vs verifyService) verificationTarget(ctx context.Context, name string, args map[string]any) (verifyTarget, error) {
	var result verifyTarget
	t := vs.m.store.state.Tasks[argutil.Str(args, "task_id", "")]
	if t == nil {
		return result, errors.New("verification requires a registered task")
	}
	if TaskStatus(t.Status).IsClosed() {
		return result, errors.New("task is closed")
	}
	if name == "v2_verify_integration" {
		return vs.integrationTarget(ctx, t, args)
	}
	s := t.Streams[argutil.Str(args, "stream_id", "")]
	if s == nil {
		return result, errors.New("verification requires a planned stream")
	}
	if raw := argutil.Str(args, "worktree_path", ""); raw != "" {
		rel, err := vs.m.store.relative(raw)
		if err != nil || filepath.Join(vs.m.store.root, rel) != s.Worktree {
			return result, errors.New("worktree disagrees with the plan")
		}
	}
	if ref := argutil.Str(args, "base_ref", ""); ref != "" && ref != s.BaseRef {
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
	ps := planService{m: vs.m}
	c, base, err := ps.streamCheckout(ctx, t, s)
	if err != nil {
		return result, err
	}
	if expected := argutil.Str(args, "expected_ref", ""); expected != "" && expected != c.Ref {
		return result, errors.New("stale expected ref")
	}
	if argutil.Bool(args, "landing", false) {
		if argutil.Str(args, "expected_ref", "") == "" {
			return result, errors.New("landing verification requires expected_ref")
		}
		if len(s.Depends) > 0 || len(s.ReadDepends) > 0 {
			return result, errors.New("single-stream landing gate requires a stream without dependencies; use join_check for DAG plans")
		}
		if s.Verdict == nil || s.Verdict.Verdict != "PASS" || s.Verdict.Ref != c.Ref || s.Verdict.BaseRef != s.BaseRef || len(s.Verdict.Dependencies) != 0 {
			return result, errors.New("landing requires a current PASS verdict matching ref, base_ref, and empty verified_against")
		}
	}
	if err := (worktreeService{m: vs.m}).clean(ctx, c, false); err != nil {
		return result, err
	}
	require, err := argutil.ParseBool(args, "require_changes", true)
	if err != nil {
		return result, err
	}
	if err := LinearOwnership(ctx, c, base, s.Writes, require); err != nil {
		return result, err
	}
	inputs, err := ps.dependencies(ctx, t, s)
	if err != nil {
		return result, err
	}
	return verifyTarget{Task: t, Stream: s, Checkout: c, BaseRef: s.BaseRef, Inputs: inputs}, nil
}

func (vs verifyService) verify(parent context.Context, name string, args map[string]any) (any, error) {
	cmds, err := ParseListArg(args, "check_commands")
	if err != nil {
		return nil, err
	}
	if len(cmds) == 0 || len(cmds) > 12 {
		return nil, errors.New("provide between one and twelve explicit check commands")
	}
	if argutil.Bool(args, "allow_gpu", false) {
		return nil, errors.New("workflow checks require the unprivileged runner profile")
	}
	seconds, err := argutil.ParseInt(args, "timeout_sec", 120, 1, 900)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(seconds)*time.Second)
	defer cancel()
	stop := context.AfterFunc(vs.m.ctx, cancel)
	defer stop()

	ev, target, reserve, err := vs.reserveVerification(ctx, name, args, cmds)
	if err != nil {
		return nil, err
	}
	defer vs.m.wg.Done()

	vs.executeChecks(ctx, target, ev, cmds)
	return vs.finalizeVerification(ctx, name, args, target, ev, reserve)
}

func (vs verifyService) reserveVerification(ctx context.Context, name string, args map[string]any, cmds []string) (*Evidence, verifyTarget, int, error) {
	vs.m.mu.Lock()
	defer vs.m.mu.Unlock()
	if vs.m.stopped || vs.m.ctx.Err() != nil {
		return nil, verifyTarget{}, 0, ErrManagerStopped
	}
	if vs.m.store.failure != nil || vs.m.runner == nil {
		return nil, verifyTarget{}, 0, errors.New("workflow verification runner unavailable")
	}
	if len(vs.m.active)+len(vs.m.checking) >= MaxWorkers || len(vs.m.store.state.Evidence)+len(vs.m.checking) >= 1024 {
		return nil, verifyTarget{}, 0, errors.New("verification limit reached")
	}
	target, err := vs.verificationTarget(ctx, name, args)
	if err != nil {
		return nil, verifyTarget{}, 0, err
	}
	c := target.Checkout
	if vs.m.pathBusy(c.Path) {
		return nil, verifyTarget{}, 0, errors.New("checkout already has an open worker or verification")
	}
	snapshot, err := (worktreeService{m: vs.m}).snapshot(ctx, c)
	if err != nil {
		return nil, verifyTarget{}, 0, err
	}
	streamID := "_integration"
	if target.Stream != nil {
		streamID = target.Stream.ID
	}
	ev := &Evidence{
		ID:           uid(),
		TaskID:       target.Task.ID,
		StreamID:     streamID,
		Worktree:     c.Path,
		Ref:          c.Ref,
		BaseRef:      target.BaseRef,
		Dependencies: target.Inputs,
		Snapshot:     snapshot,
		Checks:       []VerificationCheck{},
		Status:       "PASS",
		Passed:       true,
	}
	reserve, err := verificationReservation(ev, cmds)
	if err != nil || len(vs.m.store.committed)+vs.m.store.evidenceReserved+reserve > vs.m.store.maxStateBytes {
		return nil, verifyTarget{}, 0, errors.Join(err, ErrStateCapacity)
	}
	vs.m.store.evidenceReserved += reserve
	vs.m.checking[c.Path] = true
	vs.m.wg.Add(1)
	return ev, target, reserve, nil
}

func (vs verifyService) executeChecks(ctx context.Context, target verifyTarget, ev *Evidence, cmds []string) {
	wt := worktreeService{m: vs.m}
	c := target.Checkout
	for _, cmd := range cmds {
		if ctx.Err() != nil || vs.m.ctx.Err() != nil {
			break
		}
		value, runErr := vs.m.runner(ctx, c.Path, cmd, true)
		check := VerificationCheck{Command: cmd, Passed: runErr == nil, Result: boundedResult(value)}
		if runErr != nil {
			check.Error = boundedError(runErr)
		}
		ev.Checks = append(ev.Checks, check)
		if ctx.Err() != nil || vs.m.ctx.Err() != nil {
			break
		}
		fresh, readErr := wt.linked(ctx, vs.m.taskRepo(target.Task), c.Path)
		var after string
		if readErr == nil {
			after, readErr = wt.snapshot(ctx, fresh)
		}
		if readErr != nil {
			ev.Passed, ev.Status, ev.Error = false, "READONLY_VIOLATION", boundedError(fmt.Errorf("checkout changed or could not be reread: %w", readErr))
			break
		}
		if after != ev.Snapshot {
			ev.Passed, ev.Status, ev.Error = false, "READONLY_VIOLATION", "checkout changed or could not be reread"
			break
		}
		if runErr != nil {
			ev.Passed, ev.Status, ev.Error = false, "FAIL", boundedError(runErr)
			break
		}
	}
}

func (vs verifyService) finalizeVerification(ctx context.Context, name string, args map[string]any, target verifyTarget, ev *Evidence, reserve int) (any, error) {
	wt := worktreeService{m: vs.m}
	c := target.Checkout
	vs.m.mu.Lock()
	defer vs.m.mu.Unlock()
	delete(vs.m.checking, c.Path)
	vs.m.store.evidenceReserved -= reserve
	if ctx.Err() == nil && vs.m.ctx.Err() == nil && ev.Passed {
		fresh, err := vs.verificationTarget(ctx, name, args)
		if err != nil {
			ev.Passed, ev.Status, ev.Error = false, "STALE", boundedError(fmt.Errorf("verification bindings changed during checks: %w", err))
		} else if fresh.Checkout.Ref != c.Ref || !maps.Equal(fresh.Inputs, target.Inputs) {
			ev.Passed, ev.Status, ev.Error = false, "STALE", "verification bindings changed during checks"
		} else if after, err := wt.snapshot(ctx, fresh.Checkout); err != nil {
			ev.Passed, ev.Status, ev.Error = false, "READONLY_VIOLATION", boundedError(fmt.Errorf("checkout changed before recording evidence: %w", err))
		} else if after != ev.Snapshot {
			ev.Passed, ev.Status, ev.Error = false, "READONLY_VIOLATION", "checkout changed before recording evidence"
		}
	}
	if vs.m.ctx.Err() != nil {
		// Parent manager cancellation cancels local context to record CANCELLED status.
		ev.Passed, ev.Status, ev.Error = false, "CANCELLED", context.Canceled.Error()
	} else if err := ctx.Err(); err != nil {
		ev.Passed, ev.Status, ev.Error = false, "CANCELLED", err.Error()
	}
	vs.m.store.state.Evidence[ev.ID] = ev
	if err := vs.m.persistTerminal(); err != nil {
		return nil, err
	}
	(taskService{m: vs.m}).dispatch()
	return detached(VerificationReport{
		OK:                      ev.Passed,
		Status:                  ev.Status,
		Ref:                     ev.Ref,
		BaseRef:                 ev.BaseRef,
		MechanicalEvidenceID:    ev.ID,
		IndependentVerification: false,
		Evidence:                ev,
	})
}

func verificationReservation(ev *Evidence, cmds []string) (int, error) {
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
	return len(initial) + len(commands) + len(cmds)*(MaxRunnerResult+6*MaxReasonBytes+128) + 6*MaxReasonBytes + 128, nil
}

func (vs verifyService) recordVerdict(ctx context.Context, args map[string]any) (any, error) {
	t := vs.m.store.state.Tasks[argutil.Str(args, "task_id", "")]
	if t == nil {
		return nil, errors.New("verdict requires a registered task")
	}
	s := t.Streams[argutil.Str(args, "stream_id", "")]
	if s == nil {
		return nil, errors.New("verdict requires a planned stream")
	}
	kind := argutil.Str(args, "reviewer_kind", "")
	if kind == "" {
		kind = "self_review"
	}
	if kind != "self_review" && kind != "mechanical_only" {
		return nil, errors.New("independent provenance requires an authenticated external reviewer channel")
	}
	verdict := argutil.Str(args, "verdict", "")
	if !slices.Contains([]string{"PASS", "FAIL", "NOT RUN", "BLOCKED"}, verdict) {
		return nil, errors.New("invalid verdict")
	}
	guiIDs, err := ParseGUIEvidenceIDs(args)
	if err != nil {
		return nil, err
	}
	if len(guiIDs) > 0 {
		var err error
		ctx, err = vs.validateGUIEvidence(ctx, t.ID, guiIDs)
		if err != nil {
			return nil, err
		}
	}
	v := &Verdict{
		ID:             uid(),
		Verdict:        verdict,
		Reviewer:       kind,
		Evidence:       argutil.Str(args, "mechanical_evidence_id", ""),
		GUIEvidenceIDs: guiIDs,
		Ref:            argutil.Str(args, "ref", ""),
		BaseRef:        argutil.Str(args, "base_ref", ""),
		Summary:        argutil.Str(args, "summary", ""),
	}
	if v.Evidence != "" || verdict == "PASS" {
		if err := vs.bindVerdictEvidence(ctx, t, s, v, verdict == "PASS"); err != nil {
			return nil, err
		}
	}
	if err := validateVerifiedAgainstArg(argutil.Str(args, "verified_against", ""), v.Dependencies); err != nil {
		return nil, err
	}
	if vs.m.ctx.Err() != nil {
		return nil, ErrManagerStopped
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.Verdict = v
	if err := vs.m.persist(); err != nil {
		return nil, err
	}
	(taskService{m: vs.m}).dispatch()
	return v, vs.m.store.failure
}

func (vs verifyService) validateGUIEvidence(ctx context.Context, taskID string, guiIDs []string) (context.Context, error) {
	if vs.m.guiEvidenceValidator == nil {
		return ctx, errors.New("GUI evidence validator unavailable")
	}
	validationCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(vs.m.ctx, cancel)
	err := vs.m.guiEvidenceValidator(validationCtx, taskID, slices.Clone(guiIDs))
	stop()
	if err != nil {
		cancel()
		return ctx, fmt.Errorf("validate GUI evidence: %w", err)
	}
	// Keep cancel attached to parent via caller ctx; validationCtx is no longer needed as cancel source.
	return ctx, nil
}

func (vs verifyService) bindVerdictEvidence(ctx context.Context, t *Task, s *Stream, v *Verdict, isPass bool) error {
	ev := vs.m.store.state.Evidence[v.Evidence]
	if ev == nil || ev.TaskID != t.ID || ev.StreamID != s.ID || ev.Worktree != s.Worktree || ev.Ref != v.Ref || ev.BaseRef != v.BaseRef {
		return errors.New("verdict must bind to its task, stream, ref, base and mechanical evidence")
	}
	v.Dependencies = ev.Dependencies
	if !isPass {
		return nil
	}
	if !ev.Passed || vs.m.pathBusy(s.Worktree) {
		return errors.New("PASS requires successful evidence and an idle checkout")
	}
	ps := planService{m: vs.m}
	current, _, err := ps.streamCheckout(ctx, t, s)
	if err != nil {
		return err
	}
	snapshot, err := (worktreeService{m: vs.m}).snapshot(ctx, current)
	if err != nil || snapshot != ev.Snapshot || current.Ref != ev.Ref {
		return errors.New("verification evidence is stale")
	}
	inputs, err := ps.dependencies(ctx, t, s)
	if err != nil || !maps.Equal(inputs, ev.Dependencies) {
		return errors.New("verification dependency evidence is stale")
	}
	return nil
}

func validateVerifiedAgainstArg(raw string, expected map[string]string) error {
	if raw == "" {
		return nil
	}
	provided := map[string]string{}
	if raw != "none" {
		for part := range strings.SplitSeq(raw, ",") {
			id, ref, found := strings.Cut(strings.TrimSpace(part), "=")
			if !found || !ValidID(id) || provided[id] != "" {
				return errors.New("invalid verified_against")
			}
			provided[id] = ref
		}
	}
	if !maps.Equal(provided, expected) {
		return errors.New("verified_against disagrees with observed dependencies")
	}
	return nil
}

func (vs verifyService) integrationTarget(ctx context.Context, t *Task, args map[string]any) (verifyTarget, error) {
	var result verifyTarget
	order, err := OrderStreams(t.Streams, true)
	if err != nil {
		return result, err
	}
	if len(order) == 0 {
		return result, errors.New("no planned streams for integration")
	}
	repo := vs.m.taskRepo(t)
	path, err := checkoutPath(repo, t.ID, "integration", "", 0)
	if err != nil {
		return result, err
	}
	if raw := argutil.Str(args, "integration_worktree", ""); raw != "" {
		rel, err := vs.m.store.relative(raw)
		if err != nil || filepath.Join(vs.m.store.root, rel) != path {
			return result, errors.New("integration must use its canonical checkout")
		}
	}
	wt := worktreeService{m: vs.m}
	c, err := wt.linked(ctx, repo, path)
	if err != nil {
		return result, err
	}
	if argutil.Str(args, "integration_ref", "") == "" || argutil.Str(args, "integration_ref", "") != c.Ref {
		return result, errors.New("integration_ref must equal the current bound branch and commit")
	}
	baseRef := t.Streams[order[0]].BaseRef
	if ref := argutil.Str(args, "base_ref", ""); ref != "" && ref != baseRef {
		return result, errors.New("integration base disagrees with stream plans")
	}
	baseBranch, base, err := ParseRefParts(baseRef)
	if err != nil {
		return result, err
	}
	if c.Detached || c.Branch == baseBranch {
		return result, errors.New("integration needs a separate branch")
	}
	if err := wt.clean(ctx, c, false); err != nil {
		return result, err
	}
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return result, err
	}
	ps := planService{m: vs.m}
	inputs := map[string]string{}
	memo := map[string]string{}
	for _, id := range order {
		s := t.Streams[id]
		ref, err := ps.checkedPass(ctx, t, s, memo)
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

func integrationPatch(ctx context.Context, c Checkout, base string, inputs map[string]string) error {
	commits := map[string]bool{base: true}
	patch := map[string]string{}
	args := []string{"rev-list", "--max-count=1025", "--reverse", "--topo-order", "--parents", c.Head, "^" + base}
	for _, ref := range inputs {
		_, sha, err := ParseRefParts(ref)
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

func (vs verifyService) joinCheck(ctx context.Context, t *Task, order []string, args map[string]any) (JoinCheckReport, error) {
	target, err := vs.integrationTarget(ctx, t, args)
	if err != nil {
		return JoinCheckReport{
			OK:             false,
			Action:         "join_check",
			Order:          order,
			Errors:         []string{err.Error()},
			LandingAllowed: false,
		}, nil
	}
	if argutil.Bool(args, "require_combined_verdict", false) {
		return JoinCheckReport{}, errors.New("combined independent verdict provenance is unavailable")
	}
	combined := ""
	wt := worktreeService{m: vs.m}
	for id, ev := range vs.m.store.state.Evidence {
		if ev.TaskID == t.ID && ev.StreamID == "_integration" && ev.Ref == target.Checkout.Ref && ev.BaseRef == target.BaseRef && ev.Passed && maps.Equal(ev.Dependencies, target.Inputs) {
			current, err := wt.snapshot(ctx, target.Checkout)
			if err != nil {
				return JoinCheckReport{}, err
			}
			if current == ev.Snapshot {
				combined = id
				break
			}
		}
	}
	independent := false
	return JoinCheckReport{
		OK:                           true,
		Action:                       "join_check",
		Order:                        order,
		IntegrationRef:               target.Checkout.Ref,
		VerifiedAgainst:              target.Inputs,
		CombinedMechanicalEvidenceID: &combined,
		IndependentVerification:      &independent,
		LandingAllowed:               false,
	}, nil
}
