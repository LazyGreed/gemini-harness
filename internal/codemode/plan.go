package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultReadToolName            = "file_read"
	defaultParallelReadConcurrency = 4
	maxParallelReadConcurrency     = 16
)

var (
	// ErrInvalidPlan indicates a malformed structured execution plan.
	ErrInvalidPlan = errors.New("codemode: invalid plan")
	// ErrBudgetExceeded indicates a plan or script exceeded its tool-call budget.
	ErrBudgetExceeded = errors.New("codemode: max_tool_calls exceeded")
)

// Condition defines a deterministic predicate evaluated against intermediate variables.
type Condition struct {
	Var       string `json:"var"`
	Exists    *bool  `json:"exists,omitempty"`
	Truthy    *bool  `json:"truthy,omitempty"`
	Equals    any    `json:"equals,omitempty"`
	HasEquals bool   `json:"-"`
	NotEquals any    `json:"not_equals,omitempty"`
	Contains  string `json:"contains,omitempty"`
}

// Evaluate tests the condition against vars.
func (c Condition) Evaluate(vars *VarStore) bool {
	if vars == nil {
		return false
	}
	val, exists := vars.LookupPath(c.Var)
	if c.Exists != nil {
		if exists != *c.Exists {
			return false
		}
	}
	if c.Truthy != nil {
		if isTruthy(val, exists) != *c.Truthy {
			return false
		}
	}
	if c.HasEquals || c.Equals != nil {
		if !exists || !valuesEqual(val, c.Equals) {
			return false
		}
	}
	if c.NotEquals != nil {
		if exists && valuesEqual(val, c.NotEquals) {
			return false
		}
	}
	if c.Contains != "" {
		if !exists || !strings.Contains(fmt.Sprint(val), c.Contains) {
			return false
		}
	}
	if c.Exists == nil && c.Truthy == nil && !c.HasEquals && c.Equals == nil && c.NotEquals == nil && c.Contains == "" {
		return isTruthy(val, exists)
	}
	return true
}

// ParallelReadItem records the deterministic per-path outcome of a bounded parallel read.
type ParallelReadItem struct {
	Path   string `json:"path"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Step describes one operation in a structured Codemode Plan.
type Step struct {
	ID              string         `json:"id,omitempty"`
	Tool            string         `json:"tool,omitempty"`
	Args            map[string]any `json:"args,omitempty"`
	ParallelReads   []string       `json:"parallel_reads,omitempty"`
	ReadTool        string         `json:"read_tool,omitempty"`
	MaxConcurrency  int            `json:"max_concurrency,omitempty"`
	When            *Condition     `json:"when,omitempty"`
	SaveAs          string         `json:"save_as,omitempty"`
	Select          []string       `json:"select,omitempty"`
	ContinueOnError bool           `json:"continue_on_error,omitempty"`
}

// Plan defines a structured multi-step Codemode workflow with budgets, variables,
// conditional execution, bounded parallel reads, and selective output filtering.
type Plan struct {
	Steps        []Step         `json:"steps"`
	Vars         map[string]any `json:"vars,omitempty"`
	TimeoutSec   int            `json:"timeout_sec,omitempty"`
	MaxToolCalls int            `json:"max_tool_calls,omitempty"`
	Select       []string       `json:"select,omitempty"`
	ProjectID    string         `json:"project_id,omitempty"`
}

// StepResult captures the outcome of a single Plan step.
type StepResult struct {
	ID      string `json:"id"`
	Tool    string `json:"tool,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Error   string `json:"error,omitempty"`
}

// PlanResult captures the final outcome of Runner.RunPlan.
type PlanResult struct {
	OK          bool           `json:"ok"`
	TimedOut    bool           `json:"timed_out,omitempty"`
	Canceled    bool           `json:"canceled,omitempty"`
	ToolCalls   int            `json:"tool_calls"`
	DurationSec float64        `json:"duration_sec"`
	Steps       []StepResult   `json:"steps"`
	Output      any            `json:"output,omitempty"`
	Vars        map[string]any `json:"vars,omitempty"`
	Error       string         `json:"error,omitempty"`
}

