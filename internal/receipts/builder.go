package receipts

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// BuilderOption configures a Builder instance.
type BuilderOption func(*Builder)

// WithClock sets a custom clock for receipt timestamps.
func WithClock(fn func() time.Time) BuilderOption {
	return func(b *Builder) {
		if fn != nil {
			b.now = fn
		}
	}
}

// WithMaxSummaryBytes overrides the maximum byte length for compact summary fields.
func WithMaxSummaryBytes(maxBytes int) BuilderOption {
	return func(b *Builder) {
		if maxBytes > 0 {
			b.maxSummaryBytes = maxBytes
		}
	}
}

// WithIDGenerator overrides the receipt ID generator.
func WithIDGenerator(fn func(ReceiptKind) (string, error)) BuilderOption {
	return func(b *Builder) {
		if fn != nil {
			b.nextID = fn
		}
	}
}

// WithLogStore attaches a local ground-truth LogStore so raw logs are persisted automatically.
func WithLogStore(store *LogStore) BuilderOption {
	return func(b *Builder) {
		b.store = store
	}
}

// Builder constructs normalized, verifiable ExecutionReceipt values.
type Builder struct {
	now             func() time.Time
	maxSummaryBytes int
	nextID          func(ReceiptKind) (string, error)
	store           *LogStore
}

