package teamboard

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// AnchorURI constants for canonical compact Team Board message references.
const anchorScheme = "board://"

// FormatAnchorURI builds a canonical compact message anchor URI: board://<board>/msg/<seq>.
func FormatAnchorURI(board string, seq int64) (string, error) {
	b := strings.TrimSpace(board)
	if !validBoardName.MatchString(b) {
		return "", fmt.Errorf("%w: invalid board name %q", ErrInvalidArgument, board)
	}
	if seq <= 0 {
		return "", fmt.Errorf("%w: seq must be positive", ErrInvalidArgument)
	}
	return fmt.Sprintf("%s%s/msg/%d", anchorScheme, b, seq), nil
}

// ParseAnchorURI parses board://<board>/msg/<seq> into board name and sequence number.
func ParseAnchorURI(uri string) (string, int64, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(uri), anchorScheme)
	if !ok {
		return "", 0, fmt.Errorf("%w: invalid anchor URI scheme", ErrInvalidArgument)
	}
	board, seqPart, ok := strings.Cut(rest, "/msg/")
	if !ok || !validBoardName.MatchString(board) {
		return "", 0, fmt.Errorf("%w: invalid anchor URI %q", ErrInvalidArgument, uri)
	}
	seq, err := strconv.ParseInt(seqPart, 10, 64)
	if err != nil || seq <= 0 {
		return "", 0, fmt.Errorf("%w: invalid anchor seq in %q", ErrInvalidArgument, uri)
	}
	return board, seq, nil
}

// QuestionStatus tracks lifecycle of an async non-blocking ask_user card.
type QuestionStatus string

const (
	QuestionPending  QuestionStatus = "pending"
	QuestionAnswered QuestionStatus = "answered"
	QuestionExpired  QuestionStatus = "expired"
)