// RunPlan executes a structured Plan while enforcing timeout and call-count budgets.
func (r *Runner) RunPlan(ctx context.Context, plan Plan) (*PlanResult, error) {
	if len(plan.Steps) == 0 {
		return nil, fmt.Errorf("%w: at least one step is required", ErrInvalidPlan)
	}
	timeoutSec := clampBudget(plan.TimeoutSec, defaultTimeoutSec, 1, maxTimeoutSec)
	maxCalls := clampBudget(plan.MaxToolCalls, defaultMaxCalls, 1, maxAllowedCalls)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	vars := NewVarStore(plan.Vars)
	defaultProjectID := strings.TrimSpace(plan.ProjectID)
	var callsUsed atomic.Int32
	started := time.Now()
	results := make([]StepResult, 0, len(plan.Steps))

	var (
		lastOutput any
		planOK     = true
		planErrMsg string
	)

	for idx, step := range plan.Steps {
		stepID := strings.TrimSpace(step.ID)
		if stepID == "" {
			stepID = fmt.Sprintf("step_%d", idx+1)
		}

		if err := runCtx.Err(); err != nil {
			planOK = false
			planErrMsg = err.Error()
			results = append(results, StepResult{ID: stepID, Tool: step.Tool, OK: false, Error: err.Error()})
			break
		}

		if step.When != nil && !step.When.Evaluate(vars) {
			results = append(results, StepResult{ID: stepID, Tool: step.Tool, Skipped: true, OK: true})
			continue
		}

		var (
			stepOut    any
			stepErr    error
			stepOK     = true
			stepErrMsg string
			tool       = strings.TrimSpace(step.Tool)
		)

		if len(step.ParallelReads) > 0 {
			readTool := strings.TrimSpace(step.ReadTool)
			if readTool == "" {
				readTool = defaultReadToolName
			}
			tool = readTool
			resolvedPaths := make([]string, len(step.ParallelReads))
			for i, p := range step.ParallelReads {
				resolved := vars.Interpolate(p)
				if s, ok := resolved.(string); ok {
					resolvedPaths[i] = s
				} else {
					resolvedPaths[i] = fmt.Sprint(resolved)
				}
			}
			stepArgs := vars.InterpolateMap(step.Args)
			items, err := r.executeParallelReads(runCtx, resolvedPaths, readTool, step.MaxConcurrency, maxCalls, &callsUsed, defaultProjectID, stepArgs)
			if err != nil {
				stepErr = err
			} else {
				projected := make([]any, len(items))
				for i, item := range items {
					entry := map[string]any{
						"path": item.Path,
						"ok":   item.OK,
					}
					if item.OK {
						entry["result"] = SelectFields(item.Result, step.Select)
					} else {
						entry["error"] = item.Error
						if stepOK {
							stepOK = false
							stepErrMsg = item.Error
						}
					}
					projected[i] = entry
				}
				stepOut = projected
			}
		} else {
			if tool == "" {
				return nil, fmt.Errorf("%w: step %q requires tool or parallel_reads", ErrInvalidPlan, stepID)
			}
			if tool == "codemode" {
				stepErr = errors.New("nested codemode calls are forbidden")
			} else if !reserveCallBudget(&callsUsed, 1, maxCalls) {
				stepErr = fmt.Errorf("%w (%d)", ErrBudgetExceeded, maxCalls)
			} else {
				resolvedArgs := vars.InterpolateMap(step.Args)
				if defaultProjectID != "" {
					if resolvedArgs == nil {
						resolvedArgs = map[string]any{}
					}
					if _, hasPID := resolvedArgs["project_id"]; !hasPID {
						resolvedArgs["project_id"] = defaultProjectID
					}
				}
				res, err := r.invoke(runCtx, tool, resolvedArgs)
				if err != nil {
					stepErr = err
				} else {
					stepOK, stepErrMsg = resultStatus(res)
					stepOut = SelectFields(res, step.Select)
				}
			}
		}

		if stepErr != nil {
			results = append(results, StepResult{
				ID:    stepID,
				Tool:  tool,
				OK:    false,
				Error: stepErr.Error(),
			})
			if !step.ContinueOnError {
				planOK = false
				planErrMsg = stepErr.Error()
				break
			}
			continue
		}

		if strings.TrimSpace(step.SaveAs) != "" {
			if err := vars.Set(step.SaveAs, stepOut); err != nil {
				return nil, fmt.Errorf("bind variable %q: %w", step.SaveAs, err)
			}
		}
		lastOutput = stepOut
		results = append(results, StepResult{
			ID:     stepID,
			Tool:   tool,
			OK:     stepOK,
			Result: stepOut,
			Error:  stepErrMsg,
		})
		if !stepOK && !step.ContinueOnError {
			planOK = false
			planErrMsg = stepErrMsg
			break
		}
	}

	ctxErr := runCtx.Err()
	timedOut := !planOK && errors.Is(ctxErr, context.DeadlineExceeded)
	canceled := !planOK && !timedOut && errors.Is(ctxErr, context.Canceled)
	if !planOK && planErrMsg == "" {
		if timedOut {
			planErrMsg = fmt.Sprintf("codemode plan timed out after %ds", timeoutSec)
		} else if canceled {
			planErrMsg = "codemode plan canceled"
		}
	}

	finalOut := SelectFields(lastOutput, plan.Select)
	return &PlanResult{
		OK:          planOK,
		TimedOut:    timedOut,
		Canceled:    canceled,
		ToolCalls:   int(callsUsed.Load()),
		DurationSec: time.Since(started).Seconds(),
		Steps:       results,
		Output:      finalOut,
		Vars:        vars.Snapshot(),
		Error:       planErrMsg,
	}, nil
}

