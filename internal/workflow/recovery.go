package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

type recoveryService struct {
	m *Manager
}

func usedAttempts(history []RecoveryEvent) int {
	used := 0
	for _, e := range history {
		if e.Action == "begin" {
			used++
		}
	}
	return used
}

func buildLedgerView(l *RecoveryLedger, scope string) RecoveryView {
	out := RecoveryView{
		Initialized:     l != nil,
		StagnationLimit: StagnationLimit,
		Scopes:          map[string]RecoveryScopeView{},
		Storage:         "workflow-go-v1/state.json",
	}
	if l == nil {
		return out
	}
	limit := l.Limit
	out.Limit = &limit
	for id, history := range l.Scopes {
		if scope != "" && id != scope {
			continue
		}
		last := history[len(history)-1]
		used := usedAttempts(history)
		remaining := l.Limit - used
		row := RecoveryScopeView{
			State:         last.State,
			Reason:        last.Reason,
			Used:          used,
			Remaining:     remaining,
			Stagnation:    last.Stagnation,
			ReplanPending: last.ReplanPending || last.State == "replan",
			History:       history,
		}
		if last.State == "ready" && remaining > 0 {
			next := used + 1
			row.NextAttempt = &next
		}
		if last.State == "in_flight" {
			pending := last.Attempt
			row.PendingAttempt = &pending
		}
		if last.Action == "block" {
			seq := last.Sequence
			row.BlockSequence = &seq
		}
		out.Scopes[id] = row
	}
	return out
}

func (rs recoveryService) handle(args map[string]any) (RecoveryView, error) {
	tid := argutil.Str(args, "task_id", "")
	if !ValidID(tid) {
		return RecoveryView{}, errors.New("invalid recovery task_id")
	}
	act := actionArg(args, "status")
	scope := strings.TrimSpace(argutil.Str(args, "scope", ""))
	l := rs.m.store.state.Ledgers[tid]
	if act == "status" {
		if scope != "" && (l == nil || len(l.Scopes[scope]) == 0) {
			return RecoveryView{}, errors.New("unknown recovery scope")
		}
		return buildLedgerView(l, scope), nil
	}
	limit, err := argutil.ParseInt(args, "limit", 8, 1, 64)
	if err != nil {
		return RecoveryView{}, err
	}
	if l == nil {
		if act != "baseline" && act != "init" {
			return RecoveryView{}, errors.New("baseline this scope first")
		}
		if len(rs.m.store.state.Ledgers) >= MaxTasks {
			return RecoveryView{}, errors.New("ledger limit reached")
		}
		l = &RecoveryLedger{Limit: limit, Scopes: map[string][]RecoveryEvent{}}
	} else {
		if act == "init" {
			return RecoveryView{}, errors.New("ledger already initialized")
		}
		if args["limit"] != nil && l.Limit != limit {
			return RecoveryView{}, errors.New("ledger retry limit is immutable")
		}
	}
	if act != "init" {
		evidence := strings.TrimSpace(argutil.Str(args, "evidence", ""))
		if scope == "" || len(scope) > 80 || evidence == "" || len(evidence) > 4096 {
			return RecoveryView{}, errors.New("bounded scope and evidence required")
		}
		history := l.Scopes[scope]
		if len(history) == 0 && len(l.Scopes) >= MaxStreams {
			return RecoveryView{}, errors.New("ledger scope limit reached")
		}
		if l.Sequence >= 2048 {
			return RecoveryView{}, errors.New("ledger event limit reached")
		}
		e, err := recoveryTransition(args, act, history, l.Limit)
		if err != nil {
			return RecoveryView{}, err
		}
		l = &RecoveryLedger{Limit: l.Limit, Sequence: l.Sequence + 1, Scopes: maps.Clone(l.Scopes)}
		e.Sequence, e.At, e.Action, e.Evidence = l.Sequence, now(), act, evidence
		l.Scopes[scope] = append(slices.Clone(history), e)
	}
	rs.m.store.state.Ledgers[tid] = l
	if err := rs.m.persist(); err != nil {
		return RecoveryView{}, err
	}
	return buildLedgerView(l, scope), nil
}