// PendingQuestion represents an async non-blocking question persisted for operator reply.
type PendingQuestion struct {
	ID         string         `json:"id"`
	Board      string         `json:"board"`
	FromHandle string         `json:"from_handle"`
	Question   string         `json:"question"`
	Options    []string       `json:"options,omitempty"`
	Status     QuestionStatus `json:"status"`
	Answer     string         `json:"answer,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	AnsweredAt *time.Time     `json:"answered_at,omitempty"`
}

// AskUserResult is returned immediately by QuestionQueue.AskUser without blocking.
type AskUserResult struct {
	Status     string          `json:"status"`
	QuestionID string          `json:"question_id"`
	Question   PendingQuestion `json:"question"`
}

// QuestionQueue persists async non-blocking operator questions atomically on disk.
type QuestionQueue struct {
	mu       sync.Mutex
	filePath string
	now      func() time.Time
	items    []PendingQuestion
}

// NewQuestionQueue opens or initializes a persistent QuestionQueue under dir.
func NewQuestionQueue(dir string, now func() time.Time) (*QuestionQueue, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: question queue dir required", ErrInvalidArgument)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	q := &QuestionQueue{
		filePath: filepath.Join(dir, "pending_questions.json"),
		now:      now,
	}
	if data, err := os.ReadFile(q.filePath); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &q.items); err != nil {
			return nil, fmt.Errorf("parse pending questions: %w", err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return q, nil
}

func (q *QuestionQueue) saveLocked() error {
	data, err := json.MarshalIndent(q.items, "", "  ")
	if err != nil {
		return err
	}
	return safefs.WriteFileAtomic(q.filePath, data, 0o600)
}

// AskUser queues a question and immediately returns status="queued_async".
func (q *QuestionQueue) AskUser(board, fromHandle, question string, options []string) (AskUserResult, error) {
	board = strings.TrimSpace(board)
	if board == "" {
		board = DefaultBoardName
	}
	fromHandle = strings.TrimSpace(fromHandle)
	question = strings.TrimSpace(question)
	if fromHandle == "" || question == "" {
		return AskUserResult{}, fmt.Errorf("%w: from_handle and question are required", ErrInvalidArgument)
	}
	var rawID [8]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return AskUserResult{}, err
	}
	item := PendingQuestion{
		ID:         "q_" + hex.EncodeToString(rawID[:]),
		Board:      board,
		FromHandle: fromHandle,
		Question:   question,
		Options:    append([]string(nil), options...),
		Status:     QuestionPending,
		CreatedAt:  q.now(),
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, item)
	if err := q.saveLocked(); err != nil {
		return AskUserResult{}, err
	}
	return AskUserResult{Status: "queued_async", QuestionID: item.ID, Question: item}, nil
}

// AnswerQuestion resolves a pending question and persists the answer.
func (q *QuestionQueue) AnswerQuestion(id, answer string) (PendingQuestion, error) {
	id = strings.TrimSpace(id)
	answer = strings.TrimSpace(answer)
	if id == "" || answer == "" {
		return PendingQuestion{}, fmt.Errorf("%w: id and answer are required", ErrInvalidArgument)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].ID != id {
			continue
		}
		if q.items[i].Status != QuestionPending {
			return PendingQuestion{}, fmt.Errorf("%w: question %s is already %s", ErrInvalidArgument, id, q.items[i].Status)
		}
		ts := q.now()
		q.items[i].Status = QuestionAnswered
		q.items[i].Answer = answer
		q.items[i].AnsweredAt = &ts
		if err := q.saveLocked(); err != nil {
			return PendingQuestion{}, err
		}
		return q.items[i], nil
	}
	return PendingQuestion{}, fmt.Errorf("%w: question %s", ErrNotFound, id)
}

// ListQuestions returns questions filtered optionally by board and status.
func (q *QuestionQueue) ListQuestions(board string, status QuestionStatus) []PendingQuestion {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]PendingQuestion, 0, len(q.items))
	for _, item := range q.items {
		if board != "" && item.Board != board {
			continue
		}
		if status != "" && item.Status != status {
			continue
		}
		out = append(out, item)
	}
	return out
}

// TriggerClass defines the 5 zero-token local declarative trigger classes.
type TriggerClass string

const (
	TriggerMention       TriggerClass = "mention"
	TriggerKeywordRegex  TriggerClass = "keyword_regex"
	TriggerTaskLifecycle TriggerClass = "task_lifecycle"
	TriggerScheduleProbe TriggerClass = "schedule_probe"
	TriggerWebhook       TriggerClass = "webhook"
)

// TriggerRule defines one deterministic, zero-token local trigger rule.
type TriggerRule struct {
	ID       string       `json:"id"`
	Class    TriggerClass `json:"class"`
	Pattern  string       `json:"pattern"`
	Target   string       `json:"target"`
	Enabled  bool         `json:"enabled"`
	compiled *regexp.Regexp
}

// TriggerEvent represents an incoming local event evaluated against TriggerEngine.
type TriggerEvent struct {
	Class   TriggerClass
	Payload string
}

// TriggerEngine evaluates local declarative rules with zero LLM inference.
type TriggerEngine struct {
	mu    sync.RWMutex
	rules []TriggerRule
}

// NewTriggerEngine creates a TriggerEngine initialized with optional rules.
func NewTriggerEngine(rules ...TriggerRule) *TriggerEngine {
	e := &TriggerEngine{}
	for _, r := range rules {
		if r.Class == TriggerKeywordRegex && r.compiled == nil {
			if rx, err := regexp.Compile(r.Pattern); err == nil {
				r.compiled = rx
			}
		}
		e.rules = append(e.rules, r)
	}
	return e
}

// AddRule appends a rule to the engine.
func (e *TriggerEngine) AddRule(rule TriggerRule) error {
	if strings.TrimSpace(rule.ID) == "" || rule.Class == "" {
		return fmt.Errorf("%w: rule id and class are required", ErrInvalidArgument)
	}
	if rule.Class == TriggerKeywordRegex {
		rx, err := regexp.Compile(rule.Pattern)
		if err != nil {
			return fmt.Errorf("%w: invalid regex %q: %w", ErrInvalidArgument, rule.Pattern, err)
		}
		rule.compiled = rx
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules = append(e.rules, rule)
	return nil
}

// Evaluate returns all enabled rules matching evt deterministically.
func (e *TriggerEngine) Evaluate(evt TriggerEvent) []TriggerRule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var matched []TriggerRule
	for _, r := range e.rules {
		if !r.Enabled || r.Class != evt.Class {
			continue
		}
		switch r.Class {
		case TriggerMention:
			if r.Pattern != "" && strings.Contains(strings.ToLower(evt.Payload), "@"+strings.ToLower(strings.TrimPrefix(r.Pattern, "@"))) {
				matched = append(matched, r)
			}
		case TriggerKeywordRegex:
			rx := r.compiled
			if rx == nil {
				if compiled, err := regexp.Compile(r.Pattern); err == nil {
					rx = compiled
				}
			}
			if rx != nil && rx.MatchString(evt.Payload) {
				matched = append(matched, r)
			}
		case TriggerTaskLifecycle, TriggerScheduleProbe, TriggerWebhook:
			if r.Pattern == "" || r.Pattern == "*" || strings.EqualFold(strings.TrimSpace(evt.Payload), strings.TrimSpace(r.Pattern)) {
				matched = append(matched, r)
			}
		}
	}
	return matched
}

// RelayDecision is returned by RelayBreaker for automated multi-agent relay chains.
type RelayDecision string

const (
	RelayContinue    RelayDecision = "CONTINUE"
	RelayFinalize    RelayDecision = "FINALIZE"
	RelayTripBreaker RelayDecision = "TRIP_BREAKER"
)

// RelayBreaker enforces soft/hard relay limits (default 10 / 50) and detects
// state-hash oscillation when agents repeatedly dispatch identical payloads.
type RelayBreaker struct {
	mu           sync.Mutex
	softLimit    int
	hardLimit    int
	steps        int
	recentHashes []string
}

// NewRelayBreaker constructs a RelayBreaker with defaults (10 soft, 50 hard).
func NewRelayBreaker(softLimit, hardLimit int) *RelayBreaker {
	if softLimit <= 0 {
		softLimit = 10
	}
	if hardLimit <= 0 {
		hardLimit = 50
	}
	if softLimit > hardLimit {
		softLimit = hardLimit
	}
	return &RelayBreaker{softLimit: softLimit, hardLimit: hardLimit}
}

// RecordStep records one relay step and returns CONTINUE, FINALIZE (at soft limit),
// or TRIP_BREAKER (at hard limit or repeated identical state hash).
func (b *RelayBreaker) RecordStep(dispatchSignature string) (RelayDecision, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.steps++
	sum := sha256.Sum256([]byte(strings.TrimSpace(dispatchSignature)))
	h := hex.EncodeToString(sum[:8])
	b.recentHashes = append(b.recentHashes, h)
	if len(b.recentHashes) > 6 {
		b.recentHashes = b.recentHashes[len(b.recentHashes)-6:]
	}
	if b.steps >= b.hardLimit {
		return RelayTripBreaker, b.steps
	}
	// Detect consecutive identical dispatch or 2-step oscillation (A -> B -> A -> B).
	n := len(b.recentHashes)
	if n >= 2 && b.recentHashes[n-1] == b.recentHashes[n-2] {
		return RelayTripBreaker, b.steps
	}
	if n >= 4 && b.recentHashes[n-1] == b.recentHashes[n-3] && b.recentHashes[n-2] == b.recentHashes[n-4] {
		return RelayTripBreaker, b.steps
	}
	if b.steps >= b.softLimit {
		return RelayFinalize, b.steps
	}
	return RelayContinue, b.steps
}

// BoardMode controls optional human message routing on a board.
type BoardMode string

const (
	BoardModeP2P          BoardMode = "p2p"
	BoardModeLockedMaster BoardMode = "locked_master"
)

// BoardModeConfig configures optional Locked Master routing while keeping P2P default.
type BoardModeConfig struct {
	Mode             BoardMode `json:"mode"`
	MasterHandle     string    `json:"master_handle,omitempty"`
	OrchestratorOnly bool      `json:"orchestrator_only,omitempty"`
}

// RouteHumanMessage returns the target handle for a human board message:
// explicit @mention always wins; unmentioned messages route to MasterHandle only in locked_master mode.
func RouteHumanMessage(cfg BoardModeConfig, body string) string {
	for _, tok := range strings.Fields(body) {
		if strings.HasPrefix(tok, "@") && len(tok) > 1 {
			clean := strings.TrimRight(tok[1:], ",.:;!?")
			if clean != "" {
				return clean
			}
		}
	}
	if cfg.Mode == BoardModeLockedMaster && strings.TrimSpace(cfg.MasterHandle) != "" {
		return strings.TrimSpace(cfg.MasterHandle)
	}
	return ""
}

// PolicySentinel generates and verifies rotating policy-ack-<hex> tokens.
type PolicySentinel struct {
	mu     sync.RWMutex
	tokens map[string]string // board -> active token
	acked  map[string]bool   // board + "\x00" + participantID -> acked
}

// NewPolicySentinel creates a PolicySentinel registry.
func NewPolicySentinel() *PolicySentinel {
	return &PolicySentinel{
		tokens: make(map[string]string),
		acked:  make(map[string]bool),
	}
}

// RotateToken generates a new policy-ack-<hex> token for board and clears prior acks.
func (p *PolicySentinel) RotateToken(board string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := "policy-ack-" + hex.EncodeToString(raw[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens[board] = tok
	prefix := board + "\x00"
	for k := range p.acked {
		if strings.HasPrefix(k, prefix) {
			delete(p.acked, k)
		}
	}
	return tok, nil
}

// Acknowledge verifies suppliedToken in constant time and records participant acknowledgement.
func (p *PolicySentinel) Acknowledge(board, participantID, suppliedToken string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	expected, ok := p.tokens[board]
	if !ok || expected == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(strings.TrimSpace(suppliedToken))) != 1 {
		return false
	}
	p.acked[board+"\x00"+participantID] = true
	return true
}

// IsAcknowledged reports whether participantID has acknowledged the current board policy token.
func (p *PolicySentinel) IsAcknowledged(board, participantID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.acked[board+"\x00"+participantID]
}