func (r *Runner) executeParallelReads(
	ctx context.Context,
	paths []string,
	toolName string,
	maxConcurrency int,
	maxCalls int,
	callsUsed *atomic.Int32,
	defaultProjectID string,
	extraArgs map[string]any,
) ([]ParallelReadItem, error) {
	if len(paths) == 0 {
		return []ParallelReadItem{}, nil
	}
	if strings.TrimSpace(toolName) == "" {
		toolName = defaultReadToolName
	}
	if toolName == "codemode" {
		return nil, errors.New("nested codemode calls are forbidden")
	}

	// Reserve budget up front so parallel reads cannot overshoot max_tool_calls.
	needed := int32(len(paths))
	if !reserveCallBudget(callsUsed, needed, maxCalls) {
		return nil, fmt.Errorf("%w (%d): parallel read of %d paths exceeds remaining budget", ErrBudgetExceeded, maxCalls, len(paths))
	}

	workers := clampBudget(maxConcurrency, defaultParallelReadConcurrency, 1, maxParallelReadConcurrency)
	if workers > len(paths) {
		workers = len(paths)
	}

	results := make([]ParallelReadItem, len(paths))
	jobs := make(chan int, len(paths))
	for i := range paths {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				p := paths[idx]
				if err := ctx.Err(); err != nil {
					results[idx] = ParallelReadItem{Path: p, OK: false, Error: err.Error()}
					continue
				}
				callArgs := map[string]any{"path": p}
				if extraArgs != nil {
					for _, key := range []string{"start_line", "end_line", "max_lines", "project_id"} {
						if val, ok := extraArgs[key]; ok && val != nil {
							callArgs[key] = val
						}
					}
				}
				if defaultProjectID != "" {
					if _, hasPID := callArgs["project_id"]; !hasPID {
						callArgs["project_id"] = defaultProjectID
					}
				}
				res, err := r.invoke(ctx, toolName, callArgs)
				if err != nil {
					results[idx] = ParallelReadItem{Path: p, OK: false, Error: err.Error()}
					continue
				}
				if ok, errMsg := resultStatus(res); !ok {
					results[idx] = ParallelReadItem{Path: p, OK: false, Result: res, Error: errMsg}
					continue
				}
				results[idx] = ParallelReadItem{Path: p, OK: true, Result: res}
			}
		}()
	}
	wg.Wait()
	return results, nil
}

