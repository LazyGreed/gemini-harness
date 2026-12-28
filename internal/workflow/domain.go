package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

// Runner executes an explicit operator command inside the server's sandbox. It
// must terminate the whole process tree on cancellation and return an error on
// cancellation or nonzero exit. Bind the workspace read-only, hide private and
// control-plane state, and give workers write access only to worktree files.
// Keep shared Git metadata read-only and disable networking and credentials.
// Read-only checks receive no writable checkout mount.
type Runner func(ctx context.Context, worktree, command string, readOnly bool) (any, error)

const (
	// StateDir is the workspace-relative directory holding Go workflow state and lock files.
	StateDir = ".harness/state/workflow-go-v1"

	stateVersion       = 1
	MaxStateBytes      = 32 << 20
	MaxTextBytes       = 64 << 10
	MaxTasks           = 512
	MaxStreams         = 64
	MaxEvents          = 4096
	MaxWorkers         = 4
	MaxPendingSessions = 128
	MaxRunnerResult    = 8192
	MaxReasonBytes     = 1024
	StagnationLimit    = 2
	// A terminal session can add a second copy of its bound ref (bounded by
	// the request size), a result, and up to two bounded transition events.
	MaxStoredStateBytes = MaxStateBytes + MaxPendingSessions*(2*MaxTextBytes+(32<<10))
)

var (
	// ErrManagerStopped indicates the workflow manager has been stopped or closed.
	ErrManagerStopped = errors.New("workflow manager stopped")
	// ErrStateCapacity indicates persisted workflow state would exceed configured bounds.
	ErrStateCapacity = errors.New("workflow state capacity exceeded")
)

var safeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}$`)

// ValidID reports whether s is a bounded, path-safe identifier.
func ValidID(s string) bool {
	return safeID.MatchString(s) && !strings.Contains(s, "..")
}

// AdaptivePath identifies the Quintet workflow verification path for a task graph.
type AdaptivePath string

const (
	AdaptivePathSingleStreamFast    AdaptivePath = "single_stream_fast"
	AdaptivePathIndependentParallel AdaptivePath = "independent_parallel"
	AdaptivePathPromotedDAG         AdaptivePath = "promoted_dag"
)

// TaskStatus represents the lifecycle state of a Task.
type TaskStatus string

const (
	TaskPending    TaskStatus = "pending"
	TaskActive     TaskStatus = "active"
	TaskInProgress TaskStatus = "in_progress"
	TaskBlocked    TaskStatus = "blocked"
	TaskDone       TaskStatus = "done"
	TaskCancelled  TaskStatus = "cancelled"
)

// Valid reports whether s is a recognized task lifecycle status.
func (s TaskStatus) Valid() bool {
	switch s {
	case TaskPending, TaskActive, TaskInProgress, TaskBlocked, TaskDone, TaskCancelled:
		return true
	default:
		return false
	}
}

// IsClosed reports whether the task is in a terminal state.
func (s TaskStatus) IsClosed() bool {
	return s == TaskDone || s == TaskCancelled
}

// SessionStatus represents the lifecycle state of a worker or handoff Session.
type SessionStatus string

const (
	SessionQueued           SessionStatus = "queued"
	SessionRunning          SessionStatus = "running"
	SessionCancelling       SessionStatus = "cancelling"
	SessionAwaitingHandoff  SessionStatus = "awaiting_handoff"
	SessionCancelled        SessionStatus = "cancelled"
	SessionSucceeded        SessionStatus = "succeeded"
	SessionFailed           SessionStatus = "failed"
	SessionTimedOut         SessionStatus = "timed_out"
	SessionBlocked          SessionStatus = "blocked"
	SessionInterrupted      SessionStatus = "interrupted"
	SessionReportedComplete SessionStatus = "reported_complete"
	SessionReportedFailed   SessionStatus = "reported_failed"
)

// IsOpen reports whether the session is still active or awaiting completion.
func (s SessionStatus) IsOpen() bool {
	switch s {
	case SessionQueued, SessionRunning, SessionCancelling, SessionAwaitingHandoff:
		return true
	default:
		return false
	}
}

// IsSessionOpen reports whether status string represents an open session.
func IsSessionOpen(status string) bool {
	return SessionStatus(status).IsOpen()
}

// Project represents a registered workspace project directory or imported repository.
type Project struct {
	ID          string `json:"project_id"`
	Name        string `json:"name"`
	Root        string `json:"root_path"`
	Description string `json:"description,omitempty"`
	RepoURL     string `json:"repo_url,omitempty"`
}

// TaskCheckpoint captures an operator-recorded checkpoint on a Task.
type TaskCheckpoint struct {
	ID        string         `json:"checkpoint_id"`
	TaskID    string         `json:"task_id"`
	Label     string         `json:"label"`
	GitRef    string         `json:"git_ref"`
	State     map[string]any `json:"state"`
	CreatedAt string         `json:"created_at"`
}

// Task represents a workflow task aggregate with checkpoints and planned streams.
type Task struct {
	ID          string             `json:"task_id"`
	SessionID   string             `json:"session_id"`
	ProjectID   string             `json:"project_id,omitempty"`
	Root        string             `json:"root_path"`
	Title       string             `json:"title"`
	Status      string             `json:"status"`
	Goal        string             `json:"goal,omitempty"`
	Metadata    map[string]any     `json:"metadata,omitempty"`
	Checkpoints []TaskCheckpoint   `json:"checkpoints,omitempty"`
	Streams     map[string]*Stream `json:"streams"`
}

// Stream represents a planned unit of work bound to a worktree, branch, and ownership globs.
type Stream struct {
	ID          string   `json:"stream_id"`
	TaskID      string   `json:"task_id"`
	Worktree    string   `json:"worktree_path"`
	Branch      string   `json:"branch"`
	InitialRef  string   `json:"initial_ref"`
	BaseRef     string   `json:"base_ref"`
	Writes      []string `json:"write_globs"`
	Reads       []string `json:"read_globs"`
	Depends     []string `json:"depends"`
	ReadDepends []string `json:"read_depends"`
	Verdict     *Verdict `json:"verdict,omitempty"`
}

// HandoffBrief captures a structured worker/chat handoff brief.
type HandoffBrief struct {
	Goal               string   `json:"goal,omitempty"`
	Scope              []string `json:"scope,omitempty"`
	Forbidden          []string `json:"forbidden,omitempty"`
	AcceptanceCommands []string `json:"acceptance_commands,omitempty"`
}

// Session represents a scheduled worker command or external chat handoff session.
type Session struct {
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
	Brief       *HandoffBrief     `json:"brief,omitempty"`
	Timeout     int               `json:"timeout_sec,omitempty"`
	Kind        string            `json:"kind"`
	Status      string            `json:"status"`
	Reason      string            `json:"reason,omitempty"`
	Result      any               `json:"result,omitempty"`
	ObservedRef string            `json:"observed_ref,omitempty"`
	Created     uint64            `json:"created_cursor"`
	Updated     uint64            `json:"updated_cursor"`
}

// Event records a cursor-indexed session state transition.
type Event struct {
	Cursor    uint64 `json:"cursor"`
	TaskID    string `json:"task_id"`
	StreamID  string `json:"stream_id"`
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	At        string `json:"at"`
}

// VerificationCheck records the result of a single read-only verification command.
type VerificationCheck struct {
	Command string `json:"command"`
	Passed  bool   `json:"passed"`
	Result  any    `json:"result"`
	Error   string `json:"error,omitempty"`
}

// OmittedResult represents a runner output omitted for exceeding JSON size bounds.
type OmittedResult struct {
	Omitted bool   `json:"omitted"`
	Reason  string `json:"reason"`
}

// Evidence records mechanical verification checks bound to a revision and snapshot.
type Evidence struct {
	ID           string              `json:"mechanical_evidence_id"`
	TaskID       string              `json:"task_id"`
	StreamID     string              `json:"stream_id"`
	Worktree     string              `json:"worktree_path"`
	Ref          string              `json:"ref"`
	BaseRef      string              `json:"base_ref"`
	Dependencies map[string]string   `json:"verified_against"`
	Snapshot     string              `json:"snapshot_sha256"`
	Passed       bool                `json:"passed"`
	Status       string              `json:"status"`
	Checks       []VerificationCheck `json:"checks"`
	Error        string              `json:"error,omitempty"`
	Independent  bool                `json:"independent_verification"`
}

// Verdict records a stream review verdict bound to mechanical and optional GUI evidence.
type Verdict struct {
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

// Checkout describes an observed Git primary or linked worktree checkout.
type Checkout struct {
	Path     string `json:"worktree"`
	Branch   string `json:"branch,omitempty"`
	Head     string `json:"head"`
	Ref      string `json:"ref,omitempty"`
	Detached bool   `json:"detached"`
	Primary  bool   `json:"is_primary"`
	Prunable bool   `json:"prunable"`
	Common   string `json:"common_dir,omitempty"`
	Admin    string `json:"git_dir,omitempty"`
}

// RecoveryLedger holds per-scope retry and stagnation tracking for a task.
type RecoveryLedger struct {
	Limit    int                        `json:"limit"`
	Sequence int                        `json:"sequence"`
	Scopes   map[string][]RecoveryEvent `json:"scopes"`
}

// RecoveryEvent records a single transition in a recovery ledger scope.
type RecoveryEvent struct {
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

// State is the root persisted workflow store aggregate.
type State struct {
	Version  int                        `json:"version"`
	Projects map[string]*Project        `json:"projects"`
	Tasks    map[string]*Task           `json:"tasks"`
	Sessions map[string]*Session        `json:"sessions"`
	Evidence map[string]*Evidence       `json:"evidence"`
	Ledgers  map[string]*RecoveryLedger `json:"ledgers"`
	Cursor   uint64                     `json:"cursor"`
	Events   []Event                    `json:"events"`
}

// StateStats reports persisted and reserved state byte accounting.
type StateStats struct {
	CommittedBytes int
	ReservedBytes  int
	MaxStateBytes  int
	MaxStoredBytes int
}

// Option configures Manager initialization.
type Option func(*managerConfig)

type managerConfig struct {
	maxStateBytes   int
	maxStoredBytes  int
	homeDir         string
	quarantineStore *quarantine.Store
}

// WithStateLimits configures custom normal and terminal persistence capacity bounds in bytes.
func WithStateLimits(maxStateBytes, maxStoredBytes int) Option {
	return func(cfg *managerConfig) {
		if maxStateBytes > 0 {
			cfg.maxStateBytes = maxStateBytes
		}
		if maxStoredBytes > 0 {
			cfg.maxStoredBytes = maxStoredBytes
		}
	}
}

// WithHomeDir overrides the user home directory used for global skill discovery.
func WithHomeDir(dir string) Option {
	return func(cfg *managerConfig) {
		cfg.homeDir = strings.TrimSpace(dir)
	}
}

// WithQuarantineStore configures the RFC-0010 contract quarantine store used to
// pin and enforce discovered skill contracts.
func WithQuarantineStore(store *quarantine.Store) Option {
	return func(cfg *managerConfig) {
		cfg.quarantineStore = store
	}
}

// --- Typed tool response DTOs ---

type ProjectListReport struct {
	OK       bool       `json:"ok"`
	Projects []*Project `json:"projects"`
	Count    int        `json:"count"`
}

type ProjectResult struct {
	OK      bool     `json:"ok"`
	Project *Project `json:"project"`
}

type ProjectDeleteResult struct {
	OK        bool   `json:"ok"`
	ProjectID string `json:"project_id"`
}

type ProjectRefreshResult struct {
	OK             bool     `json:"ok"`
	Project        *Project `json:"project"`
	Branch         string   `json:"branch"`
	PreviousCommit string   `json:"previous_commit"`
	Commit         string   `json:"commit"`
	Updated        bool     `json:"updated"`
}

type TaskListReport struct {
	OK    bool    `json:"ok"`
	Tasks []*Task `json:"tasks"`
	Count int     `json:"count"`
}

type TaskResult struct {
	OK   bool  `json:"ok"`
	Task *Task `json:"task"`
}

type TaskGetResult struct {
	OK          bool             `json:"ok"`
	Task        *Task            `json:"task"`
	Checkpoints []TaskCheckpoint `json:"checkpoints"`
}

type CheckpointListReport struct {
	OK          bool             `json:"ok"`
	Checkpoints []TaskCheckpoint `json:"checkpoints"`
	Count       int              `json:"count"`
}

type CheckpointResult struct {
	OK         bool           `json:"ok"`
	Checkpoint TaskCheckpoint `json:"checkpoint"`
}

type SessionScheduleResult struct {
	OK                      bool     `json:"ok"`
	Session                 *Session `json:"session"`
	Cursor                  uint64   `json:"cursor"`
	IndependentVerification bool     `json:"independent_verification"`
}

type SessionResult struct {
	OK                      bool     `json:"ok"`
	Session                 *Session `json:"session"`
	IndependentVerification *bool    `json:"independent_verification,omitempty"`
}

type PollReport struct {
	OK               bool     `json:"ok"`
	Cursor           uint64   `json:"cursor"`
	LatestCursor     uint64   `json:"latest_cursor"`
	Events           []Event  `json:"events"`
	HasMore          bool     `json:"has_more"`
	HistoryTruncated bool     `json:"history_truncated"`
	Session          *Session `json:"session,omitempty"`
}

type WorktreeListReport struct {
	OK        bool       `json:"ok"`
	Action    string     `json:"action"`
	Repo      string     `json:"repo"`
	Worktrees []Checkout `json:"worktrees"`
	Count     int        `json:"count"`
}

type WorktreeResult struct {
	OK        bool   `json:"ok"`
	Action    string `json:"action"`
	Worktree  string `json:"worktree"`
	Branch    string `json:"branch"`
	Head      string `json:"head"`
	Ref       string `json:"ref"`
	Detached  bool   `json:"detached"`
	CommonDir string `json:"common_dir"`
	GitDir    string `json:"git_dir"`
}

type WorktreeRemoveResult struct {
	OK      bool   `json:"ok"`
	Action  string `json:"action"`
	Removed string `json:"removed"`
	Branch  string `json:"branch"`
	Head    string `json:"head"`
	Forced  bool   `json:"forced"`
}

type ContextDocument struct {
	Source  string `json:"source"`
	Content string `json:"content,omitempty"`
}

// EffectiveContext holds resolved guidance documents together with their
// deterministic precedence order (AGENTS.md > GEMINI.md > CLAUDE.md) and
// precedence-ordered merged content.
type EffectiveContext struct {
	PrecedenceOrder []string
	Documents       map[string]ContextDocument
	MergedContent   string
}

func (ec EffectiveContext) MarshalJSON() ([]byte, error) {
	order := ec.PrecedenceOrder
	if len(order) == 0 {
		order = slices.Clone(guidanceFilenames)
	}
	out := make(map[string]any, len(ec.Documents)+2)
	out["precedence_order"] = order
	for _, name := range order {
		if doc, ok := ec.Documents[name]; ok {
			out[name] = doc
		}
	}
	for name, doc := range ec.Documents {
		if _, exists := out[name]; !exists {
			out[name] = doc
		}
	}
	if ec.MergedContent != "" {
		out["merged_content"] = ec.MergedContent
	}
	return json.Marshal(out)
}

func (ec *EffectiveContext) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	ec.PrecedenceOrder = nil
	ec.Documents = map[string]ContextDocument{}
	ec.MergedContent = ""
	for k, v := range raw {
		switch k {
		case "precedence_order":
			if err := json.Unmarshal(v, &ec.PrecedenceOrder); err != nil {
				return err
			}
		case "merged_content":
			if err := json.Unmarshal(v, &ec.MergedContent); err != nil {
				return err
			}
		default:
			var doc ContextDocument
			if err := json.Unmarshal(v, &doc); err != nil {
				return err
			}
			ec.Documents[k] = doc
		}
	}
	return nil
}

type ActiveTaskSummary struct {
	TaskID    string `json:"task_id"`
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	ProjectID string `json:"project_id"`
}

type BootstrapStateSummary struct {
	Projects    []*Project          `json:"projects"`
	ActiveTasks []ActiveTaskSummary `json:"active_tasks"`
	Cursor      uint64              `json:"cursor"`
}

type NestedGuidanceDocument struct {
	Dir             string `json:"dir"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	Scope           string `json:"scope"`
	Carrier         string `json:"carrier,omitempty"`
	UntrustedSource bool   `json:"untrusted_source,omitempty"`
	SizeBytes       int    `json:"size_bytes,omitempty"`
	Content         string `json:"content,omitempty"`
}