func recoveryTransition(args map[string]any, act string, history []RecoveryEvent, limit int) (RecoveryEvent, error) {
	var last RecoveryEvent
	if len(history) > 0 {
		last = history[len(history)-1]
	}
	used := usedAttempts(history)
	e := RecoveryEvent{Stagnation: last.Stagnation, Assumption: argutil.Bool(args, "assumption", false)}
	withState := func(name, reason string) (RecoveryEvent, error) { e.State, e.Reason = name, reason; return e, nil }
	attempt, err := optionalBoundedInt(args, "attempt", 1, 64)
	if err != nil {
		return e, err
	}
	switch act {
	case "baseline", "reopen":
		if (act == "baseline" && last.State != "") || (act == "reopen" && last.State != "complete") {
			break
		}
		if err := failureFields(&e, args, act == "baseline" || !argutil.Bool(args, "incomparable", false)); err != nil {
			return e, err
		}
		e.Stagnation = 0
		if used == limit {
			return withState("stopped", "limit_reached")
		}
		if e.Assumption {
			return withState("replan", "assumption_invalidated")
		}
		if act == "reopen" {
			return withState("ready", "new_failure")
		}
		return withState("ready", "baseline")
	case "begin":
		if last.State != "ready" || used >= limit {
			break
		}
		kind := argutil.Str(args, "kind", "")
		if attempt != used+1 || (kind != "edit" && kind != "recheck") {
			return e, errors.New("begin requires the next attempt and kind edit or recheck")
		}
		e.Attempt, e.Kind = attempt, kind
		return withState("in_flight", "reserved")
	case "finish":
		if last.State != "in_flight" || attempt != last.Attempt {
			return e, errors.New("finish requires the pending attempt")
		}
		e.Attempt, e.Result = attempt, argutil.Str(args, "result", "")
		return finishAttempt(e, args, history, used == limit)
	case "strategy":
		if last.State != "change_strategy" {
			break
		}
		e.Stagnation = 0
		if last.ReplanPending {
			return withState("replan", "assumption_invalidated")
		}
		return withState("ready", "strategy_changed")
	case "assumption":
		if last.State == "ready" {
			return withState("replan", "assumption_invalidated")
		}
		if last.State == "change_strategy" {
			e.ReplanPending = true
			return withState(last.State, last.Reason)
		}
	case "replan":
		if last.State != "replan" {
			break
		}
		e.Stagnation = 0
		return withState("ready", "replanned")
	case "block":
		if last.State == "" || last.State == "stopped" || last.State == "complete" {
			break
		}
		e.ReplanPending = last.ReplanPending || last.State == "replan"
		if last.State == "in_flight" {
			e.Attempt = last.Attempt
		}
		return withState("stopped", "external_blocker")
	case "unblock":
		if last.Action != "block" {
			break
		}
		seq, err := optionalBoundedInt(args, "block_sequence", 1, 2048)
		if err != nil {
			return e, err
		}
		if seq != last.Sequence {
			return e, errors.New("unblock requires the active block_sequence")
		}
		previous := history[len(history)-2]
		e.Attempt, e.BlockSequence, e.ReplanPending = previous.Attempt, seq, previous.ReplanPending
		return withState(previous.State, previous.Reason)
	}
	return e, fmt.Errorf("%s unavailable while scope is %q", act, last.State)
}

func failureFields(e *RecoveryEvent, args map[string]any, comparable bool) error {
	failures, err := ParseListArg(args, "failures")
	if err != nil {
		return err
	}
	if len(failures) == 0 {
		return errors.New("observed failure IDs are required")
	}
	for _, f := range failures {
		if len(f) > 256 {
			return errors.New("failure ID too long")
		}
	}
	slices.Sort(failures)
	e.Failures, e.Comparable = slices.Compact(failures), comparable
	e.CheckSet = strings.TrimSpace(argutil.Str(args, "check_set", ""))
	if e.CheckSet == "" {
		e.CheckSet = "default"
	}
	if len(e.CheckSet) > 256 {
		return errors.New("check set too long")
	}
	b, _ := json.Marshal(e.Failures)
	sum := sha256.Sum256(b)
	e.Fingerprint = hex.EncodeToString(sum[:])
	return nil
}

func finishAttempt(e RecoveryEvent, args map[string]any, history []RecoveryEvent, exhausted bool) (RecoveryEvent, error) {
	key := strings.TrimSpace(argutil.Str(args, "progress_key", ""))
	proof := strings.TrimSpace(argutil.Str(args, "progress_evidence", ""))
	if (key == "") != (proof == "") || len(key) > 256 || len(proof) > 4096 {
		return e, errors.New("provide bounded progress_key and progress_evidence together")
	}
	if e.Result != "fail" && (args["failures"] != nil || argutil.Str(args, "failures_csv", "") != "" || key != "" || argutil.Str(args, "check_set", "") != "" || argutil.Bool(args, "incomparable", false)) {
		return e, errors.New("failure and progress fields require result=fail")
	}
	recurrence := false
	switch e.Result {
	case "pass":
		if e.Assumption {
			return e, errors.New("a passing attempt cannot invalidate an assumption")
		}
		e.State, e.Reason, e.Stagnation = "complete", "passed", 0
		return e, nil
	case "fail":
		if err := failureFields(&e, args, !argutil.Bool(args, "incomparable", false)); err != nil {
			return e, err
		}
		start := 0
		for i, old := range history {
			if old.Result == "pass" {
				start = i + 1
			}
		}
		best, same, replanned := 0, false, false
		for _, old := range history[start:] {
			if old.Comparable && old.CheckSet == e.CheckSet && (best == 0 || len(old.Failures) < best) {
				best = len(old.Failures)
			}
			same = same || old.Fingerprint == e.Fingerprint
			replanned = replanned || old.Action == "replan"
		}
		recurrence = same && replanned
		if e.Comparable && best > 0 && len(e.Failures) < best {
			e.Progress = append(e.Progress, "fewer_failures")
		}
		if key != "" {
			e.ProgressKey, e.ProgressEvidence = key, proof
			novel := true
			for _, old := range history {
				if old.ProgressKey == key || strings.Join(strings.Fields(old.ProgressEvidence), " ") == strings.Join(strings.Fields(proof), " ") {
					novel = false
					break
				}
			}
			if novel {
				e.Progress = append(e.Progress, "new_evidence")
			}
		}
	case "abandoned":
	default:
		return e, errors.New("finish result must be pass, fail, or abandoned")
	}
	e.State, e.Reason = "ready", "no_progress"
	e.Stagnation++
	if len(e.Progress) > 0 {
		e.Stagnation, e.Reason = 0, "progress"
	}
	switch {
	case recurrence:
		e.State, e.Reason = "stopped", "failure_recurred_after_replan"
	case exhausted:
		e.State, e.Reason = "stopped", "limit_reached"
	case e.Stagnation >= StagnationLimit:
		e.State, e.Reason, e.ReplanPending = "change_strategy", "stagnation", e.Assumption
	case e.Assumption:
		e.State, e.Reason = "replan", "assumption_invalidated"
	}
	return e, nil
}