// NewBuilder creates a Builder with sensible defaults and optional overrides.
func NewBuilder(opts ...BuilderOption) *Builder {
	b := &Builder{
		now:             func() time.Time { return time.Now().UTC() },
		maxSummaryBytes: defaultMaxSummaryBytes,
		nextID:          defaultIDGenerator,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// EditInput describes the evidence captured from a file edit operation.
type EditInput struct {
	ID                string
	Tool              string
	Duration          time.Duration
	ChangedFiles      []string
	DiffContent       []byte
	ExitCode          int
	FailureSummary    string
	UncertaintyReason string
	RawLog            []byte
	RawLogRef         string
	ArtifactID        string
	Failed            bool
	Cancelled         bool
	TimedOut          bool
}

// TestInput describes the evidence captured from a test execution.
type TestInput struct {
	ID                string
	Tool              string
	Command           string
	Duration          time.Duration
	ExitCode          int
	Passed            int
	Failed            int
	Skipped           int
	ChangedFiles      []string
	FailureSummary    string
	UncertaintyReason string
	RawLog            []byte
	RawLogRef         string
	ArtifactID        string
	Cancelled         bool
	TimedOut          bool
}

// CommandInput describes the evidence captured from a shell or tool command execution.
type CommandInput struct {
	ID                string
	Tool              string
	Command           string
	Duration          time.Duration
	ExitCode          int
	ChangedFiles      []string
	DiffContent       []byte
	FailureSummary    string
	UncertaintyReason string
	RawLog            []byte
	RawLogRef         string
	ArtifactID        string
	Cancelled         bool
	TimedOut          bool
}

// BatchInput aggregates multiple child receipts into a single batch receipt.
type BatchInput struct {
	ID         string
	Tool       string
	Command    string
	Receipts   []ExecutionReceipt
	RawLogRef  string
	ArtifactID string
}

// BuildEditReceipt creates a verifiable receipt for an edit operation.
func (b *Builder) BuildEditReceipt(in EditInput) (ExecutionReceipt, error) {
	id, err := b.resolveID(in.ID, KindEdit)
	if err != nil {
		return ExecutionReceipt{}, err
	}
	files := normalizePaths(in.ChangedFiles)
	outcome := deriveOutcome(outcomeInputs{
		exitCode:          in.ExitCode,
		explicitFail:      in.Failed,
		cancelled:         in.Cancelled,
		timedOut:          in.TimedOut,
		uncertaintyReason: in.UncertaintyReason,
	})
	uncertainty := strings.TrimSpace(in.UncertaintyReason)
	if outcome == OutcomeSuccess && len(files) == 0 && len(in.DiffContent) == 0 {
		outcome = OutcomeUncertain
		uncertainty = "edit reported success without changed files or diff content"
	}

	rawRef, err := b.maybeStoreRawLog(id, in.RawLog, in.RawLogRef)
	if err != nil {
		return ExecutionReceipt{}, err
	}

	var digest string
	if len(in.DiffContent) > 0 {
		digest = ComputeDigest(in.DiffContent)
	}

	rec := ExecutionReceipt{
		ID:                id,
		Kind:              KindEdit,
		Outcome:           outcome,
		Tool:              strings.TrimSpace(in.Tool),
		DurationMS:        nonNegDurationMS(in.Duration),
		ExitCode:          in.ExitCode,
		ChangedFiles:      files,
		DiffDigest:        digest,
		FailureSummary:    in.FailureSummary,
		UncertaintyReason: uncertainty,
		RawLogRef:         rawRef,
		ArtifactID:        strings.TrimSpace(in.ArtifactID),
		Timestamp:         b.now().UTC(),
	}.Compact(b.maxSummaryBytes)

	if err := rec.Validate(); err != nil {
		return ExecutionReceipt{}, fmt.Errorf("build edit receipt: %w", err)
	}
	return rec, nil
}

// BuildTestReceipt creates a compact, verifiable receipt for a test run.
func (b *Builder) BuildTestReceipt(in TestInput) (ExecutionReceipt, error) {
	id, err := b.resolveID(in.ID, KindTest)
	if err != nil {
		return ExecutionReceipt{}, err
	}
	if in.Passed < 0 || in.Failed < 0 || in.Skipped < 0 {
		return ExecutionReceipt{}, fmt.Errorf("%w: negative test counts", ErrInvalidReceipt)
	}

	outcome := deriveOutcome(outcomeInputs{
		exitCode:          in.ExitCode,
		explicitFail:      in.Failed > 0,
		cancelled:         in.Cancelled,
		timedOut:          in.TimedOut,
		uncertaintyReason: in.UncertaintyReason,
	})
	uncertainty := strings.TrimSpace(in.UncertaintyReason)
	if outcome == OutcomeSuccess && in.Passed == 0 && in.Skipped == 0 && in.Failed == 0 {
		outcome = OutcomeUncertain
		uncertainty = "test run exited cleanly with zero reported test cases"
	}

	rawRef, err := b.maybeStoreRawLog(id, in.RawLog, in.RawLogRef)
	if err != nil {
		return ExecutionReceipt{}, err
	}

	failureSummary := strings.TrimSpace(in.FailureSummary)
	if failureSummary == "" && outcome == OutcomeFailed && len(in.RawLog) > 0 {
		failureSummary = extractFailureExcerpt(string(in.RawLog), b.maxSummaryBytes)
	}

	rec := ExecutionReceipt{
		ID:                id,
		Kind:              KindTest,
		Outcome:           outcome,
		Tool:              strings.TrimSpace(in.Tool),
		Command:           strings.TrimSpace(in.Command),
		DurationMS:        nonNegDurationMS(in.Duration),
		ExitCode:          in.ExitCode,
		ChangedFiles:      normalizePaths(in.ChangedFiles),
		Passed:            in.Passed,
		Failed:            in.Failed,
		Skipped:           in.Skipped,
		FailureSummary:    failureSummary,
		UncertaintyReason: uncertainty,
		RawLogRef:         rawRef,
		ArtifactID:        strings.TrimSpace(in.ArtifactID),
		Timestamp:         b.now().UTC(),
	}.Compact(b.maxSummaryBytes)

	if err := rec.Validate(); err != nil {
		return ExecutionReceipt{}, fmt.Errorf("build test receipt: %w", err)
	}
	return rec, nil
}

// BuildCommandReceipt creates a compact, verifiable receipt for a command or tool invocation.
func (b *Builder) BuildCommandReceipt(in CommandInput) (ExecutionReceipt, error) {
	id, err := b.resolveID(in.ID, KindCommand)
	if err != nil {
		return ExecutionReceipt{}, err
	}

	outcome := deriveOutcome(outcomeInputs{
		exitCode:          in.ExitCode,
		cancelled:         in.Cancelled,
		timedOut:          in.TimedOut,
		uncertaintyReason: in.UncertaintyReason,
	})

	rawRef, err := b.maybeStoreRawLog(id, in.RawLog, in.RawLogRef)
	if err != nil {
		return ExecutionReceipt{}, err
	}

	failureSummary := strings.TrimSpace(in.FailureSummary)
	if failureSummary == "" && (outcome == OutcomeFailed || outcome == OutcomeTimeout) && len(in.RawLog) > 0 {
		failureSummary = extractFailureExcerpt(string(in.RawLog), b.maxSummaryBytes)
	}

	var digest string
	if len(in.DiffContent) > 0 {
		digest = ComputeDigest(in.DiffContent)
	}

	rec := ExecutionReceipt{
		ID:                id,
		Kind:              KindCommand,
		Outcome:           outcome,
		Tool:              strings.TrimSpace(in.Tool),
		Command:           strings.TrimSpace(in.Command),
		DurationMS:        nonNegDurationMS(in.Duration),
		ExitCode:          in.ExitCode,
		ChangedFiles:      normalizePaths(in.ChangedFiles),
		DiffDigest:        digest,
		FailureSummary:    failureSummary,
		UncertaintyReason: strings.TrimSpace(in.UncertaintyReason),
		RawLogRef:         rawRef,
		ArtifactID:        strings.TrimSpace(in.ArtifactID),
		Timestamp:         b.now().UTC(),
	}.Compact(b.maxSummaryBytes)

	if err := rec.Validate(); err != nil {
		return ExecutionReceipt{}, fmt.Errorf("build command receipt: %w", err)
	}
	return rec, nil
}

// BuildBatchReceipt aggregates child receipts into a single batch receipt.
func (b *Builder) BuildBatchReceipt(in BatchInput) (ExecutionReceipt, error) {
	id, err := b.resolveID(in.ID, KindBatch)
	if err != nil {
		return ExecutionReceipt{}, err
	}
	if len(in.Receipts) == 0 {
		return ExecutionReceipt{}, fmt.Errorf("%w: batch requires at least one child receipt", ErrInvalidReceipt)
	}

	var (
		totalDuration int64
		passed        int
		failed        int
		skipped       int
		exitCode      int
		files         []string
		failParts     []string
		uncertParts   []string
		digestParts   []string
	)
	worst := OutcomeSuccess
	for _, child := range in.Receipts {
		if err := child.Validate(); err != nil {
			return ExecutionReceipt{}, fmt.Errorf("invalid child receipt %q: %w", child.ID, err)
		}
		totalDuration += child.DurationMS
		passed += child.Passed
		failed += child.Failed
		skipped += child.Skipped
		if exitCode == 0 && child.ExitCode != 0 {
			exitCode = child.ExitCode
		}
		files = append(files, child.ChangedFiles...)
		if child.FailureSummary != "" {
			failParts = append(failParts, child.FailureSummary)
		}
		if child.UncertaintyReason != "" {
			uncertParts = append(uncertParts, child.UncertaintyReason)
		}
		if child.DiffDigest != "" {
			digestParts = append(digestParts, child.ID+":"+child.DiffDigest)
		}
		worst = worseOutcome(worst, child.Outcome)
	}

	var combinedDigest string
	if len(digestParts) > 0 {
		combinedDigest = ComputeDigest([]byte(strings.Join(digestParts, "\n")))
	}

	rec := ExecutionReceipt{
		ID:                id,
		Kind:              KindBatch,
		Outcome:           worst,
		Tool:              strings.TrimSpace(in.Tool),
		Command:           strings.TrimSpace(in.Command),
		DurationMS:        totalDuration,
		ExitCode:          exitCode,
		ChangedFiles:      normalizePaths(files),
		DiffDigest:        combinedDigest,
		Passed:            passed,
		Failed:            failed,
		Skipped:           skipped,
		FailureSummary:    strings.Join(failParts, "; "),
		UncertaintyReason: strings.Join(uncertParts, "; "),
		RawLogRef:         strings.TrimSpace(in.RawLogRef),
		ArtifactID:        strings.TrimSpace(in.ArtifactID),
		Timestamp:         b.now().UTC(),
	}.Compact(b.maxSummaryBytes)

	if err := rec.Validate(); err != nil {
		return ExecutionReceipt{}, fmt.Errorf("build batch receipt: %w", err)
	}
	return rec, nil
}

// BuildEditReceipt builds an edit receipt using the default Builder.
func BuildEditReceipt(in EditInput) (ExecutionReceipt, error) {
	return NewBuilder().BuildEditReceipt(in)
}

// BuildTestReceipt builds a test receipt using the default Builder.
func BuildTestReceipt(in TestInput) (ExecutionReceipt, error) {
	return NewBuilder().BuildTestReceipt(in)
}

// BuildCommandReceipt builds a command receipt using the default Builder.
func BuildCommandReceipt(in CommandInput) (ExecutionReceipt, error) {
	return NewBuilder().BuildCommandReceipt(in)
}

// BuildBatchReceipt builds a batch receipt using the default Builder.
func BuildBatchReceipt(in BatchInput) (ExecutionReceipt, error) {
	return NewBuilder().BuildBatchReceipt(in)
}

type outcomeInputs struct {
	exitCode          int
	explicitFail      bool
	cancelled         bool
	timedOut          bool
	uncertaintyReason string
}

func deriveOutcome(in outcomeInputs) Outcome {
	switch {
	case in.cancelled:
		return OutcomeCancelled
	case in.timedOut:
		return OutcomeTimeout
	case in.explicitFail || in.exitCode != 0:
		return OutcomeFailed
	case strings.TrimSpace(in.uncertaintyReason) != "":
		return OutcomeUncertain
	default:
		return OutcomeSuccess
	}
}

func outcomeSeverity(o Outcome) int {
	switch o {
	case OutcomeCancelled:
		return 4
	case OutcomeTimeout:
		return 3
	case OutcomeFailed:
		return 2
	case OutcomeUncertain:
		return 1
	default:
		return 0
	}
}

func worseOutcome(a, b Outcome) Outcome {
	if outcomeSeverity(b) > outcomeSeverity(a) {
		return b
	}
	return a
}

func (b *Builder) resolveID(explicit string, kind ReceiptKind) (string, error) {
	trimmed := strings.TrimSpace(explicit)
	if trimmed != "" {
		return trimmed, nil
	}
	id, err := b.nextID(kind)
	if err != nil {
		return "", fmt.Errorf("generate receipt id: %w", err)
	}
	return id, nil
}

func (b *Builder) maybeStoreRawLog(id string, rawLog []byte, existingRef string) (string, error) {
	ref := strings.TrimSpace(existingRef)
	if ref != "" || len(rawLog) == 0 || b.store == nil {
		return ref, nil
	}
	storedRef, err := b.store.WriteRawLog(id, rawLog)
	if err != nil {
		return "", fmt.Errorf("store raw log for %s: %w", id, err)
	}
	return storedRef, nil
}

func defaultIDGenerator(kind ReceiptKind) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return fmt.Sprintf("rcpt_%s_%s", kind, hex.EncodeToString(raw[:])), nil
}

func nonNegDurationMS(d time.Duration) int64 {
	ms := d.Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func extractFailureExcerpt(raw string, maxBytes int) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	var selected []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "fail") || strings.Contains(lower, "error") || strings.Contains(lower, "panic") {
			selected = append(selected, trimmed)
			if len(selected) >= 3 {
				break
			}
		}
	}
	if len(selected) == 0 {
		for i := len(lines) - 1; i >= 0 && len(selected) < 3; i-- {
			if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
				selected = append([]string{trimmed}, selected...)
			}
		}
	}
	return safefs.TrimAndTruncateUTF8(strings.Join(selected, " | "), maxBytes)
}
