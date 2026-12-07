// Package eval models and runs the E2E agent evaluation suite. It compares the
// Gemini Web + Gemini Harness candidate against terminal coding agents on
// coding, debugging, browser, and research tasks.
package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	// SuiteName identifies the report produced by this package.
	SuiteName = "E2E Agent Eval Suite"
	// HarnessVersion is the release under evaluation.
	HarnessVersion = "v0.2.0"
)

// Category is the task family used for scorecard breakdowns.
type Category string

const (
	CategoryCoding    Category = "coding"
	CategoryDebugging Category = "debugging"
	CategoryBrowser   Category = "browser"
	CategoryResearch  Category = "research"
)

// Categories is the fixed report order for per-category scores.
var Categories = []Category{CategoryCoding, CategoryDebugging, CategoryBrowser, CategoryResearch}

// Valid reports whether the category is part of the suite.
func (c Category) Valid() bool {
	for _, candidate := range Categories {
		if c == candidate {
			return true
		}
	}
	return false
}

// AgentKind separates the candidate from the terminal-agent baselines.
type AgentKind string

const (
	AgentCandidate AgentKind = "candidate"
	AgentBaseline  AgentKind = "baseline"
)

// Task is one reproducible evaluation prompt.
type Task struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Category Category `json:"category"`
	Prompt   string   `json:"prompt"`
}

// AgentInfo is the stable metadata recorded in reports.
type AgentInfo struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Version string    `json:"version,omitempty"`
	Kind    AgentKind `json:"kind"`
}

// Agent pairs report metadata with the executor that runs its tasks.
type Agent struct {
	AgentInfo
	Executor Executor
}

// Observation is what an executor reports for one task.
type Observation struct {
	Passed         bool         `json:"passed"`
	Turns          int          `json:"turns"`
	ToolCalls      int          `json:"tool_calls"`
	DurationMS     int64        `json:"duration_ms"`
	PeakRSSBytes   int64        `json:"peak_rss_bytes"`
	PeakCPUPercent float64      `json:"peak_cpu_percent"`
	UsageEvents    []UsageEvent `json:"usage_events,omitempty"`
	Output         string       `json:"output,omitempty"`
}

// UsageEvent records a Gemini Web usage or quota observation. Count defaults
// to one when an executor leaves it unset.
type UsageEvent struct {
	Kind   string `json:"kind"`
	Count  int    `json:"count,omitempty"`
	Detail string `json:"detail,omitempty"`
}

const (
	UsageRequest        = "request"
	UsageToken          = "token"
	UsageQuotaWarning   = "quota_warning"
	UsageQuotaExhausted = "quota_exhausted"
)

// Executor runs one task for one agent. Implementations may invoke a CLI,
// drive Gemini Web, or return a scripted observation in tests.
type Executor interface {
	Execute(ctx context.Context, task Task) (Observation, error)
}

// ExecutorFunc adapts a function to Executor.
type ExecutorFunc func(context.Context, Task) (Observation, error)

func (f ExecutorFunc) Execute(ctx context.Context, task Task) (Observation, error) {
	return f(ctx, task)
}

// DefaultAgents returns the comparison matrix: the Gemini Web + Harness
// candidate plus the terminal agents named by the v0.2.0 roadmap.
func DefaultAgents() []AgentInfo {
	return []AgentInfo{
		{ID: "gemini-web-harness", Name: "Gemini Web + Gemini Harness", Version: HarnessVersion, Kind: AgentCandidate},
		{ID: "claude-code", Name: "Claude Code", Kind: AgentBaseline},
		{ID: "pi", Name: "Pi", Kind: AgentBaseline},
		{ID: "omp", Name: "OMP", Kind: AgentBaseline},
		{ID: "codex", Name: "Codex", Kind: AgentBaseline},
		{ID: "agy", Name: "agy", Kind: AgentBaseline},
	}
}

// Result is one agent/task observation in the report.
type Result struct {
	AgentID        string       `json:"agent_id"`
	AgentName      string       `json:"agent_name"`
	AgentVersion   string       `json:"agent_version,omitempty"`
	AgentKind      AgentKind    `json:"agent_kind"`
	TaskID         string       `json:"task_id"`
	TaskName       string       `json:"task_name"`
	Category       Category     `json:"category"`
	Passed         bool         `json:"passed"`
	Turns          int          `json:"turns"`
	ToolCalls      int          `json:"tool_calls"`
	DurationMS     int64        `json:"duration_ms"`
	PeakRSSBytes   int64        `json:"peak_rss_bytes"`
	PeakCPUPercent float64      `json:"peak_cpu_percent"`
	UsageEvents    []UsageEvent `json:"usage_events"`
	Output         string       `json:"output,omitempty"`
	Error          string       `json:"error,omitempty"`
}

