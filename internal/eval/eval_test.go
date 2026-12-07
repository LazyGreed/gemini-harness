package eval

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func testTasks() []Task {
	return []Task{
		{ID: "coding-fix", Name: "Fix a failing test", Category: CategoryCoding, Prompt: "Fix the failing Go test."},
		{ID: "debug-nil", Name: "Debug a nil dereference", Category: CategoryDebugging, Prompt: "Find and fix the nil dereference."},
		{ID: "browser-login", Name: "Verify browser login", Category: CategoryBrowser, Prompt: "Verify the login flow in the browser."},
		{ID: "research-mcp", Name: "Research MCP cancellation", Category: CategoryResearch, Prompt: "Summarize MCP cancellation semantics."},
	}
}

func testObservation(agent, task string) Observation {
	base := Observation{
		Passed:         true,
		Turns:          2,
		ToolCalls:      3,
		DurationMS:     100,
		PeakRSSBytes:   32 << 20,
		PeakCPUPercent: 40,
		UsageEvents:    []UsageEvent{{Kind: UsageRequest, Count: 2}},
	}
	switch agent + "/" + task {
	case "harness/coding-fix", "harness/debug-nil", "harness/research-mcp":
	case "harness/browser-login":
		base.Passed = false
	case "claude-code/coding-fix":
		base.PeakRSSBytes = 128 << 20
		base.PeakCPUPercent = 91.234
		base.UsageEvents = append(base.UsageEvents, UsageEvent{Kind: UsageQuotaWarning})
	default:
		base.Passed = false
	}
	return base
}

func testAgents(executor func(agent, task string) Observation, reverse bool) []Agent {
	agents := []Agent{
		{
			AgentInfo: AgentInfo{ID: "harness", Name: "Gemini Web + Gemini Harness", Version: HarnessVersion, Kind: AgentCandidate},
			Executor: ExecutorFunc(func(_ context.Context, task Task) (Observation, error) {
				return executor("harness", task.ID), nil
			}),
		},
		{
			AgentInfo: AgentInfo{ID: "claude-code", Name: "Claude Code", Kind: AgentBaseline},
			Executor: ExecutorFunc(func(_ context.Context, task Task) (Observation, error) {
				return executor("claude-code", task.ID), nil
			}),
		},
	}
	if reverse {
		for left, right := 0, len(agents)-1; left < right; left, right = left+1, right-1 {
			agents[left], agents[right] = agents[right], agents[left]
		}
	}
	return agents
}

func scorecard(t *testing.T, report Report, id string) Scorecard {
	t.Helper()
	for _, card := range report.Scorecards {
		if card.AgentID == id {
			return card
		}
	}
	t.Fatalf("missing scorecard for %q: %+v", id, report.Scorecards)
	return Scorecard{}
}

func TestRunnerAggregatesScorecard(t *testing.T) {
	runner := Runner{
		Tasks:       testTasks(),
		Agents:      testAgents(testObservation, false),
		GeneratedAt: "2026-12-07T00:00:00Z",
	}
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Suite != SuiteName || report.HarnessVersion != HarnessVersion || report.TaskCount != 4 || report.AgentCount != 2 {
		t.Fatalf("unexpected report header: %+v", report)
	}
	if len(report.Results) != 8 || len(report.Scorecards) != 2 {
		t.Fatalf("incomplete matrix: %d results, %d scorecards", len(report.Results), len(report.Scorecards))
	}
	if report.Results[0].AgentID != "claude-code" || report.Results[0].TaskID != "browser-login" {
		t.Fatalf("results are not sorted by agent and task: %+v", report.Results[0])
	}

	harness := scorecard(t, report, "harness")
	if harness.Tasks != 4 || harness.Passed != 3 || harness.PassRate != 0.75 {
		t.Fatalf("unexpected harness totals: %+v", harness)
	}
	if harness.TotalTurns != 8 || harness.TotalToolCalls != 12 || harness.TotalDurationMS != 400 {
		t.Fatalf("unexpected harness effort totals: %+v", harness)
	}
	if harness.Usage[0].Kind != UsageRequest || harness.Usage[0].Count != 8 {
		t.Fatalf("usage events were not aggregated: %+v", harness.Usage)
	}
	if len(harness.Categories) != len(Categories) {
		t.Fatalf("missing category breakdown: %+v", harness.Categories)
	}
	for index, category := range Categories {
		if harness.Categories[index].Category != category || harness.Categories[index].Tasks != 1 {
			t.Fatalf("category order or count is wrong: %+v", harness.Categories)
		}
	}
	if harness.Categories[2].Passed != 0 || harness.Categories[2].PassRate != 0 {
		t.Fatalf("browser failure was not reflected: %+v", harness.Categories[2])
	}

	claude := scorecard(t, report, "claude-code")
	if claude.Passed != 1 || claude.PassRate != 0.25 {
		t.Fatalf("unexpected baseline totals: %+v", claude)
	}
	if claude.PeakRSSBytes != 128<<20 || claude.PeakCPUPercent != 91.23 {
		t.Fatalf("peak resource usage was not aggregated or rounded: %+v", claude)
	}
	if len(claude.Usage) != 2 || claude.Usage[0].Kind != UsageQuotaWarning || claude.Usage[1].Kind != UsageRequest {
		t.Fatalf("usage summary is not sorted by kind: %+v", claude.Usage)
	}
}

