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
)

const stagnationLimit = 2

type ledger struct {
	Limit    int                        `json:"limit"`
	Sequence int                        `json:"sequence"`
	Scopes   map[string][]recoveryEvent `json:"scopes"`
}

type recoveryEvent struct {
	Sequence         int      `json:"sequence"`
	At               string   `json:"recorded_at"`
	Action           string   `json:"action"`
	Evidence         string   `json:"evidence"`
	State            string   `json:"state"`
	Reason           string   `json:"reason"`
	Stagnation       int      `json:"stagnation"`
	Attempt          int      `json:"attempt,omitempty"`
	Kind             string   `json:"kind,omitempty"`
	Result           string   `json:"result,omitempty"`
	Failures         []string `json:"failures,omitempty"`
	Fingerprint      string   `json:"fingerprint,omitempty"`
	CheckSet         string   `json:"check_set,omitempty"`
	Comparable       bool     `json:"comparable"`
	Assumption       bool     `json:"assumption"`
	ReplanPending    bool     `json:"replan_pending"`
	BlockSequence    int      `json:"block_sequence,omitempty"`
	ProgressKey      string   `json:"progress_key,omitempty"`
	ProgressEvidence string   `json:"progress_evidence,omitempty"`
	Progress         []string `json:"progress,omitempty"`
}

func usedAttempts(history []recoveryEvent) int {
	used := 0
	for _, e := range history {
		if e.Action == "begin" {
			used++
		}
	}
	return used
}

func ledgerView(l *ledger, scope string) record {
	out := record{"initialized": l != nil, "limit": nil, "stagnation_limit": stagnationLimit, "scopes": map[string]record{}, "storage": "workflow-go-v1/state.json"}
	if l == nil {
		return out
	}
	out["limit"] = l.Limit
	scopes := out["scopes"].(map[string]record)
	for id, history := range l.Scopes {
		if scope != "" && id != scope {
			continue
		}
		last := history[len(history)-1]
		used := usedAttempts(history)
		remaining := l.Limit - used
		row := record{"state": last.State, "reason": last.Reason, "used": used, "remaining": remaining, "stagnation": last.Stagnation,
			"replan_pending": last.ReplanPending || last.State == "replan", "next_attempt": nil, "pending_attempt": nil, "block_sequence": nil, "history": history}
		if last.State == "ready" && remaining > 0 {
			row["next_attempt"] = used + 1
		}
		if last.State == "in_flight" {
			row["pending_attempt"] = last.Attempt
		}
		if last.Action == "block" {
			row["block_sequence"] = last.Sequence
		}
		scopes[id] = row
	}
	return out
}

func (m *Manager) recovery(args record) (any, error) {
	tid := str(args, "task_id")
	if !validID(tid) {
		return nil, errors.New("invalid recovery task_id")
	}
	act := action(args, "status")
	scope := strings.TrimSpace(str(args, "scope"))
	l := m.state.Ledgers[tid]
	if act == "status" {
		if scope != "" && (l == nil || len(l.Scopes[scope]) == 0) {
			return nil, errors.New("unknown recovery scope")
		}
		return ledgerView(l, scope), nil
	}
	limit, err := integer(args, "limit", 8, 1, 64)
	if err != nil {
		return nil, err
	}
	if l == nil {
		if act != "baseline" && act != "init" {
			return nil, errors.New("baseline this scope first")
		}
		if len(m.state.Ledgers) >= maxTasks {
			return nil, errors.New("ledger limit reached")
		}
		l = &ledger{Limit: limit, Scopes: map[string][]recoveryEvent{}}
	} else {
		if act == "init" {
			return nil, errors.New("ledger already initialized")
		}
		if args["limit"] != nil && l.Limit != limit {
			return nil, errors.New("ledger retry limit is immutable")
		}
	}
	if act != "init" {
		evidence := strings.TrimSpace(str(args, "evidence"))
		if scope == "" || len(scope) > 80 || evidence == "" || len(evidence) > 4096 {
			return nil, errors.New("bounded scope and evidence required")
		}
		history := l.Scopes[scope]
		if len(history) == 0 && len(l.Scopes) >= maxStreams {
			return nil, errors.New("ledger scope limit reached")
		}
		if l.Sequence >= 2048 {
			return nil, errors.New("ledger event limit reached")
		}
		e, err := recoveryTransition(args, act, history, l.Limit)
		if err != nil {
			return nil, err
		}
		l = &ledger{Limit: l.Limit, Sequence: l.Sequence + 1, Scopes: maps.Clone(l.Scopes)}
		e.Sequence, e.At, e.Action, e.Evidence = l.Sequence, now(), act, evidence
		l.Scopes[scope] = append(slices.Clone(history), e)
	}
	m.state.Ledgers[tid] = l
	if err := m.persist(); err != nil {
		return nil, err
	}
	return ledgerView(l, scope), nil
}