// CategoryScore is a pass-rate breakdown for one task family.
type CategoryScore struct {
	Category Category `json:"category"`
	Tasks    int      `json:"tasks"`
	Passed   int      `json:"passed"`
	PassRate float64  `json:"pass_rate"`
}

// UsageCount aggregates usage events by kind for a scorecard.
type UsageCount struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

// Scorecard summarizes one agent across every task.
type Scorecard struct {
	AgentID         string          `json:"agent_id"`
	AgentName       string          `json:"agent_name"`
	AgentVersion    string          `json:"agent_version,omitempty"`
	AgentKind       AgentKind       `json:"agent_kind"`
	Tasks           int             `json:"tasks"`
	Passed          int             `json:"passed"`
	PassRate        float64         `json:"pass_rate"`
	TotalTurns      int             `json:"total_turns"`
	TotalToolCalls  int             `json:"total_tool_calls"`
	TotalDurationMS int64           `json:"total_duration_ms"`
	PeakRSSBytes    int64           `json:"peak_rss_bytes"`
	PeakCPUPercent  float64         `json:"peak_cpu_percent"`
	Usage           []UsageCount    `json:"usage"`
	Categories      []CategoryScore `json:"categories"`
}

// Report is the deterministic JSON and Markdown source for a suite run.
type Report struct {
	Suite          string      `json:"suite"`
	HarnessVersion string      `json:"harness_version"`
	GeneratedAt    string      `json:"generated_at,omitempty"`
	TaskCount      int         `json:"task_count"`
	AgentCount     int         `json:"agent_count"`
	Results        []Result    `json:"results"`
	Scorecards     []Scorecard `json:"scorecards"`
}

// Runner executes tasks against agents and builds a deterministic report.
type Runner struct {
	Tasks          []Task
	Agents         []Agent
	HarnessVersion string
	GeneratedAt    string
	// Now supplies GeneratedAt when it is empty. Leave nil for byte-identical
	// reports across runs.
	Now func() time.Time
}

// Run validates the matrix, executes every agent/task pair, and returns a
// report sorted by agent ID and task ID.
func (r *Runner) Run(ctx context.Context) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.validate(); err != nil {
		return Report{}, err
	}
	version := r.HarnessVersion
	if version == "" {
		version = HarnessVersion
	}
	generated := r.GeneratedAt
	if generated == "" && r.Now != nil {
		generated = r.Now().UTC().Format(time.RFC3339)
	}
	results := make([]Result, 0, len(r.Agents)*len(r.Tasks))
	for _, agent := range r.Agents {
		for _, task := range r.Tasks {
			if err := ctx.Err(); err != nil {
				return Report{}, err
			}
			observation, err := agent.Executor.Execute(ctx, task)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Report{}, ctxErr
			}
			observation = normalizeObservation(observation)
			result := Result{
				AgentID: agent.ID, AgentName: agent.Name, AgentVersion: agent.Version, AgentKind: agent.Kind,
				TaskID: task.ID, TaskName: task.Name, Category: task.Category,
				Turns: observation.Turns, ToolCalls: observation.ToolCalls,
				DurationMS: observation.DurationMS, PeakRSSBytes: observation.PeakRSSBytes,
				PeakCPUPercent: observation.PeakCPUPercent, UsageEvents: observation.UsageEvents,
				Output: observation.Output,
			}
			if err != nil {
				result.Passed = false
				result.Error = err.Error()
			} else {
				result.Passed = observation.Passed
			}
			results = append(results, result)
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].AgentID != results[j].AgentID {
			return results[i].AgentID < results[j].AgentID
		}
		return results[i].TaskID < results[j].TaskID
	})
	report := Report{
		Suite: SuiteName, HarnessVersion: version, GeneratedAt: generated,
		TaskCount: len(r.Tasks), AgentCount: len(r.Agents),
		Results: results, Scorecards: buildScorecards(r.Agents, results),
	}
	return report, nil
}

func (r *Runner) validate() error {
	if len(r.Tasks) == 0 {
		return errors.New("eval runner requires at least one task")
	}
	if len(r.Agents) == 0 {
		return errors.New("eval runner requires at least one agent")
	}
	tasks := make(map[string]bool, len(r.Tasks))
	for _, task := range r.Tasks {
		if strings.TrimSpace(task.ID) == "" {
			return errors.New("eval task ID is required")
		}
		if tasks[task.ID] {
			return fmt.Errorf("duplicate eval task ID %q", task.ID)
		}
		tasks[task.ID] = true
		if !task.Category.Valid() {
			return fmt.Errorf("eval task %q has unknown category %q", task.ID, task.Category)
		}
	}
	agents := make(map[string]bool, len(r.Agents))
	for _, agent := range r.Agents {
		if strings.TrimSpace(agent.ID) == "" {
			return errors.New("eval agent ID is required")
		}
		if agents[agent.ID] {
			return fmt.Errorf("duplicate eval agent ID %q", agent.ID)
		}
		agents[agent.ID] = true
		if agent.Executor == nil {
			return fmt.Errorf("eval agent %q has no executor", agent.ID)
		}
	}
	return nil
}

