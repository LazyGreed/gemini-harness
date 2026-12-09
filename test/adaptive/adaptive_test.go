package adaptive_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/adaptive"
)

func TestStrategyParsingAndPolicyValidation(t *testing.T) {
	for _, raw := range []string{"sync", "BACKGROUND", " batched "} {
		s, err := adaptive.ParseStrategy(raw)
		if err != nil || !s.Valid() {
			t.Fatalf("ParseStrategy(%q) failed: %q err=%v", raw, s, err)
		}
	}
	if _, err := adaptive.ParseStrategy("invalid"); !errors.Is(err, adaptive.ErrInvalidStrategy) {
		t.Fatalf("expected ErrInvalidStrategy, got %v", err)
	}

	pol := adaptive.DefaultPolicy()
	if err := pol.Validate(); err != nil {
		t.Fatalf("DefaultPolicy should be valid: %v", err)
	}

	bad := pol
	bad.BackgroundThresholdMS = bad.SyncMaxEstimatedMS - 1
	if _, err := adaptive.NewPlanner(bad); !errors.Is(err, adaptive.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy for inverted thresholds, got %v", err)
	}
}

func TestPlannerDeterministicDecisions(t *testing.T) {
	planner := adaptive.DefaultPlanner()

	// 1. Fast bounded operation -> Sync.
	fast := planner.Decide(adaptive.RequestProfile{
		ToolName:          "file_read",
		EstimatedMS:       200,
		ItemCount:         1,
		BackgroundAllowed: true,
		Batchable:         true,
	})
	if fast.Strategy != adaptive.Sync || fast.Reason == "" || fast.Timeout <= 0 {
		t.Fatalf("expected Sync for fast op, got %+v", fast)
	}

	// 2. Long-running build/test/server -> Background when allowed.
	bgByCmd := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "go test -race ./...",
		BackgroundAllowed: true,
	})
	if bgByCmd.Strategy != adaptive.Background || !strings.Contains(bgByCmd.Reason, "go test") {
		t.Fatalf("expected Background for go test, got %+v", bgByCmd)
	}

	bgByEst := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "custom-tool",
		EstimatedMS:       30000,
		BackgroundAllowed: true,
	})
	if bgByEst.Strategy != adaptive.Background {
		t.Fatalf("expected Background for high estimated duration, got %+v", bgByEst)
	}

	// Disallowed background falls back to Sync with clear reason.
	noBg := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "go test ./...",
		EstimatedMS:       30000,
		BackgroundAllowed: false,
	})
	if noBg.Strategy != adaptive.Sync || !strings.Contains(noBg.Reason, "disallowed") {
		t.Fatalf("expected Sync fallback when background disallowed, got %+v", noBg)
	}

	// 3. Multi-target reads/checks -> Batched with deterministic BatchSize.
	batched := planner.Decide(adaptive.RequestProfile{
		ToolName:  "file_read",
		ItemCount: 12,
		Batchable: true,
	})
	if batched.Strategy != adaptive.Batched || batched.BatchSize != 8 {
		t.Fatalf("expected Batched with BatchSize=8, got %+v", batched)
	}

	// Determinism check: repeated calls yield identical decisions.
	for range 10 {
		again := planner.Decide(adaptive.RequestProfile{
			ToolName:  "file_read",
			ItemCount: 12,
			Batchable: true,
		})
		if again != batched {
			t.Fatalf("non-deterministic decision: %+v vs %+v", again, batched)
		}
	}
}

func TestPlannerHintsAndCallerOverrides(t *testing.T) {
	pol := adaptive.DefaultPolicy()
	pol.SyncTimeout = 5 * time.Second
	planner, err := adaptive.NewPlanner(pol)
	if err != nil {
		t.Fatalf("NewPlanner: %v", err)
	}

	// Server hint -> Background when allowed.
	srv := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "my-daemon",
		BackgroundAllowed: true,
		Hints:             []adaptive.Hint{adaptive.HintServer},
	})
	if srv.Strategy != adaptive.Background {
		t.Fatalf("expected Background for server hint, got %+v", srv)
	}

	// Interactive hint -> Sync even for long command.
	inter := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "go test ./...",
		BackgroundAllowed: true,
		Hints:             []adaptive.Hint{adaptive.HintInteractive},
	})
	if inter.Strategy != adaptive.Sync || inter.Timeout != 5*time.Second {
		t.Fatalf("expected Sync for interactive hint, got %+v", inter)
	}

	// Caller override to Sync on long-running command.
	overrideSync := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "go test ./...",
		BackgroundAllowed: true,
		CallerPreference:  adaptive.Sync,
	})
	if overrideSync.Strategy != adaptive.Sync || !overrideSync.Overridden {
		t.Fatalf("expected overridden Sync, got %+v", overrideSync)
	}

	// Caller override to Background when disallowed falls back to Sync cleanly.
	overrideDenied := planner.Decide(adaptive.RequestProfile{
		ToolName:          "shell_exec",
		Command:           "echo hi",
		BackgroundAllowed: false,
		CallerPreference:  adaptive.Background,
	})
	if overrideDenied.Strategy != adaptive.Sync || overrideDenied.Overridden {
		t.Fatalf("expected non-overridden Sync fallback, got %+v", overrideDenied)
	}

	// Caller override to Batched on batchable multi-item request.
	overrideBatch := planner.Decide(adaptive.RequestProfile{
		ToolName:         "custom_check",
		ItemCount:        2,
		Batchable:        true,
		CallerPreference: adaptive.Batched,
	})
	if overrideBatch.Strategy != adaptive.Batched || !overrideBatch.Overridden || overrideBatch.BatchSize != 2 {
		t.Fatalf("expected overridden Batched with BatchSize=2, got %+v", overrideBatch)
	}
}
