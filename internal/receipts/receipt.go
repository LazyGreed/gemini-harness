package receipts

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultMaxSummaryBytes = 512
	digestPrefix           = "sha256:"
	sha256HexLen           = 64
)

var (
	// ErrInvalidOutcome indicates an unrecognized execution outcome.
	ErrInvalidOutcome = errors.New("receipts: invalid outcome")
	// ErrInvalidKind indicates an unrecognized receipt kind.
	ErrInvalidKind = errors.New("receipts: invalid receipt kind")
	// ErrInvalidReceipt indicates a malformed or incomplete execution receipt.
	ErrInvalidReceipt = errors.New("receipts: invalid execution receipt")
	// ErrInvalidDigest indicates a missing or malformed digest string.
	ErrInvalidDigest = errors.New("receipts: invalid diff digest")
)

// Outcome classifies the final state of a recorded execution.
type Outcome string

const (
	OutcomeSuccess   Outcome = "success"
	OutcomeFailed    Outcome = "failed"
	OutcomeUncertain Outcome = "uncertain"
	OutcomeTimeout   Outcome = "timeout"
	OutcomeCancelled Outcome = "cancelled"
)

// Valid reports whether o is a recognized Outcome value.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomeSuccess, OutcomeFailed, OutcomeUncertain, OutcomeTimeout, OutcomeCancelled:
		return true
	default:
		return false
	}
}

// String returns the canonical string representation of the outcome.
func (o Outcome) String() string {
	return string(o)
}

// ParseOutcome parses a case-insensitive outcome string.
func ParseOutcome(raw string) (Outcome, error) {
	o := Outcome(strings.ToLower(strings.TrimSpace(raw)))
	if !o.Valid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidOutcome, raw)
	}
	return o, nil
}

// ReceiptKind classifies the category of execution captured by a receipt.
type ReceiptKind string

const (
	KindEdit    ReceiptKind = "edit"
	KindTest    ReceiptKind = "test"
	KindCommand ReceiptKind = "command"
	KindBatch   ReceiptKind = "batch"
)

// Valid reports whether k is a recognized ReceiptKind value.
func (k ReceiptKind) Valid() bool {
	switch k {
	case KindEdit, KindTest, KindCommand, KindBatch:
		return true
	default:
		return false
	}
}

// String returns the canonical string representation of the receipt kind.
func (k ReceiptKind) String() string {
	return string(k)
}

// ParseReceiptKind parses a case-insensitive receipt kind string.
func ParseReceiptKind(raw string) (ReceiptKind, error) {
	k := ReceiptKind(strings.ToLower(strings.TrimSpace(raw)))
	if !k.Valid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidKind, raw)
	}
	return k, nil
}

// ExecutionReceipt is compact, verifiable evidence of a tool, edit, test, or batch run
// that links back to local ground-truth logs without bloating agent context.
type ExecutionReceipt struct {
	ID                string      `json:"id"`
	Kind              ReceiptKind `json:"kind"`
	Outcome           Outcome     `json:"outcome"`
	Command           string      `json:"command,omitempty"`
	Tool              string      `json:"tool,omitempty"`
	DurationMS        int64       `json:"duration_ms"`
	ExitCode          int         `json:"exit_code"`
	ChangedFiles      []string    `json:"changed_files,omitempty"`
	DiffDigest        string      `json:"diff_digest,omitempty"`
	Passed            int         `json:"passed,omitempty"`
	Failed            int         `json:"failed,omitempty"`
	Skipped           int         `json:"skipped,omitempty"`
	FailureSummary    string      `json:"failure_summary,omitempty"`
	UncertaintyReason string      `json:"uncertainty_reason,omitempty"`
	RawLogRef         string      `json:"raw_log_ref,omitempty"`
	ArtifactID        string      `json:"artifact_id,omitempty"`
	Timestamp         time.Time   `json:"timestamp"`
}

// Validate checks that the receipt satisfies required domain invariants.
func (r ExecutionReceipt) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidReceipt)
	}
	if !r.Kind.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidKind, r.Kind)
	}
	if !r.Outcome.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidOutcome, r.Outcome)
	}
	if r.DurationMS < 0 {
		return fmt.Errorf("%w: duration_ms cannot be negative", ErrInvalidReceipt)
	}
	if r.Passed < 0 || r.Failed < 0 || r.Skipped < 0 {
		return fmt.Errorf("%w: test counts cannot be negative", ErrInvalidReceipt)
	}
	if r.Outcome == OutcomeUncertain && strings.TrimSpace(r.UncertaintyReason) == "" {
		return fmt.Errorf("%w: uncertainty_reason is required for uncertain outcome", ErrInvalidReceipt)
	}
	if r.DiffDigest != "" {
		if err := validateDigestFormat(r.DiffDigest); err != nil {
			return err
		}
	}
	if r.Timestamp.IsZero() {
		return fmt.Errorf("%w: timestamp is required", ErrInvalidReceipt)
	}
	return nil
}

// Compact returns a normalized copy of the receipt with sorted/deduplicated ChangedFiles,
// UTC timestamp, and UTF-8-safe bounded summary fields.
func (r ExecutionReceipt) Compact(maxSummaryBytes int) ExecutionReceipt {
	if maxSummaryBytes <= 0 {
		maxSummaryBytes = defaultMaxSummaryBytes
	}
	out := r
	out.ChangedFiles = normalizePaths(r.ChangedFiles)
	out.FailureSummary = safefs.TrimAndTruncateUTF8(r.FailureSummary, maxSummaryBytes)
	out.UncertaintyReason = safefs.TrimAndTruncateUTF8(r.UncertaintyReason, maxSummaryBytes)
	if !out.Timestamp.IsZero() {
		out.Timestamp = out.Timestamp.UTC()
	}
	return out
}

// ComputeDigest returns the canonical sha256:<hex> digest of data.
func ComputeDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return digestPrefix + hex.EncodeToString(sum[:])
}

// VerifyDigest checks that receipt.DiffDigest matches the canonical SHA-256 digest of diffContent.
func VerifyDigest(receipt ExecutionReceipt, diffContent []byte) (bool, error) {
	if err := validateDigestFormat(receipt.DiffDigest); err != nil {
		return false, err
	}
	expected := ComputeDigest(diffContent)
	matched := subtle.ConstantTimeCompare([]byte(strings.ToLower(receipt.DiffDigest)), []byte(expected)) == 1
	return matched, nil
}

func validateDigestFormat(digest string) error {
	trimmed := strings.TrimSpace(digest)
	if !strings.HasPrefix(trimmed, digestPrefix) {
		return fmt.Errorf("%w: must start with %q", ErrInvalidDigest, digestPrefix)
	}
	hexPart := trimmed[len(digestPrefix):]
	if len(hexPart) != sha256HexLen {
		return fmt.Errorf("%w: expected %d hex characters", ErrInvalidDigest, sha256HexLen)
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDigest, err)
	}
	return nil
}

func normalizePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil
	}
	return out
}