func normalizeObservation(observation Observation) Observation {
	if observation.Turns < 0 {
		observation.Turns = 0
	}
	if observation.ToolCalls < 0 {
		observation.ToolCalls = 0
	}
	if observation.DurationMS < 0 {
		observation.DurationMS = 0
	}
	if observation.PeakRSSBytes < 0 {
		observation.PeakRSSBytes = 0
	}
	if observation.PeakCPUPercent < 0 || math.IsNaN(observation.PeakCPUPercent) || math.IsInf(observation.PeakCPUPercent, 0) {
		observation.PeakCPUPercent = 0
	}
	observation.PeakCPUPercent = math.Round(observation.PeakCPUPercent*100) / 100
	events := make([]UsageEvent, 0, len(observation.UsageEvents))
	for _, event := range observation.UsageEvents {
		event.Kind = strings.TrimSpace(event.Kind)
		if event.Kind == "" {
			event.Kind = "unknown"
		}
		if event.Count <= 0 {
			event.Count = 1
		}
		event.Detail = strings.TrimSpace(event.Detail)
		events = append(events, event)
	}
	observation.UsageEvents = events
	return observation
}

func buildScorecards(agents []Agent, results []Result) []Scorecard {
	ordered := append([]Agent(nil), agents...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	scorecards := make([]Scorecard, 0, len(ordered))
	for _, agent := range ordered {
		scorecard := Scorecard{
			AgentID: agent.ID, AgentName: agent.Name, AgentVersion: agent.Version, AgentKind: agent.Kind,
			Usage: make([]UsageCount, 0), Categories: make([]CategoryScore, 0, len(Categories)),
		}
		usage := make(map[string]int)
		categories := make(map[Category]CategoryScore, len(Categories))
		for _, category := range Categories {
			categories[category] = CategoryScore{Category: category}
		}
		for _, result := range results {
			if result.AgentID != agent.ID {
				continue
			}
			scorecard.Tasks++
			if result.Passed {
				scorecard.Passed++
			}
			scorecard.TotalTurns += result.Turns
			scorecard.TotalToolCalls += result.ToolCalls
			scorecard.TotalDurationMS += result.DurationMS
			if result.PeakRSSBytes > scorecard.PeakRSSBytes {
				scorecard.PeakRSSBytes = result.PeakRSSBytes
			}
			if result.PeakCPUPercent > scorecard.PeakCPUPercent {
				scorecard.PeakCPUPercent = result.PeakCPUPercent
			}
			for _, event := range result.UsageEvents {
				usage[event.Kind] += event.Count
			}
			category := categories[result.Category]
			category.Tasks++
			if result.Passed {
				category.Passed++
			}
			categories[result.Category] = category
		}
		scorecard.PassRate = passRate(scorecard.Passed, scorecard.Tasks)
		for _, category := range Categories {
			score := categories[category]
			score.PassRate = passRate(score.Passed, score.Tasks)
			scorecard.Categories = append(scorecard.Categories, score)
		}
		kinds := make([]string, 0, len(usage))
		for kind := range usage {
			kinds = append(kinds, kind)
		}
		sort.Strings(kinds)
		for _, kind := range kinds {
			scorecard.Usage = append(scorecard.Usage, UsageCount{Kind: kind, Count: usage[kind]})
		}
		scorecards = append(scorecards, scorecard)
	}
	return scorecards
}

func passRate(passed, tasks int) float64 {
	if tasks == 0 {
		return 0
	}
	return float64(passed) / float64(tasks)
}

// JSON returns the indented, deterministic report encoding.
func (r Report) JSON() ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// WriteJSON writes the deterministic JSON report.
func (r Report) WriteJSON(writer io.Writer) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(r)
}

// WriteMarkdown writes the deterministic human-readable scorecard.
func (r Report) WriteMarkdown(writer io.Writer) error {
	_, err := io.WriteString(writer, r.Markdown())
	return err
}

