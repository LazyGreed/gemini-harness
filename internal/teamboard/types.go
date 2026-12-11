// Package teamboard provides a lightweight, persistent, peer-to-peer Team Board
// for cross-account and cross-MCP collaboration with participant identity,
// cursor-based messaging, atomic scope claims with renewable leases, idempotency,
// named credential profiles, and authenticated HTTP transport.
package teamboard

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	DefaultBoardName             = "default"
	DefaultMaxMessages           = 500
	DefaultLeaseTTLSec           = 600
	MinLeaseTTLSec               = 30
	MaxLeaseTTLSec               = 86400
	DefaultReadLimit             = 50
	MaxReadLimit                 = 200
	MaxWaitSec                   = 15
	MaxBodyBytes                 = 8192
	MaxRefsBytes                 = 8192
	MaxNoteBytes                 = 256
	MaxHandleBytes               = 64
	MaxScopeBytes                = 128
	DefaultMaxIdempotencyEntries = 512
	DefaultParticipantIdleTTL    = 2 * time.Hour
)

var (
	// ErrUnauthorized indicates missing or invalid authentication credentials.
	ErrUnauthorized = errors.New("teamboard: unauthorized")
	// ErrForbidden indicates the caller is not permitted to perform the operation.
	ErrForbidden = errors.New("teamboard: forbidden")
	// ErrRevoked indicates the caller's membership or participant identity has been revoked.
	ErrRevoked = errors.New("teamboard: revoked")
	// ErrNotFound indicates a requested board, participant, claim, or profile was not found.
	ErrNotFound = errors.New("teamboard: not found")
	// ErrInvalidArgument indicates malformed or out-of-range caller arguments.
	ErrInvalidArgument = errors.New("teamboard: invalid argument")
)

// MessageKind classifies a message posted to a Team Board.
type MessageKind string

const (
	MessageKindMessage  MessageKind = "message"
	MessageKindBlocker  MessageKind = "blocker"
	MessageKindDecision MessageKind = "decision"
)

// ParseMessageKind validates and normalizes a message kind string.
func ParseMessageKind(raw string) (MessageKind, error) {
	k := MessageKind(strings.ToLower(strings.TrimSpace(raw)))
	if k == "" {
		return MessageKindMessage, nil
	}
	switch k {
	case MessageKindMessage, MessageKindBlocker, MessageKindDecision:
		return k, nil
	default:
		return "", fmt.Errorf("%w: invalid message kind %q (expected message, blocker, or decision)", ErrInvalidArgument, raw)
	}
}

// ParticipantStatus represents the lifecycle state of a conversation participant.
type ParticipantStatus string

const (
	ParticipantStatusActive  ParticipantStatus = "active"
	ParticipantStatusLeft    ParticipantStatus = "left"
	ParticipantStatusRevoked ParticipantStatus = "revoked"
)

// Options configures a Team Board Manager.
type Options struct {
	// DataDir overrides the parent storage directory. When empty, state is stored
	// under <workspaceRoot>/.harness/private/teamboard/.
	DataDir string
	// MaxMessages bounds retained messages per board (default 500).
	MaxMessages int
	// DefaultLeaseTTLSec sets the default claim lease duration in seconds (default 600, 30..86400).
	DefaultLeaseTTLSec int
	// MaxIdempotencyEntries bounds cached idempotency responses (default 512).
	MaxIdempotencyEntries int
	// ParticipantIdleTTL reaps inactive participants with no active claims after this duration (default 2h).
	ParticipantIdleTTL time.Duration
	// ProfileStore optionally injects a pre-configured named credential profile store.
	ProfileStore *ProfileStore
	// HTTPClient optionally overrides the HTTP client used for remote board requests.
	HTTPClient *http.Client
	// Logger overrides the logger used for non-fatal background/persistence warnings.
	Logger func(format string, args ...any)
}

// Board holds all persisted state for a single named Team Board.
type Board struct {
	Name         string                 `json:"name"`
	NextSeq      int64                  `json:"next_seq"`
	CreatedAt    time.Time              `json:"created_at"`
	UpdatedAt    time.Time              `json:"updated_at"`
	Participants map[string]Participant `json:"participants"`
	Messages     []Message              `json:"messages"`
	Claims       map[string]Claim       `json:"claims"`
	Members      map[string]Member      `json:"members"`
}

