package quarantine

import (
	"errors"
	"maps"
	"time"
)

// Sentinel errors returned by quarantine operations.
var (
	ErrNotFound          = errors.New("quarantine: contract pin not found")
	ErrInvalidKind       = errors.New("quarantine: invalid contract kind")
	ErrInvalidKey        = errors.New("quarantine: contract key is required")
	ErrInvalidPolicy     = errors.New("quarantine: invalid first-seen policy")
	ErrInvalidState      = errors.New("quarantine: invalid approval state")
	ErrInvalidSchemaJSON = errors.New("quarantine: invalid schema json")
)

// ContractKind identifies the type of pinned contract.
type ContractKind string

const (
	KindPiTool    ContractKind = "pi_tool"
	KindPiCommand ContractKind = "pi_command"
	KindSkill     ContractKind = "skill"
	KindGuidance  ContractKind = "guidance"
	KindHook      ContractKind = "hook"
)

// Valid reports whether k is a supported ContractKind.
func (k ContractKind) Valid() bool {
	switch k {
	case KindPiTool, KindPiCommand, KindSkill, KindGuidance, KindHook:
		return true
	default:
		return false
	}
}

// ApprovalState represents the current quarantine state of a pinned contract.
type ApprovalState string

const (
	StateApproved ApprovalState = "approved"
	StatePending  ApprovalState = "pending"
	StateChanged  ApprovalState = "changed"
)

// Valid reports whether s is a recognized ApprovalState.
func (s ApprovalState) Valid() bool {
	switch s {
	case StateApproved, StatePending, StateChanged:
		return true
	default:
		return false
	}
}

// IsQuarantined reports whether s requires explicit approval before execution.
func (s ApprovalState) IsQuarantined() bool {
	return s == StatePending || s == StateChanged
}

// FirstSeenPolicy controls how previously unseen contracts are handled on first evaluation.
type FirstSeenPolicy string

const (
	PolicyAutoBaseline FirstSeenPolicy = "auto_baseline"
	PolicyPending      FirstSeenPolicy = "pending"
)

// Valid reports whether p is a supported FirstSeenPolicy.
func (p FirstSeenPolicy) Valid() bool {
	switch p {
	case PolicyAutoBaseline, PolicyPending:
		return true
	default:
		return false
	}
}

// ContractSnapshot captures the hashable definition of a tool, command, skill, guidance file, or hook config.
type ContractSnapshot struct {
	Kind        ContractKind      `json:"kind"`
	Key         string            `json:"key"`
	Source      string            `json:"source,omitempty"`
	Name        string            `json:"name,omitempty"`
	Description string            `json:"description,omitempty"`
	SchemaJSON  string            `json:"schema_json,omitempty"`
	Content     string            `json:"content,omitempty"`
	Files       map[string]string `json:"files,omitempty"`
}

// ContractPin tracks the approved baseline and current observed state of a contract.
type ContractPin struct {
	Kind             ContractKind      `json:"kind"`
	Key              string            `json:"key"`
	Source           string            `json:"source,omitempty"`
	State            ApprovalState     `json:"state"`
	ApprovedHash     string            `json:"approved_hash,omitempty"`
	CurrentHash      string            `json:"current_hash"`
	ApprovedSnapshot *ContractSnapshot `json:"approved_snapshot,omitempty"`
	CurrentSnapshot  ContractSnapshot  `json:"current_snapshot"`
	FirstSeenAt      time.Time         `json:"first_seen_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	ApprovedAt       *time.Time        `json:"approved_at,omitempty"`
}

// FieldChange records a single deterministic field-level difference between approved and current snapshots.
type FieldChange struct {
	Field  string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
	Diff   string `json:"diff,omitempty"`
}

// ContractDiff describes all deterministic differences between the approved and current contract snapshots.
type ContractDiff struct {
	Kind         ContractKind  `json:"kind"`
	Key          string        `json:"key"`
	State        ApprovalState `json:"state"`
	ApprovedHash string        `json:"approved_hash,omitempty"`
	CurrentHash  string        `json:"current_hash"`
	FieldChanges []FieldChange `json:"field_changes,omitempty"`
}

func cloneSnapshot(s ContractSnapshot) ContractSnapshot {
	out := s
	if s.Files != nil {
		out.Files = maps.Clone(s.Files)
	}
	return out
}

func clonePin(p ContractPin) ContractPin {
	out := p
	out.CurrentSnapshot = cloneSnapshot(p.CurrentSnapshot)
	if p.ApprovedSnapshot != nil {
		cp := cloneSnapshot(*p.ApprovedSnapshot)
		out.ApprovedSnapshot = &cp
	}
	if p.ApprovedAt != nil {
		t := *p.ApprovedAt
		out.ApprovedAt = &t
	}
	return out
}

func snapshotsEqual(a, b ContractSnapshot) bool {
	if a.Kind != b.Kind ||
		a.Key != b.Key ||
		a.Source != b.Source ||
		a.Name != b.Name ||
		a.Description != b.Description ||
		a.SchemaJSON != b.SchemaJSON ||
		a.Content != b.Content {
		return false
	}
	return maps.Equal(a.Files, b.Files)
}
