package adaptive

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// RequestProfile describes the characteristics of an operation to be scheduled.
type RequestProfile struct {
	ToolName          string   `json:"tool_name"`
	Command           string   `json:"command,omitempty"`
	EstimatedMS       int64    `json:"estimated_ms,omitempty"`
	ItemCount         int      `json:"item_count,omitempty"`
	CallerPreference  Strategy `json:"caller_preference,omitempty"`
	BackgroundAllowed bool     `json:"background_allowed"`
	Batchable         bool     `json:"batchable"`
	Hints             []Hint   `json:"hints,omitempty"`
}

// Decision is the deterministic execution plan returned by Planner.Decide.
type Decision struct {
	Strategy   Strategy      `json:"strategy"`
	Timeout    time.Duration `json:"timeout"`
	Reason     string        `json:"reason"`
	BatchSize  int           `json:"batch_size,omitempty"`
	Overridden bool          `json:"overridden,omitempty"`
}

// Planner deterministically selects an execution Strategy from a Policy and RequestProfile.
type Planner struct {
	policy Policy
}

// NewPlanner constructs a validated Planner from policy.
func NewPlanner(policy Policy) (*Planner, error) {
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("create adaptive planner: %w", err)
	}
	return &Planner{policy: policy.clone()}, nil
}

// DefaultPlanner returns a Planner configured with DefaultPolicy.
func DefaultPlanner() *Planner {
	return &Planner{policy: DefaultPolicy().clone()}
}

// Policy returns a defensive copy of the planner's active policy.
func (p *Planner) Policy() Policy {
	return p.policy.clone()
}

// Decide deterministically chooses Sync, Background, or Batched for profile.
func (p *Planner) Decide(profile RequestProfile) Decision {
	if p.policy.AllowCallerOverride && profile.CallerPreference.Valid() {
		if dec, ok := p.decideOverride(profile); ok {
			return dec
		}
	}

	if hasHint(profile.Hints, HintInteractive) {
		return Decision{
			Strategy: Sync,
			Timeout:  p.policy.SyncTimeout,
			Reason:   "interactive hint requires synchronous execution",
		}
	}

	if profile.BackgroundAllowed && (hasHint(profile.Hints, HintServer) || hasHint(profile.Hints, HintLongRunning)) {
		return Decision{
			Strategy: Background,
			Timeout:  p.policy.BackgroundTimeout,
			Reason:   "long-running or server hint qualifies for background execution",
		}
	}

	isBatchable := profile.Batchable || p.isBatchableTool(profile.ToolName)
	if isBatchable && (hasHint(profile.Hints, HintBulkRead) || hasHint(profile.Hints, HintBulkCheck)) && profile.ItemCount >= 2 {
		return Decision{
			Strategy:  Batched,
			Timeout:   p.policy.BatchedTimeout,
			Reason:    fmt.Sprintf("bulk hint with %d items qualifies for batched execution", profile.ItemCount),
			BatchSize: p.computeBatchSize(profile.ItemCount),
		}
	}

	if profile.BackgroundAllowed {
		if profile.EstimatedMS >= p.policy.BackgroundThresholdMS {
			return Decision{
				Strategy: Background,
				Timeout:  p.policy.BackgroundTimeout,
				Reason:   fmt.Sprintf("estimated duration %dms meets background threshold %dms", profile.EstimatedMS, p.policy.BackgroundThresholdMS),
			}
		}
		if matched, ok := p.matchLongRunningCommand(profile.Command); ok {
			return Decision{
				Strategy: Background,
				Timeout:  p.policy.BackgroundTimeout,
				Reason:   fmt.Sprintf("command matches long-running pattern %q", matched),
			}
		}
	}

	if isBatchable && profile.ItemCount >= p.policy.BatchMinItems {
		return Decision{
			Strategy:  Batched,
			Timeout:   p.policy.BatchedTimeout,
			Reason:    fmt.Sprintf("batchable operation with %d items meets minimum %d", profile.ItemCount, p.policy.BatchMinItems),
			BatchSize: p.computeBatchSize(profile.ItemCount),
		}
	}

	if profile.EstimatedMS > p.policy.SyncMaxEstimatedMS && !profile.BackgroundAllowed {
		return Decision{
			Strategy: Sync,
			Timeout:  p.policy.SyncTimeout,
			Reason:   fmt.Sprintf("estimated duration %dms exceeds sync target but background is disallowed", profile.EstimatedMS),
		}
	}

	return Decision{
		Strategy: Sync,
		Timeout:  p.policy.SyncTimeout,
		Reason:   "fast bounded operation defaults to synchronous execution",
	}
}

func (p *Planner) decideOverride(profile RequestProfile) (Decision, bool) {
	switch profile.CallerPreference {
	case Sync:
		return Decision{
			Strategy:   Sync,
			Timeout:    p.policy.SyncTimeout,
			Reason:     "caller override selected synchronous execution",
			Overridden: true,
		}, true
	case Background:
		if !profile.BackgroundAllowed {
			return Decision{
				Strategy: Sync,
				Timeout:  p.policy.SyncTimeout,
				Reason:   "caller requested background execution but background is disallowed; falling back to sync",
			}, true
		}
		return Decision{
			Strategy:   Background,
			Timeout:    p.policy.BackgroundTimeout,
			Reason:     "caller override selected background execution",
			Overridden: true,
		}, true
	case Batched:
		isBatchable := profile.Batchable || p.isBatchableTool(profile.ToolName)
		if !isBatchable && profile.ItemCount <= 1 {
			return Decision{
				Strategy: Sync,
				Timeout:  p.policy.SyncTimeout,
				Reason:   "caller requested batched execution for non-batchable single-item operation; falling back to sync",
			}, true
		}
		return Decision{
			Strategy:   Batched,
			Timeout:    p.policy.BatchedTimeout,
			Reason:     "caller override selected batched execution",
			BatchSize:  p.computeBatchSize(max(profile.ItemCount, 1)),
			Overridden: true,
		}, true
	default:
		return Decision{}, false
	}
}

func (p *Planner) isBatchableTool(toolName string) bool {
	norm := strings.ToLower(strings.TrimSpace(toolName))
	if norm == "" {
		return false
	}
	return slices.Contains(p.policy.BatchableTools, norm)
}

func (p *Planner) matchLongRunningCommand(command string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(command))
	if norm == "" {
		return "", false
	}
	for _, pat := range p.policy.LongRunningPatterns {
		if strings.Contains(norm, pat) {
			return pat, true
		}
	}
	return "", false
}

func (p *Planner) computeBatchSize(itemCount int) int {
	if itemCount <= 0 {
		return 1
	}
	size := min(itemCount, p.policy.DefaultBatchSize)
	if size > p.policy.MaxBatchSize {
		size = p.policy.MaxBatchSize
	}
	if size < 1 {
		return 1
	}
	return size
}

func hasHint(hints []Hint, target Hint) bool {
	return slices.Contains(hints, target)
}