type BootstrapReport struct {
	OK                bool                     `json:"ok"`
	WorkspaceRoot     string                   `json:"workspace_root"`
	ProjectID         string                   `json:"project_id"`
	ProjectDir        string                   `json:"project_dir"`
	EffectiveContext  EffectiveContext         `json:"effective_context"`
	NestedGuidance    []NestedGuidanceDocument `json:"nested_guidance,omitempty"`
	PathGuidance      []NestedGuidanceDocument `json:"path_guidance,omitempty"`
	State             BootstrapStateSummary    `json:"state"`
	Skills            []SkillSummary           `json:"skills,omitempty"`
	SkillCount        int                      `json:"skill_count,omitempty"`
	LegacyQuarantined []string                 `json:"legacy_quarantined"`
}

type SkillFrontmatter struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

type SkillSummary struct {
	Name               string                   `json:"name"`
	DirName            string                   `json:"dir_name"`
	Description        string                   `json:"description"`
	Scope              string                   `json:"scope"`
	Source             string                   `json:"source,omitempty"`
	Path               string                   `json:"path"`
	Frontmatter        *SkillFrontmatter        `json:"frontmatter,omitempty"`
	OverridesWorkspace *bool                    `json:"overrides_workspace,omitempty"`
	QuarantineState    quarantine.ApprovalState `json:"quarantine_state,omitempty"`
}