func TestReportIsDeterministic(t *testing.T) {
	build := func(reverse bool) Report {
		tasks := testTasks()
		if reverse {
			for left, right := 0, len(tasks)-1; left < right; left, right = left+1, right-1 {
				tasks[left], tasks[right] = tasks[right], tasks[left]
			}
		}
		report, err := (&Runner{
			Tasks: tasks, Agents: testAgents(testObservation, reverse),
			GeneratedAt: "2026-12-07T00:00:00Z",
		}).Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	first, second := build(false), build(true)
	firstJSON, err := first.JSON()
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := second.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("JSON changed with input order:\n%s\n%s", firstJSON, secondJSON)
	}
	if first.Markdown() != second.Markdown() {
		t.Fatalf("Markdown changed with input order:\n%s\n%s", first.Markdown(), second.Markdown())
	}
	markdown := first.Markdown()
	for _, expected := range []string{
		"# " + SuiteName,
		"| Agent | Kind | Tasks | Passed | Pass rate |",
		"## Category pass rates",
		"| Agent | Coding | Debugging | Browser | Research |",
		"Claude Code | baseline | 4 | 1 | 25.0%",
		"Gemini Web + Gemini Harness v0.2.0 | candidate | 4 | 3 | 75.0%",
	} {
		if !strings.Contains(markdown, expected) {
			t.Fatalf("Markdown missing %q:\n%s", expected, markdown)
		}
	}
}

func TestExecutorErrorIsRecordedWithoutAborting(t *testing.T) {
	runner := Runner{
		Tasks: []Task{{ID: "coding-fix", Name: "Fix a failing test", Category: CategoryCoding}},
		Agents: []Agent{{
			AgentInfo: AgentInfo{ID: "harness", Name: "Gemini Web + Gemini Harness", Kind: AgentCandidate},
			Executor: ExecutorFunc(func(context.Context, Task) (Observation, error) {
				return Observation{Passed: true, Turns: 1}, errors.New("agent crashed")
			}),
		}},
	}
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != 1 || report.Results[0].Passed || report.Results[0].Error != "agent crashed" {
		t.Fatalf("executor failure was not recorded: %+v", report.Results)
	}
	if card := report.Scorecards[0]; card.Passed != 0 || card.PassRate != 0 {
		t.Fatalf("failed task was counted as a pass: %+v", card)
	}
	if _, err := (&Runner{}).Run(context.Background()); err == nil {
		t.Fatal("empty runner was accepted")
	}
}

