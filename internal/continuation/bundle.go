// Package continuation implements typed cross-account handoff bundles for
// explicit work continuation between authorized Gemini accounts without
// transferring raw conversation transcripts.
package continuation

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	maxAccountIDLength      = 128
	maxContinuationIDLength = 64
	maxSummaryBytes         = 8192
	defaultBundleTTL        = 24 * time.Hour
	hmacDigestPrefix        = "hmac-sha256:"
)

var (
	// ErrInvalidBundle indicates a malformed or incomplete ContinuationBundle.
	ErrInvalidBundle = errors.New("continuation: invalid bundle")
	// ErrTranscriptRejected indicates a bundle attempted to embed raw conversation history.
	ErrTranscriptRejected = errors.New("continuation: raw conversation transcripts are prohibited")
	// ErrUnauthorizedAccount indicates an account is not authorized to claim or revoke a bundle.
	ErrUnauthorizedAccount = errors.New("continuation: unauthorized account")
	// ErrNotFound indicates the requested continuation bundle does not exist.
	ErrNotFound = errors.New("continuation: bundle not found")
	// ErrExpired indicates the continuation bundle has passed its ExpiresAt timestamp.
	ErrExpired = errors.New("continuation: bundle has expired")
	// ErrAlreadyConsumed indicates the continuation bundle has already been claimed.
	ErrAlreadyConsumed = errors.New("continuation: bundle already consumed")
	// ErrRevoked indicates the continuation bundle has been revoked.
	ErrRevoked = errors.New("continuation: bundle has been revoked")
	// ErrDigestMismatch indicates the bundle payload failed SHA-256 integrity verification.
	ErrDigestMismatch = errors.New("continuation: bundle digest mismatch")
)

// AccountID identifies an authorized Gemini account participating in a handoff.
type AccountID string

// Validate checks that AccountID is non-empty and free of whitespace, control chars, or path separators.
func (id AccountID) Validate() error {
	raw := string(id)
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%w: account id must be non-empty without surrounding whitespace", ErrInvalidBundle)
	}
	if len(raw) > maxAccountIDLength {
		return fmt.Errorf("%w: account id exceeds %d characters", ErrInvalidBundle, maxAccountIDLength)
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' || r == '\\' {
			return fmt.Errorf("%w: account id contains invalid character %q", ErrInvalidBundle, r)
		}
	}
	return nil
}

// ContinuationID uniquely identifies a persisted ContinuationBundle.
type ContinuationID string

// Validate checks that ContinuationID is a safe filename-compatible identifier.
func (id ContinuationID) Validate() error {
	raw := string(id)
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%w: continuation id must be non-empty", ErrInvalidBundle)
	}
	if len(raw) > maxContinuationIDLength {
		return fmt.Errorf("%w: continuation id exceeds %d characters", ErrInvalidBundle, maxContinuationIDLength)
	}
	if raw[0] == '.' || raw[0] == '-' {
		return fmt.Errorf("%w: continuation id must not start with %q", ErrInvalidBundle, raw[0])
	}
	for _, r := range raw {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("%w: continuation id contains invalid character %q", ErrInvalidBundle, r)
		}
	}
	return nil
}

// NewContinuationID generates a cryptographically random ContinuationID.
func NewContinuationID() (ContinuationID, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("continuation: generate id: %w", err)
	}
	return ContinuationID("cont-" + hex.EncodeToString(buf)), nil
}

// BundleStatus describes the lifecycle state of a ContinuationBundle.
type BundleStatus string

const (
	StatusActive   BundleStatus = "active"
	StatusConsumed BundleStatus = "consumed"
	StatusRevoked  BundleStatus = "revoked"
	StatusExpired  BundleStatus = "expired"
)