type InvalidSkill struct {
	DirName string `json:"dir_name"`
	Scope   string `json:"scope"`
	Source  string `json:"source,omitempty"`
	Path    string `json:"path"`
	Error   string `json:"error"`
}

type SkillListReport struct {
	Skills           []SkillSummary `json:"skills"`
	Count            int            `json:"count"`
	WorkspaceCount   int            `json:"workspace_count"`
	ProjectCount     int            `json:"project_count"`
	UserCount        int            `json:"user_count"`
	PackageCount     int            `json:"package_count"`
	QuarantinedCount int            `json:"quarantined_count,omitempty"`
	Warnings         []string       `json:"warnings,omitempty"`
	InvalidSkills    []InvalidSkill `json:"invalid_skills,omitempty"`
}

// SkillQuarantineStatusReport summarizes read-only skill contract pin status.
type SkillQuarantineStatusReport struct {
	Enabled          bool                     `json:"enabled"`
	Count            int                      `json:"count"`
	QuarantinedCount int                      `json:"quarantined_count"`
	Pins             []quarantine.ContractPin `json:"pins,omitempty"`
}

type SkillDetail struct {
	Name            string           `json:"name"`
	DirName         string           `json:"dir_name"`
	Description     string           `json:"description"`
	Scope           string           `json:"scope"`
	Source          string           `json:"source,omitempty"`
	Carrier         string           `json:"carrier,omitempty"`
	UntrustedSource bool             `json:"untrusted_source,omitempty"`
	Path            string           `json:"path"`
	Frontmatter     SkillFrontmatter `json:"frontmatter"`
	Content         string           `json:"content"`
	References      []string         `json:"references,omitempty"`
	Warnings        []string         `json:"warnings,omitempty"`
}