func TestRunnerHonorsCancellationAndValidation(t *testing.T) {
	runner := Runner{
		Tasks:  []Task{{ID: "coding-fix", Category: CategoryCoding}},
		Agents: []Agent{{AgentInfo: AgentInfo{ID: "harness"}, Executor: ExecutorFunc(func(context.Context, Task) (Observation, error) { return Observation{}, nil })}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runner.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was ignored: %v", err)
	}
	for _, test := range []struct {
		name   string
		runner Runner
	}{
		{"duplicate-task", Runner{Tasks: []Task{{ID: "x", Category: CategoryCoding}, {ID: "x", Category: CategoryCoding}}, Agents: runner.Agents}},
		{"bad-category", Runner{Tasks: []Task{{ID: "x", Category: "unknown"}}, Agents: runner.Agents}},
		{"duplicate-agent", Runner{Tasks: runner.Tasks, Agents: []Agent{runner.Agents[0], runner.Agents[0]}}},
		{"nil-executor", Runner{Tasks: runner.Tasks, Agents: []Agent{{AgentInfo: AgentInfo{ID: "x"}}}}},
	} {
		if _, err := test.runner.Run(context.Background()); err == nil {
			t.Fatalf("%s was accepted", test.name)
		}
	}
}

func TestDefaultAgentsAndCategories(t *testing.T) {
	agents := DefaultAgents()
	if len(agents) != 6 {
		t.Fatalf("unexpected comparison matrix size: %+v", agents)
	}
	expected := []string{"gemini-web-harness", "claude-code", "pi", "omp", "codex", "agy"}
	for index, id := range expected {
		if agents[index].ID != id {
			t.Fatalf("unexpected agent order: %+v", agents)
		}
		if index == 0 {
			if agents[index].Kind != AgentCandidate || agents[index].Version != HarnessVersion {
				t.Fatalf("harness candidate metadata is wrong: %+v", agents[index])
			}
			continue
		}
		if agents[index].Kind != AgentBaseline {
			t.Fatalf("terminal agent is not a baseline: %+v", agents[index])
		}
	}
	wantCategories := []Category{CategoryCoding, CategoryDebugging, CategoryBrowser, CategoryResearch}
	if len(Categories) != len(wantCategories) {
		t.Fatalf("unexpected category set: %+v", Categories)
	}
	for index, category := range wantCategories {
		if Categories[index] != category || !category.Valid() {
			t.Fatalf("unexpected category order: %+v", Categories)
		}
	}
}

func TestObservationNormalization(t *testing.T) {
	runner := Runner{
		Tasks: []Task{{ID: "coding-fix", Category: CategoryCoding}},
		Agents: []Agent{{
			AgentInfo: AgentInfo{ID: "harness", Name: "Harness"},
			Executor: ExecutorFunc(func(context.Context, Task) (Observation, error) {
				return Observation{
					Passed: true, Turns: -2, ToolCalls: -1, DurationMS: -5, PeakRSSBytes: -7,
					PeakCPUPercent: math.NaN(),
					UsageEvents:    []UsageEvent{{Kind: "  ", Count: 0}, {Kind: UsageToken, Count: -3}},
				}, nil
			}),
		}},
		GeneratedAt: "2026-12-07T00:00:00Z",
	}
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result := report.Results[0]
	if result.Turns != 0 || result.ToolCalls != 0 || result.DurationMS != 0 || result.PeakRSSBytes != 0 || result.PeakCPUPercent != 0 {
		t.Fatalf("negative observations were not normalized: %+v", result)
	}
	if len(result.UsageEvents) != 2 || result.UsageEvents[0].Kind != "unknown" || result.UsageEvents[1].Count != 1 {
		t.Fatalf("usage events were not normalized: %+v", result.UsageEvents)
	}
	if _, err := report.JSON(); err != nil {
		t.Fatalf("normalized report is not JSON-encodable: %v", err)
	}
}

func TestRunnerUsesNowWhenGeneratedAtIsEmpty(t *testing.T) {
	runner := Runner{
		Tasks:  []Task{{ID: "coding-fix", Category: CategoryCoding}},
		Agents: []Agent{{AgentInfo: AgentInfo{ID: "harness"}, Executor: ExecutorFunc(func(context.Context, Task) (Observation, error) { return Observation{}, nil })}},
		Now: func() time.Time {
			return time.Date(2026, 12, 7, 1, 2, 3, 0, time.FixedZone("test", 3600))
		},
	}
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.GeneratedAt != "2026-12-07T00:02:03Z" {
		t.Fatalf("injected clock was not normalized to UTC: %q", report.GeneratedAt)
	}
}