// Markdown renders the scorecard with stable agent, category, task, and usage
// ordering.
func (r Report) Markdown() string {
	var out strings.Builder
	suite := r.Suite
	if suite == "" {
		suite = SuiteName
	}
	version := r.HarnessVersion
	if version == "" {
		version = HarnessVersion
	}
	fmt.Fprintf(&out, "# %s\n\n", suite)
	fmt.Fprintf(&out, "**Harness:** Gemini Web + Gemini Harness %s  \n", version)
	if r.GeneratedAt != "" {
		fmt.Fprintf(&out, "**Generated:** %s  \n", r.GeneratedAt)
	}
	fmt.Fprintf(&out, "**Tasks:** %d · **Agents:** %d\n\n", r.TaskCount, r.AgentCount)

	out.WriteString("## Scorecard\n\n")
	out.WriteString("| Agent | Kind | Tasks | Passed | Pass rate | Turns | Tool calls | Wall (ms) | Peak RSS (MB) | Peak CPU (%) | Usage |\n")
	out.WriteString("| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |\n")
	for _, scorecard := range r.Scorecards {
		fmt.Fprintf(&out, "| %s | %s | %d | %d | %.1f%% | %d | %d | %d | %.2f | %.2f | %s |\n",
			markdownCell(agentLabel(scorecard.AgentName, scorecard.AgentVersion)), scorecard.AgentKind,
			scorecard.Tasks, scorecard.Passed, scorecard.PassRate*100,
			scorecard.TotalTurns, scorecard.TotalToolCalls, scorecard.TotalDurationMS,
			bytesToMB(scorecard.PeakRSSBytes), scorecard.PeakCPUPercent, usageCell(scorecard.Usage))
	}

	out.WriteString("\n## Category pass rates\n\n")
	out.WriteString("| Agent |")
	for _, category := range Categories {
		fmt.Fprintf(&out, " %s |", categoryTitle(category))
	}
	out.WriteString("\n| :--- |")
	for range Categories {
		out.WriteString(" ---: |")
	}
	out.WriteString("\n")
	for _, scorecard := range r.Scorecards {
		fmt.Fprintf(&out, "| %s |", markdownCell(agentLabel(scorecard.AgentName, scorecard.AgentVersion)))
		scores := make(map[Category]CategoryScore, len(scorecard.Categories))
		for _, score := range scorecard.Categories {
			scores[score.Category] = score
		}
		for _, category := range Categories {
			score := scores[category]
			if score.Tasks == 0 {
				out.WriteString(" — |")
				continue
			}
			fmt.Fprintf(&out, " %d/%d (%.1f%%) |", score.Passed, score.Tasks, score.PassRate*100)
		}
		out.WriteString("\n")
	}

	out.WriteString("\n## Task results\n\n")
	out.WriteString("| Agent | Task | Category | Result | Turns | Tool calls | Wall (ms) | Peak RSS (MB) | Peak CPU (%) | Usage | Error |\n")
	out.WriteString("| :--- | :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: | :--- | :--- |\n")
	for _, result := range r.Results {
		status := "FAIL"
		if result.Passed {
			status = "PASS"
		}
		task := result.TaskName
		if task == "" {
			task = result.TaskID
		}
		errorText := result.Error
		if errorText == "" {
			errorText = "—"
		}
		fmt.Fprintf(&out, "| %s | %s | %s | %s | %d | %d | %d | %.2f | %.2f | %s | %s |\n",
			markdownCell(agentLabel(result.AgentName, result.AgentVersion)), markdownCell(task), result.Category,
			status, result.Turns, result.ToolCalls, result.DurationMS, bytesToMB(result.PeakRSSBytes),
			result.PeakCPUPercent, usageCell(resultUsage(result.UsageEvents)), markdownCell(errorText))
	}
	return out.String()
}

func agentLabel(name, version string) string {
	if name == "" {
		name = "unknown"
	}
	if version == "" {
		return name
	}
	return name + " " + version
}

func categoryTitle(category Category) string {
	switch category {
	case CategoryCoding:
		return "Coding"
	case CategoryDebugging:
		return "Debugging"
	case CategoryBrowser:
		return "Browser"
	case CategoryResearch:
		return "Research"
	default:
		return string(category)
	}
}

func bytesToMB(bytes int64) float64 {
	return math.Round(float64(bytes)*100/(1<<20)) / 100
}

func resultUsage(events []UsageEvent) []UsageCount {
	counts := make(map[string]int)
	for _, event := range events {
		counts[event.Kind] += event.Count
	}
	kinds := make([]string, 0, len(counts))
	for kind := range counts {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	usage := make([]UsageCount, 0, len(kinds))
	for _, kind := range kinds {
		usage = append(usage, UsageCount{Kind: kind, Count: counts[kind]})
	}
	return usage
}

func usageCell(usage []UsageCount) string {
	if len(usage) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(usage))
	for _, item := range usage {
		parts = append(parts, fmt.Sprintf("%s=%d", item.Kind, item.Count))
	}
	return markdownCell(strings.Join(parts, ", "))
}

func markdownCell(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "|", "\\|")
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}