type SkillRemovalResult struct {
	Action        string `json:"action"`
	Name          string `json:"name"`
	Removed       string `json:"removed"`
	QuarantinedAt string `json:"quarantined_at"`
}

type SkillInstallResult struct {
	Action      string           `json:"action"`
	Name        string           `json:"name"`
	Path        string           `json:"path"`
	Frontmatter SkillFrontmatter `json:"frontmatter"`
	Files       []string         `json:"files"`
	Warnings    []string         `json:"warnings,omitempty"`
}

type PlanListReport struct {
	OK     bool      `json:"ok"`
	Action string    `json:"action"`
	Plans  []*Stream `json:"plans"`
	Count  int       `json:"count"`
}

type DefineStreamResult struct {
	OK     bool    `json:"ok"`
	Action string  `json:"action"`
	Plan   *Stream `json:"plan"`
}

type StreamObservation struct {
	StreamID string `json:"stream_id"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch"`
	Head     string `json:"head"`
	Ref      string `json:"ref"`
}

type PlanCheckReport struct {
	OK           bool                `json:"ok"`
	Action       string              `json:"action"`
	AdaptivePath AdaptivePath        `json:"adaptive_path"`
	Order        []string            `json:"order"`
	Errors       []string            `json:"errors"`
	Base         string              `json:"base"`
	Streams      []StreamObservation `json:"streams"`
	ReadyStreams *[]string           `json:"ready_streams,omitempty"`
	ValidStreams *[]string           `json:"valid_streams,omitempty"`
}