func recoveryTransition(args record, act string, history []recoveryEvent, limit int) (recoveryEvent, error) {
	var last recoveryEvent
	if len(history) > 0 {
		last = history[len(history)-1]
	}
	used := usedAttempts(history)
	e := recoveryEvent{Stagnation: last.Stagnation, Assumption: flag(args, "assumption")}
	state := func(name, reason string) (recoveryEvent, error) { e.State, e.Reason = name, reason; return e, nil }
	attempt, err := integer(args, "attempt", 0, 1, 64)
	if err != nil {
		return e, err
	}
	switch act {
	case "baseline", "reopen":
		if (act == "baseline" && last.State != "") || (act == "reopen" && last.State != "complete") {
			break
		}
		if err := failureFields(&e, args, act == "baseline" || !flag(args, "incomparable")); err != nil {
			return e, err
		}
		e.Stagnation = 0
		if used == limit {
			return state("stopped", "limit_reached")
		}
		if e.Assumption {
			return state("replan", "assumption_invalidated")
		}
		if act == "reopen" {
			return state("ready", "new_failure")
		}
		return state("ready", "baseline")
	case "begin":
		if last.State != "ready" || used >= limit {
			break
		}
		kind := str(args, "kind")
		if attempt != used+1 || (kind != "edit" && kind != "recheck") {
			return e, errors.New("begin requires the next attempt and kind edit or recheck")
		}
		e.Attempt, e.Kind = attempt, kind
		return state("in_flight", "reserved")
	case "finish":
		if last.State != "in_flight" || attempt != last.Attempt {
			return e, errors.New("finish requires the pending attempt")
		}
		e.Attempt, e.Result = attempt, str(args, "result")
		return finishAttempt(e, args, history, used == limit)
	case "strategy":
		if last.State != "change_strategy" {
			break
		}
		e.Stagnation = 0
		if last.ReplanPending {
			return state("replan", "assumption_invalidated")
		}
		return state("ready", "strategy_changed")
	case "assumption":
		if last.State == "ready" {
			return state("replan", "assumption_invalidated")
		}
		if last.State == "change_strategy" {
			e.ReplanPending = true
			return state(last.State, last.Reason)
		}
	case "replan":
		if last.State != "replan" {
			break
		}
		e.Stagnation = 0
		return state("ready", "replanned")
	case "block":
		if last.State == "" || last.State == "stopped" || last.State == "complete" {
			break
		}
		e.ReplanPending = last.ReplanPending || last.State == "replan"
		if last.State == "in_flight" {
			e.Attempt = last.Attempt
		}
		return state("stopped", "external_blocker")
	case "unblock":
		if last.Action != "block" {
			break
		}
		seq, err := integer(args, "block_sequence", 0, 1, 2048)
		if err != nil {
			return e, err
		}
		if seq != last.Sequence {
			return e, errors.New("unblock requires the active block_sequence")
		}
		previous := history[len(history)-2]
		e.Attempt, e.BlockSequence, e.ReplanPending = previous.Attempt, seq, previous.ReplanPending
		return state(previous.State, previous.Reason)
	}
	return e, fmt.Errorf("%s unavailable while scope is %q", act, last.State)
}

func failureFields(e *recoveryEvent, args record, comparable bool) error {
	failures, err := listArg(args, "failures")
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
	e.CheckSet = strings.TrimSpace(str(args, "check_set"))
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

func finishAttempt(e recoveryEvent, args record, history []recoveryEvent, exhausted bool) (recoveryEvent, error) {
	key, proof := strings.TrimSpace(str(args, "progress_key")), strings.TrimSpace(str(args, "progress_evidence"))
	if (key == "") != (proof == "") || len(key) > 256 || len(proof) > 4096 {
		return e, errors.New("provide bounded progress_key and progress_evidence together")
	}
	if e.Result != "fail" && (args["failures"] != nil || str(args, "failures_csv") != "" || key != "" || str(args, "check_set") != "" || flag(args, "incomparable")) {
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
		if err := failureFields(&e, args, !flag(args, "incomparable")); err != nil {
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
	case e.Stagnation >= stagnationLimit:
		e.State, e.Reason, e.ReplanPending = "change_strategy", "stagnation", e.Assumption
	case e.Assumption:
		e.State, e.Reason = "replan", "assumption_invalidated"
	}
	return e, nil
}
