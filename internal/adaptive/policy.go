package adaptive

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var (
	// ErrInvalidStrategy indicates an unrecognized execution strategy.
	ErrInvalidStrategy = errors.New("adaptive: invalid strategy")
	// ErrInvalidHint indicates an unrecognized execution hint.
	ErrInvalidHint = errors.New("adaptive: invalid hint")
	// ErrInvalidPolicy indicates a misconfigured adaptive execution policy.
	ErrInvalidPolicy = errors.New("adaptive: invalid policy")
)

// Strategy selects how an operation should be executed.
type Strategy string

const (
	// Sync runs fast, bounded operations synchronously in the current turn.
	Sync Strategy = "sync"
	// Background runs long-running builds, tests, or servers asynchronously.
	Background Strategy = "background"
	// Batched groups multi-file or multi-target reads/checks into bounded batches.
	Batched Strategy = "batched"
)

// Valid reports whether s is a recognized Strategy value.
func (s Strategy) Valid() bool {
	switch s {
	case Sync, Background, Batched:
		return true
	default:
		return false
	}
}

// String returns the canonical string representation of the strategy.
func (s Strategy) String() string {
	return string(s)
}

// ParseStrategy parses a case-insensitive strategy string.
func ParseStrategy(raw string) (Strategy, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "batch" {
		norm = string(Batched)
	}
	s := Strategy(norm)
	if !s.Valid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidStrategy, raw)
	}
	return s, nil
}

// Hint provides optional caller or classifier metadata about an operation.
type Hint string

const (
	HintNone        Hint = ""
	HintInteractive Hint = "interactive"
	HintLongRunning Hint = "long_running"
	HintServer      Hint = "server"
	HintBulkRead    Hint = "bulk_read"
	HintBulkCheck   Hint = "bulk_check"
)

// Valid reports whether h is a recognized Hint value.
func (h Hint) Valid() bool {
	switch h {
	case HintNone, HintInteractive, HintLongRunning, HintServer, HintBulkRead, HintBulkCheck:
		return true
	default:
		return false
	}
}

// Policy defines deterministic thresholds and rules for selecting an execution Strategy.
type Policy struct {
	SyncMaxEstimatedMS    int64         `json:"sync_max_estimated_ms"`
	BackgroundThresholdMS int64         `json:"background_threshold_ms"`
	BatchMinItems         int           `json:"batch_min_items"`
	DefaultBatchSize      int           `json:"default_batch_size"`
	MaxBatchSize          int           `json:"max_batch_size"`
	SyncTimeout           time.Duration `json:"sync_timeout"`
	BatchedTimeout        time.Duration `json:"batched_timeout"`
	BackgroundTimeout     time.Duration `json:"background_timeout"`
	LongRunningPatterns   []string      `json:"long_running_patterns"`
	BatchableTools        []string      `json:"batchable_tools"`
	AllowCallerOverride   bool          `json:"allow_caller_override"`
}

// DefaultPolicy returns the standard adaptive execution policy.
func DefaultPolicy() Policy {
	return Policy{
		SyncMaxEstimatedMS:    5000,
		BackgroundThresholdMS: 15000,
		BatchMinItems:         3,
		DefaultBatchSize:      8,
		MaxBatchSize:          32,
		SyncTimeout:           15 * time.Second,
		BatchedTimeout:        30 * time.Second,
		BackgroundTimeout:     10 * time.Minute,
		LongRunningPatterns: []string{
			"go test",
			"go build",
			"npm test",
			"npm run build",
			"npm run dev",
			"pnpm test",
			"pytest",
			"cargo test",
			"cargo build",
			"docker build",
			"make test",
			"make build",
			"vite",
			"webpack",
			"serve",
			"watch",
		},
		BatchableTools: []string{
			"file_read",
			"file_search",
			"file_stat",
			"read_file",
			"grep",
			"lint",
			"check",
		},
		AllowCallerOverride: true,
	}
}

// Validate checks that all policy thresholds and timeouts are coherent.
func (p Policy) Validate() error {
	if p.SyncMaxEstimatedMS <= 0 {
		return fmt.Errorf("%w: sync_max_estimated_ms must be positive", ErrInvalidPolicy)
	}
	if p.BackgroundThresholdMS < p.SyncMaxEstimatedMS {
		return fmt.Errorf("%w: background_threshold_ms (%d) must be >= sync_max_estimated_ms (%d)",
			ErrInvalidPolicy, p.BackgroundThresholdMS, p.SyncMaxEstimatedMS)
	}
	if p.BatchMinItems < 2 {
		return fmt.Errorf("%w: batch_min_items must be at least 2", ErrInvalidPolicy)
	}
	if p.DefaultBatchSize < 1 {
		return fmt.Errorf("%w: default_batch_size must be at least 1", ErrInvalidPolicy)
	}
	if p.MaxBatchSize < p.DefaultBatchSize {
		return fmt.Errorf("%w: max_batch_size (%d) must be >= default_batch_size (%d)",
			ErrInvalidPolicy, p.MaxBatchSize, p.DefaultBatchSize)
	}
	if p.SyncTimeout <= 0 || p.BatchedTimeout <= 0 || p.BackgroundTimeout <= 0 {
		return fmt.Errorf("%w: all strategy timeouts must be positive", ErrInvalidPolicy)
	}
	return nil
}

func (p Policy) clone() Policy {
	out := p
	out.LongRunningPatterns = normalizeLowerList(p.LongRunningPatterns)
	out.BatchableTools = normalizeLowerList(p.BatchableTools)
	return out
}

func normalizeLowerList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}