type JoinCheckReport struct {
	OK                           bool              `json:"ok"`
	Action                       string            `json:"action"`
	Order                        []string          `json:"order"`
	Errors                       []string          `json:"errors,omitempty"`
	IntegrationRef               string            `json:"integration_ref,omitempty"`
	VerifiedAgainst              map[string]string `json:"verified_against,omitempty"`
	CombinedMechanicalEvidenceID *string           `json:"combined_mechanical_evidence_id,omitempty"`
	IndependentVerification      *bool             `json:"independent_verification,omitempty"`
	LandingAllowed               bool              `json:"landing_allowed"`
}

type VerificationReport struct {
	OK                      bool      `json:"ok"`
	Status                  string    `json:"status"`
	Ref                     string    `json:"ref"`
	BaseRef                 string    `json:"base_ref"`
	MechanicalEvidenceID    string    `json:"mechanical_evidence_id"`
	IndependentVerification bool      `json:"independent_verification"`
	Evidence                *Evidence `json:"evidence"`
}

type RecoveryScopeView struct {
	State          string          `json:"state"`
	Reason         string          `json:"reason"`
	Used           int             `json:"used"`
	Remaining      int             `json:"remaining"`
	Stagnation     int             `json:"stagnation"`
	ReplanPending  bool            `json:"replan_pending"`
	NextAttempt    *int            `json:"next_attempt"`
	PendingAttempt *int            `json:"pending_attempt"`
	BlockSequence  *int            `json:"block_sequence"`
	History        []RecoveryEvent `json:"history"`
}

type RecoveryView struct {
	Initialized     bool                         `json:"initialized"`
	Limit           *int                         `json:"limit"`
	StagnationLimit int                          `json:"stagnation_limit"`
	Scopes          map[string]RecoveryScopeView `json:"scopes"`
	Storage         string                       `json:"storage"`
}

// --- Shared Domain Validation & Helpers ---