// RecoverySummaryScope is a compact per-scope recovery snapshot for session_handoff.
type RecoverySummaryScope struct {
	State            string   `json:"state"`
	Reason           string   `json:"reason"`
	Used             int      `json:"used"`
	Remaining        int      `json:"remaining"`
	Stagnation       int      `json:"stagnation"`
	ReplanPending    bool     `json:"replan_pending,omitempty"`
	NextAttempt      *int     `json:"next_attempt,omitempty"`
	PendingAttempt   *int     `json:"pending_attempt,omitempty"`
	BlockSequence    *int     `json:"block_sequence,omitempty"`
	ProgressKey      string   `json:"progress_key,omitempty"`
	ProgressEvidence string   `json:"progress_evidence,omitempty"`
	Failures         []string `json:"failures,omitempty"`
}

// RecoveryLedgerSummary is a compact per-task recovery ledger snapshot for session_handoff.
type RecoveryLedgerSummary struct {
	TaskID          string                          `json:"task_id"`
	Limit           int                             `json:"limit"`
	StagnationLimit int                             `json:"stagnation_limit"`
	Scopes          map[string]RecoverySummaryScope `json:"scopes"`
}

// RecoverySnapshots returns active recovery ledger state for session_handoff.
// When filterTaskIDs is non-nil, only ledgers for those task IDs are included.
// When full is false, each scope is returned in compact form without full event history.
func (m *Manager) RecoverySnapshots(filterTaskIDs map[string]bool, full bool) any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.store == nil || len(m.store.state.Ledgers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(m.store.state.Ledgers))
	for tid, l := range m.store.state.Ledgers {
		if l == nil || len(l.Scopes) == 0 {
			continue
		}
		if filterTaskIDs != nil && !filterTaskIDs[tid] {
			continue
		}
		ids = append(ids, tid)
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	if full {
		out := make(map[string]RecoveryView, len(ids))
		for _, tid := range ids {
			out[tid] = buildLedgerView(m.store.state.Ledgers[tid], "")
		}
		return out
	}
	summaries := make([]RecoveryLedgerSummary, 0, len(ids))
	for _, tid := range ids {
		l := m.store.state.Ledgers[tid]
		view := buildLedgerView(l, "")
		scopes := make(map[string]RecoverySummaryScope, len(view.Scopes))
		for scope, row := range view.Scopes {
			item := RecoverySummaryScope{
				State:          row.State,
				Reason:         row.Reason,
				Used:           row.Used,
				Remaining:      row.Remaining,
				Stagnation:     row.Stagnation,
				ReplanPending:  row.ReplanPending,
				NextAttempt:    row.NextAttempt,
				PendingAttempt: row.PendingAttempt,
				BlockSequence:  row.BlockSequence,
			}
			var failuresDone, progressDone bool
			for i := len(row.History) - 1; i >= 0 && (!failuresDone || !progressDone); i-- {
				ev := row.History[i]
				if !failuresDone {
					if len(ev.Failures) > 0 {
						item.Failures = slices.Clone(ev.Failures)
						failuresDone = true
					} else if ev.Action == "finish" && ev.Result == "pass" {
						failuresDone = true
					}
				}
				if !progressDone && (ev.ProgressKey != "" || ev.ProgressEvidence != "") {
					item.ProgressKey = ev.ProgressKey
					item.ProgressEvidence = ev.ProgressEvidence
					progressDone = true
				}
			}
			scopes[scope] = item
		}
		summaries = append(summaries, RecoveryLedgerSummary{
			TaskID:          tid,
			Limit:           l.Limit,
			StagnationLimit: StagnationLimit,
			Scopes:          scopes,
		})
	}
	return summaries
}