// ContinuationBundle is a structured, integrity-protected handoff payload
// between a SourceAccount and an authorized TargetAccount.
type ContinuationBundle struct {
	ID            ContinuationID `json:"id"`
	SourceAccount AccountID      `json:"source_account"`
	TargetAccount AccountID      `json:"target_account"`
	CreatedAt     time.Time      `json:"created_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
	ProjectID     string         `json:"project_id"`
	Branch        string         `json:"branch,omitempty"`
	CommitSHA     string         `json:"commit_sha,omitempty"`
	Summary       string         `json:"summary"`
	OpenTasks     []string       `json:"open_tasks,omitempty"`
	ArtifactIDs   []string       `json:"artifact_ids,omitempty"`
	ReceiptIDs    []string       `json:"receipt_ids,omitempty"`
	NextActions   []string       `json:"next_actions,omitempty"`
	Digest        string         `json:"digest"`

	Status     BundleStatus `json:"status"`
	ConsumedAt *time.Time   `json:"consumed_at,omitempty"`
	ConsumedBy AccountID    `json:"consumed_by,omitempty"`
	RevokedAt  *time.Time   `json:"revoked_at,omitempty"`
}

type digestPayload struct {
	ID            ContinuationID `json:"id"`
	SourceAccount AccountID      `json:"source_account"`
	TargetAccount AccountID      `json:"target_account"`
	CreatedAt     string         `json:"created_at"`
	ExpiresAt     string         `json:"expires_at"`
	ProjectID     string         `json:"project_id"`
	Branch        string         `json:"branch"`
	CommitSHA     string         `json:"commit_sha"`
	Summary       string         `json:"summary"`
	OpenTasks     []string       `json:"open_tasks"`
	ArtifactIDs   []string       `json:"artifact_ids"`
	ReceiptIDs    []string       `json:"receipt_ids"`
	NextActions   []string       `json:"next_actions"`
}

func marshalDigestPayload(b ContinuationBundle) ([]byte, error) {
	payload := digestPayload{
		ID:            b.ID,
		SourceAccount: b.SourceAccount,
		TargetAccount: b.TargetAccount,
		CreatedAt:     b.CreatedAt.UTC().Format(time.RFC3339Nano),
		ExpiresAt:     b.ExpiresAt.UTC().Format(time.RFC3339Nano),
		ProjectID:     b.ProjectID,
		Branch:        b.Branch,
		CommitSHA:     b.CommitSHA,
		Summary:       b.Summary,
		OpenTasks:     nonNilSlice(b.OpenTasks),
		ArtifactIDs:   nonNilSlice(b.ArtifactIDs),
		ReceiptIDs:    nonNilSlice(b.ReceiptIDs),
		NextActions:   nonNilSlice(b.NextActions),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("continuation: marshal digest payload: %w", err)
	}
	return raw, nil
}

// ComputeDigest calculates the canonical unkeyed SHA-256 hex digest of a bundle's immutable fields.
func ComputeDigest(b ContinuationBundle) (string, error) {
	raw, err := marshalDigestPayload(b)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// VerifyDigest recomputes the bundle's unkeyed SHA-256 digest and verifies it matches b.Digest.
func VerifyDigest(b ContinuationBundle) error {
	if strings.TrimSpace(b.Digest) == "" {
		return fmt.Errorf("%w: empty digest", ErrDigestMismatch)
	}
	expected, err := ComputeDigest(b)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(b.Digest)) != 1 {
		return fmt.Errorf("%w: bundle %q integrity check failed", ErrDigestMismatch, b.ID)
	}
	return nil
}

// ComputeHMACDigest calculates the keyed HMAC-SHA256 digest of a bundle's immutable fields.
func ComputeHMACDigest(b ContinuationBundle, key []byte) (string, error) {
	if len(key) == 0 {
		return "", fmt.Errorf("%w: hmac key is required", ErrInvalidBundle)
	}
	raw, err := marshalDigestPayload(b)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(raw)
	return hmacDigestPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyHMACDigest recomputes the bundle's keyed HMAC-SHA256 digest and verifies it matches b.Digest.
func VerifyHMACDigest(b ContinuationBundle, key []byte) error {
	if len(key) == 0 {
		return fmt.Errorf("%w: hmac key is required", ErrDigestMismatch)
	}
	if strings.TrimSpace(b.Digest) == "" {
		return fmt.Errorf("%w: empty digest", ErrDigestMismatch)
	}
	expected, err := ComputeHMACDigest(b, key)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(b.Digest)) != 1 {
		return fmt.Errorf("%w: bundle %q HMAC integrity check failed", ErrDigestMismatch, b.ID)
	}
	return nil
}

// Validate checks structural validity and rejects raw conversation transcripts.
func (b ContinuationBundle) Validate() error {
	if err := b.ID.Validate(); err != nil {
		return err
	}
	if err := b.SourceAccount.Validate(); err != nil {
		return fmt.Errorf("source_account: %w", err)
	}
	if err := b.TargetAccount.Validate(); err != nil {
		return fmt.Errorf("target_account: %w", err)
	}
	if strings.TrimSpace(b.ProjectID) == "" {
		return fmt.Errorf("%w: project_id is required", ErrInvalidBundle)
	}
	if strings.TrimSpace(b.Summary) == "" {
		return fmt.Errorf("%w: summary is required", ErrInvalidBundle)
	}
	if len(b.Summary) > maxSummaryBytes {
		return fmt.Errorf("%w: summary exceeds %d bytes", ErrTranscriptRejected, maxSummaryBytes)
	}
	if b.CreatedAt.IsZero() || b.ExpiresAt.IsZero() || !b.ExpiresAt.After(b.CreatedAt) {
		return fmt.Errorf("%w: expires_at must be after created_at", ErrInvalidBundle)
	}
	if err := rejectRawTranscript(b.Summary); err != nil {
		return err
	}
	for _, task := range b.OpenTasks {
		if err := rejectRawTranscript(task); err != nil {
			return err
		}
	}
	for _, action := range b.NextActions {
		if err := rejectRawTranscript(action); err != nil {
			return err
		}
	}
	return nil
}

var (
	reRoleTurnLine   = regexp.MustCompile(`(?im)^\s*(?:user|assistant|model|system)\s*:\s*\S`)
	reJSONRoleDump   = regexp.MustCompile(`(?i)"role"\s*:\s*"(?:user|assistant|model|system)"`)
	reJSONMsgsField  = regexp.MustCompile(`(?i)"(?:messages|conversation_history|transcript)"\s*:\s*\[`)
	reTranscriptTags = regexp.MustCompile(`(?i)<(?:conversation_transcript|user_request|chat_history)\b|transcript(?:_full)?\.jsonl`)
)

func rejectRawTranscript(text string) error {
	if reTranscriptTags.MatchString(text) {
		return fmt.Errorf("%w: detected transcript tag or file reference", ErrTranscriptRejected)
	}
	if reJSONRoleDump.MatchString(text) || reJSONMsgsField.MatchString(text) {
		return fmt.Errorf("%w: detected serialized message history payload", ErrTranscriptRejected)
	}
	if turns := reRoleTurnLine.FindAllString(text, 3); len(turns) >= 2 {
		return fmt.Errorf("%w: detected multi-turn role transcript", ErrTranscriptRejected)
	}
	return nil
}

func nonNilSlice(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneBundle(b ContinuationBundle) ContinuationBundle {
	cp := b
	if len(b.OpenTasks) > 0 {
		cp.OpenTasks = append([]string(nil), b.OpenTasks...)
	}
	if len(b.ArtifactIDs) > 0 {
		cp.ArtifactIDs = append([]string(nil), b.ArtifactIDs...)
	}
	if len(b.ReceiptIDs) > 0 {
		cp.ReceiptIDs = append([]string(nil), b.ReceiptIDs...)
	}
	if len(b.NextActions) > 0 {
		cp.NextActions = append([]string(nil), b.NextActions...)
	}
	if b.ConsumedAt != nil {
		ts := *b.ConsumedAt
		cp.ConsumedAt = &ts
	}
	if b.RevokedAt != nil {
		ts := *b.RevokedAt
		cp.RevokedAt = &ts
	}
	return cp
}