func parsePlanArg(raw any) (Plan, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return Plan{}, fmt.Errorf("%w: encode plan: %w", ErrInvalidPlan, err)
	}
	var plan Plan
	if err := json.Unmarshal(encoded, &plan); err != nil {
		return Plan{}, fmt.Errorf("%w: decode plan: %w", ErrInvalidPlan, err)
	}
	return plan, nil
}

func reserveCallBudget(callsUsed *atomic.Int32, needed int32, maxCalls int) bool {
	if needed <= 0 {
		return true
	}
	for {
		cur := callsUsed.Load()
		if int(cur)+int(needed) > maxCalls {
			return false
		}
		if callsUsed.CompareAndSwap(cur, cur+needed) {
			return true
		}
	}
}

func clampBudget(val, def, lo, hi int) int {
	if val <= 0 {
		val = def
	}
	if val < lo {
		return lo
	}
	if val > hi {
		return hi
	}
	return val
}

func isTruthy(val any, exists bool) bool {
	if !exists || val == nil {
		return false
	}
	switch v := val.(type) {
	case bool:
		return v
	case string:
		return strings.TrimSpace(v) != ""
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		rv := reflect.ValueOf(val)
		switch rv.Kind() {
		case reflect.Slice, reflect.Map, reflect.Array, reflect.String:
			return rv.Len() > 0
		default:
			return true
		}
	}
}

func valuesEqual(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func resultStatus(value any) (bool, string) {
	if value == nil {
		return true, ""
	}
	if result, ok := value.(map[string]any); ok {
		errMsg, _ := result["error"].(string)
		errMsg = strings.TrimSpace(errMsg)
		if okVal, exists := result["ok"].(bool); exists {
			if okVal {
				return true, ""
			}
			if errMsg == "" {
				errMsg = "operation returned ok=false"
			}
			return false, errMsg
		}
		if errMsg != "" {
			return false, errMsg
		}
		return true, ""
	}
	if result, ok := value.(interface{ ToolFailed() bool }); ok {
		if result.ToolFailed() {
			return false, structErrorField(value)
		}
		return true, ""
	}
	if result, ok := value.(interface{ Succeeded() bool }); ok {
		if !result.Succeeded() {
			return false, structErrorField(value)
		}
		return true, ""
	}
	if okVal, found := structOKField(value); found {
		if okVal {
			return true, ""
		}
		return false, structErrorField(value)
	}
	return true, ""
}

func structOKField(value any) (bool, bool) {
	rv, ok := derefStruct(value)
	if !ok {
		return false, false
	}
	field, found := rv.Type().FieldByName("OK")
	if !found || !field.IsExported() || field.Type.Kind() != reflect.Bool {
		return false, false
	}
	tagName, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	if tagName != "ok" {
		return false, false
	}
	fv, ok := fieldByIndexSafe(rv, field.Index)
	if !ok {
		return false, false
	}
	return fv.Bool(), true
}

func structErrorField(value any) string {
	rv, ok := derefStruct(value)
	if ok {
		if field, found := rv.Type().FieldByName("Error"); found && field.IsExported() && field.Type.Kind() == reflect.String {
			if fv, ok := fieldByIndexSafe(rv, field.Index); ok {
				if msg := strings.TrimSpace(fv.String()); msg != "" {
					return msg
				}
			}
		}
	}
	return "operation returned ok=false"
}

func derefStruct(value any) (reflect.Value, bool) {
	if value == nil {
		return reflect.Value{}, false
	}
	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return reflect.Value{}, false
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	return rv, true
}

func fieldByIndexSafe(rv reflect.Value, index []int) (reflect.Value, bool) {
	cur := rv
	for _, idx := range index {
		if cur.Kind() == reflect.Pointer {
			if cur.IsNil() {
				return reflect.Value{}, false
			}
			cur = cur.Elem()
		}
		cur = cur.Field(idx)
	}
	return cur, true
}