// Participant represents a conversation session joined to a board, bound to an authenticated principal.
type Participant struct {
	ID             string            `json:"participant_id"`
	Board          string            `json:"board"`
	Handle         string            `json:"handle"`
	BoundPrincipal string            `json:"bound_principal"`
	ProjectID      string            `json:"project_id,omitempty"`
	MachineID      string            `json:"machine_id,omitempty"`
	MCPInstance    string            `json:"mcp_instance,omitempty"`
	Status         ParticipantStatus `json:"status"`
	JoinedAt       time.Time         `json:"joined_at"`
	LastSeen       time.Time         `json:"last_seen"`
	LastSeenSeq    int64             `json:"last_seen_seq,omitempty"`
	LastSeenSeqAt  *time.Time        `json:"last_seen_seq_at,omitempty"`
	LeftAt         *time.Time        `json:"left_at,omitempty"`
	RevokedAt      *time.Time        `json:"revoked_at,omitempty"`
}

// SeenReceipt records when a specific participant first saw a message.
type SeenReceipt struct {
	ParticipantID string    `json:"participant_id"`
	Handle        string    `json:"handle"`
	SeenAt        time.Time `json:"seen_at"`
}

// Message is a sequenced collaboration entry posted to a board.
type Message struct {
	Seq                        int64         `json:"seq"`
	Board                      string        `json:"board"`
	ParticipantID              string        `json:"participant_id"`
	SenderHandle               string        `json:"sender_handle"`
	SenderPrincipal            string        `json:"sender_principal"`
	Kind                       MessageKind   `json:"kind"`
	Body                       string        `json:"body"`
	To                         string        `json:"to,omitempty"`
	ReplyTo                    int64         `json:"reply_to,omitempty"`
	Refs                       any           `json:"refs,omitempty"`
	UntrustedCollaborationData bool          `json:"untrusted_collaboration_data"`
	CreatedAt                  time.Time     `json:"created_at"`
	SeenBy                     []SeenReceipt `json:"seen_by,omitempty"`
}

// Claim represents an exclusive, renewable lease over a normalized scope key.
type Claim struct {
	Scope           string    `json:"scope"`
	Board           string    `json:"board"`
	ParticipantID   string    `json:"participant_id"`
	HolderHandle    string    `json:"holder_handle"`
	HolderPrincipal string    `json:"holder_principal"`
	ProjectID       string    `json:"project_id,omitempty"`
	Note            string    `json:"note,omitempty"`
	TTLSec          int       `json:"ttl_sec"`
	AcquiredAt      time.Time `json:"acquired_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// Member represents an operator-authorized principal on a board.
type Member struct {
	Board     string     `json:"board"`
	Principal string     `json:"principal"`
	Label     string     `json:"label,omitempty"`
	TokenHash string     `json:"token_hash,omitempty"`
	Revoked   bool       `json:"revoked"`
	AddedAt   time.Time  `json:"added_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// CredentialProfile stores a named remote board endpoint and bearer token.
type CredentialProfile struct {
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Token     string    `json:"token"`
	Board     string    `json:"board,omitempty"`
	Role      string    `json:"role,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CredentialProfileSummary is the redacted view of a CredentialProfile without its raw token.
type CredentialProfileSummary struct {
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Board     string    `json:"board,omitempty"`
	Role      string    `json:"role,omitempty"`
	HasToken  bool      `json:"has_token"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BoardSnapshot is a sorted, read-only point-in-time view of a single board.
type BoardSnapshot struct {
	Name         string        `json:"name"`
	NextSeq      int64         `json:"next_seq"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
	Participants []Participant `json:"participants"`
	Messages     []Message     `json:"messages"`
	Claims       []Claim       `json:"claims"`
	Members      []Member      `json:"members"`
}

// Snapshot is a read-only point-in-time view of all boards managed by a Manager.
type Snapshot struct {
	Boards      []BoardSnapshot `json:"boards"`
	GeneratedAt time.Time       `json:"generated_at"`
}

// BoardSummary is a compact status summary of a single board.
type BoardSummary struct {
	Name               string  `json:"name"`
	MessageCount       int     `json:"message_count"`
	LatestSeq          int64   `json:"latest_seq"`
	ActiveParticipants int     `json:"active_participants"`
	ActiveClaims       []Claim `json:"active_claims"`
}

// Summary is a compact context-efficient summary for workspace_bootstrap and session_handoff.
type Summary struct {
	ProjectID         string         `json:"project_id,omitempty"`
	TotalMessages     int            `json:"total_messages"`
	TotalActiveClaims int            `json:"total_active_claims"`
	Boards            []BoardSummary `json:"boards"`
	ActiveClaims      []Claim        `json:"active_claims"`
}