// ComputeAdaptivePath selects the Quintet adaptive verification path for a task's ordered streams.
func ComputeAdaptivePath(t *Task, order []string) AdaptivePath {
	for _, id := range order {
		if s := t.Streams[id]; s != nil && (len(s.Depends) > 0 || len(s.ReadDepends) > 0) {
			return AdaptivePathPromotedDAG
		}
	}
	if len(order) <= 1 {
		return AdaptivePathSingleStreamFast
	}
	return AdaptivePathIndependentParallel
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

func stateArg(args map[string]any) (map[string]any, error) {
	field := "state_json"
	packed := argutil.Str(args, field, "")
	if len(packed) > MaxTextBytes || strings.ContainsRune(packed, 0) {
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
		if err != nil || len(body) > MaxTextBytes {
			return nil, errors.New("state must be bounded JSON")
		}
	}
	if len(body) == 0 {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s must be a JSON object", field)
	}
	return obj, nil
}

// ParseListArg decodes a string list argument from native array, legacy _csv, or legacy _json fields.
func ParseListArg(args map[string]any, key string) ([]string, error) {
	csvKey := key + "_csv"
	value, native := args[key]
	csvValue, legacy := args[csvKey]
	if native && legacy {
		return nil, fmt.Errorf("supply only one of %s and %s", key, csvKey)
	}
	var items []string
	var err error
	field := key
	if value == nil {
		if legacy && csvValue != nil {
			csv, ok := csvValue.(string)
			if !ok {
				return nil, fmt.Errorf("%s must be a string", csvKey)
			}
			if csv != "" {
				if strings.Count(csv, ",") >= MaxStreams {
					return nil, fmt.Errorf("too many entries for %s", csvKey)
				}
				items = strings.Split(csv, ",")
				field = csvKey
			}
		}
		if raw := argutil.Str(args, key+"_json", ""); raw != "" {
			err = json.Unmarshal([]byte(raw), &items)
		}
	} else {
		items, err = argutil.ParseStrSlice(args, key)
	}
	if err != nil {
		return nil, err
	}
	if len(items) > MaxStreams {
		return nil, fmt.Errorf("too many entries for %s", key)
	}
	for i, s := range items {
		items[i] = strings.TrimSpace(s)
		if items[i] == "" || len(items[i]) > MaxTextBytes || strings.ContainsRune(s, 0) {
			return nil, fmt.Errorf("invalid item in %s", field)
		}
	}
	return items, nil
}

// ParseGUIEvidenceIDs extracts, validates, and deduplicates GUI evidence IDs from args.
func ParseGUIEvidenceIDs(args map[string]any) ([]string, error) {
	const key = "gui_evidence_ids"
	items, err := ParseListArg(args, key)
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := make(map[string]bool, len(items))
	for _, id := range items {
		if !ValidID(id) {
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

func actionArg(args map[string]any, fallback string) string {
	if s := strings.TrimSpace(argutil.Str(args, "action", "")); s != "" {
		return strings.ToLower(s)
	}
	return fallback
}

func optionalBoundedInt(args map[string]any, key string, lo, hi int) (int, error) {
	if raw, ok := args[key]; !ok || raw == nil {
		return 0, nil
	}
	return argutil.ParseInt(args, key, lo, lo, hi)
}

func globArgs(args map[string]any, key string) ([]string, error) {
	values, err := ParseListArg(args, key)
	if err != nil {
		return nil, err
	}
	for i, g := range values {
		g = strings.TrimPrefix(g, "./")
		if strings.HasSuffix(g, "/") {
			g += "**"
		}
		if len(g) > 256 || strings.ContainsAny(g, "\\\r\n") {
			return nil, fmt.Errorf("invalid glob %q", g)
		}
		for _, p := range strings.Split(g, "/") {
			if p == "" || p == "." || p == ".." || (p != "**" && strings.Contains(p, "**")) {
				return nil, fmt.Errorf("invalid glob %q (use ** as a whole path component)", g)
			}
		}
		values[i] = g
	}
	slices.Sort(values)
	return slices.Compact(values), nil
}
