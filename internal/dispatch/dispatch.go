package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/cua"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/idempotency"
	"github.com/LazyGreed/gemini-harness/internal/routing"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// MaxBatchCalls caps the number of calls in a single batch/batch_read invocation.
	MaxBatchCalls = 16
	// MaxParallelReads caps concurrent read operations inside batch_read or parallel batch.
	MaxParallelReads = 8
	// MaxArgumentJSON caps serialized JSON size for packed/native arguments.
	MaxArgumentJSON = 256 << 10
	// MaxBatchResult caps serialized JSON size for a single batch item result.
	MaxBatchResult = 256 << 10
	// MaxBatchEnvelopeBytes caps cumulative serialized JSON bytes returned inline across a batch_read response before spilling subsequent items.
	MaxBatchEnvelopeBytes = 64 << 10
	// MinBatchSpillBytes is the minimum serialized JSON size eligible for envelope spilling in batch_read.
	MinBatchSpillBytes = 1024
)

// ErrEmergencyStop is returned for mutating calls after emergency stop has been engaged.
var ErrEmergencyStop = errors.New("emergency stop is engaged; mutating tools are disabled until restart")

// CallBackend handles execution of one backend family.
type CallBackend func(context.Context, string, map[string]any) (any, error)

// Dispatcher validates, routes, audits, and executes MCP operations.
type Dispatcher struct {
	catalog        map[string]Operation
	published      map[string]Operation
	sortedVisible  []Operation
	conciseVisible []Operation
	compactVisible []Operation
	routes         map[string]CallBackend
	reads         chan struct{}
	latch         context.Context
	trip          context.CancelFunc
	lanes         *LaneRegistry
	stop          func()
	stopOnce      sync.Once
	stopped       chan struct{}
	audit         *audit.Log
	idempotency   *idempotency.Store
	projectRouter func(context.Context, string, map[string]any) (map[string]any, error)
	beforeTool    func(context.Context, string, map[string]any) (map[string]any, error)
	afterTool     func(context.Context, string, map[string]any, any) (any, error)
	postProcess   func(context.Context, string, map[string]any, any) any
	maskError     func(error) error
	describeExtra func() map[string]any
	piextLookup   func(toolName string) (Operation, bool)
	batchSpiller  func(ctx context.Context, opName string, payload any) (any, bool)
}

// New creates a Dispatcher over the given operation catalog, published tools, routes, audit log, and stop hook.
func New(operations, published []Operation, routes map[string]CallBackend, auditLog *audit.Log, stop func()) *Dispatcher {
	latch, trip := context.WithCancel(context.Background())
	d := &Dispatcher{
		catalog:   make(map[string]Operation, len(operations)),
		published: make(map[string]Operation, len(published)),
		routes:    routes,
		reads:     make(chan struct{}, MaxParallelReads),
		latch:     latch,
		trip:      trip,
		lanes:     NewLaneRegistry(),
		stop:      stop,
		stopped:   make(chan struct{}),
		audit:     auditLog,
	}
	for _, op := range operations {
		d.catalog[op.Name] = op.withIndexes()
	}
	for _, op := range published {
		d.published[op.Name] = op.withIndexes()
	}
	d.buildCatalogIndexes()
	return d
}

func (d *Dispatcher) buildCatalogIndexes() {
	sorted := SortedOperations(d.catalog)
	d.sortedVisible = make([]Operation, 0, len(sorted))
	d.conciseVisible = make([]Operation, 0, len(sorted))
	d.compactVisible = make([]Operation, 0, len(sorted))
	for _, item := range sorted {
		if item.hideFromDescribe {
			continue
		}
		d.sortedVisible = append(d.sortedVisible, item)

		desc := item.Description
		if strings.HasPrefix(item.Name, "pi:") {
			desc = TruncatePiDescription(desc)
		}
		compactEntry := Operation{
			Name:        item.Name,
			Description: truncatePiDescriptionLimit(desc, 36),
			ReadOnly:    item.ReadOnly,
			ArgsHint:    item.buildArgsHint(36),
		}
		if len(item.Actions) > 0 {
			for _, act := range slices.Sorted(maps.Keys(item.Actions)) {
				if item.Actions[act] {
					compactEntry.ReadActions = append(compactEntry.ReadActions, act)
				} else {
					compactEntry.WriteActions = append(compactEntry.WriteActions, act)
				}
			}
		}
		d.compactVisible = append(d.compactVisible, compactEntry)

		concise := Operation{
			Name:        item.Name,
			Description: desc,
			ReadOnly:    item.ReadOnly,
			ArgsHint:    item.BuildArgsHint(),
		}
		if len(item.Actions) > 0 {
			concise.Actions = item.Actions
		}
		d.conciseVisible = append(d.conciseVisible, concise)
	}
}

// SetRoute installs or overrides a backend route handler.
func (d *Dispatcher) SetRoute(backend string, fn CallBackend) {
	if d.routes == nil {
		d.routes = make(map[string]CallBackend)
	}
	d.routes[backend] = fn
}

// SetIdempotency configures the idempotency store used by act.
func (d *Dispatcher) SetIdempotency(store *idempotency.Store) {
	d.idempotency = store
}

// SetProjectRouter configures per-project argument path rewriting.
func (d *Dispatcher) SetProjectRouter(fn func(context.Context, string, map[string]any) (map[string]any, error)) {
	d.projectRouter = fn
}

// SetBeforeTool configures a pre-execution tool interception hook.
func (d *Dispatcher) SetBeforeTool(fn func(context.Context, string, map[string]any) (map[string]any, error)) {
	d.beforeTool = fn
}

// SetAfterTool configures a post-execution result transformation hook.
func (d *Dispatcher) SetAfterTool(fn func(context.Context, string, map[string]any, any) (any, error)) {
	d.afterTool = fn
}

// SetPostProcessor configures deterministic output post-processing (masking + context indexing).
func (d *Dispatcher) SetPostProcessor(fn func(context.Context, string, map[string]any, any) any) {
	d.postProcess = fn
}

// SetErrorMasker configures an optional error masking hook applied to errors returned by Execute.
func (d *Dispatcher) SetErrorMasker(fn func(error) error) {
	d.maskError = fn
}

// SetDescribeExtra configures extra metadata merged into full describe responses.
func (d *Dispatcher) SetDescribeExtra(fn func() map[string]any) {
	d.describeExtra = fn
}

// SetPiExtLookup configures dynamic lookup for pi:<tool> direct operations.
func (d *Dispatcher) SetPiExtLookup(fn func(toolName string) (Operation, bool)) {
	d.piextLookup = fn
}

// SetBatchSpiller configures an optional spiller invoked for oversized batch items
// or when a batch_read response exceeds MaxBatchEnvelopeBytes.
func (d *Dispatcher) SetBatchSpiller(fn func(ctx context.Context, opName string, payload any) (any, bool)) {
	d.batchSpiller = fn
}

// CatalogOperation looks up an operation in the internal catalog.
func (d *Dispatcher) CatalogOperation(name string) (Operation, bool) {
	op, ok := d.catalog[name]
	return op, ok
}

// PreemptLane increments the lane's monotonic epoch and cancels active
// contexts from prior epochs for that lane without affecting other lanes or
// the global emergency stop latch.
func (d *Dispatcher) PreemptLane(lane string) uint64 {
	if d == nil || d.lanes == nil {
		return 0
	}
	return d.lanes.Preempt(lane)
}

// LaneEpoch returns the current monotonic preemption epoch for lane.
func (d *Dispatcher) LaneEpoch(lane string) uint64 {
	if d == nil || d.lanes == nil {
		return 0
	}
	return d.lanes.Epoch(lane)
}

// LaneSnapshots returns a deterministically sorted snapshot of tracked lanes,
// their monotonic preemption epochs, and active call counts.
func (d *Dispatcher) LaneSnapshots() []LaneSnapshot {
	if d == nil || d.lanes == nil {
		return []LaneSnapshot{}
	}
	return d.lanes.Snapshot()
}

// PublishedCount returns the number of top-level published MCP tools.
func (d *Dispatcher) PublishedCount() int {
	return len(d.published)
}

// EmergencyStop cancels mutating calls and triggers the stop callback once.
func (d *Dispatcher) EmergencyStop() {
	d.stopOnce.Do(func() {
		started := time.Now()
		d.trip()
		d.Record("emergency_stop", "", true, started)
		go func() {
			defer close(d.stopped)
			if d.stop != nil {
				d.stop()
			}
		}()
	})
}

// IsStopped reports whether EmergencyStop has been triggered.
func (d *Dispatcher) IsStopped() bool {
	return d.latch.Err() != nil
}

// StoppedChan is closed once the stop callback finishes after EmergencyStop.
func (d *Dispatcher) StoppedChan() <-chan struct{} {
	return d.stopped
}

// Record writes a simple audit event without a response payload.
func (d *Dispatcher) Record(event, tool string, ok bool, started time.Time) {
	d.RecordValue(event, tool, ok, started, nil)
}

type byteCounter int

func (c *byteCounter) Write(p []byte) (int, error) {
	*c += byteCounter(len(p))
	return len(p), nil
}

// RecordValue writes an audit event recording the marshaled response size.
func (d *Dispatcher) RecordValue(event, tool string, ok bool, started time.Time, value any) {
	if d.audit == nil {
		return
	}
	respBytes := 0
	if value != nil {
		var counter byteCounter
		if err := json.NewEncoder(&counter).Encode(value); err == nil && counter > 0 {
			respBytes = int(counter) - 1 // subtract trailing newline added by json.Encoder.Encode
		}
	}
	if err := d.audit.Write(event, tool, ok, started, respBytes); err != nil {
		log.Print("could not write tool audit")
	}
}

// Call dispatches a published MCP tool invocation.
func (d *Dispatcher) Call(ctx context.Context, tool string, raw map[string]any) (value any, err error) {
	started := time.Now()
	auditName := ""
	defer func() { d.RecordValue("tool_request", auditName, CallSucceeded(value, err), started, value) }()
	op, published := d.published[tool]
	if !published {
		return nil, errors.New("unknown tool")
	}
	auditName = op.Name
	lane := ""
	bindRaw := raw
	if rawLane, hasLane := raw["lane"]; hasLane && rawLane != nil {
		s, ok := rawLane.(string)
		if !ok {
			return nil, errors.New("lane must be a string")
		}
		lane = s
		if _, declared := op.Arguments["lane"]; !declared {
			bindRaw = make(map[string]any, len(raw)-1)
			for k, v := range raw {
				if k != "lane" {
					bindRaw[k] = v
				}
			}
		}
	}
	args, readOnly, err := op.Bind(bindRaw)
	if err != nil {
		return nil, err
	}
	if lane == "" {
		if s, ok := args["lane"].(string); ok {
			lane = s
		}
	}
	if op.backend != "gateway" {
		if lane != "" {
			var release func()
			ctx, _, release = d.lanes.ContextFor(ctx, lane)
			defer release()
		}
		return d.Execute(ctx, PreparedCall{Op: op, Args: args, ReadOnly: readOnly}, false)
	}
	switch tool {
	case "describe":
		return d.handleDescribe(args)
	case "inspect", "act":
		opName, ok := args["name"].(string)
		if !ok || opName == "" {
			return nil, errors.New("operation name must be a nonempty string")
		}
		inner, _ := args["args"].(map[string]any)
		call, err := d.Prepare(opName, inner)
		if err != nil {
			return nil, err
		}
		if tool == "inspect" {
			if !call.ReadOnly {
				return nil, fmt.Errorf("%s: operation %s must be called through %s", tool, call.Op.Name, routeFor(call.ReadOnly))
			}
			call.requireReadOnly = true
		}
		if tool == "act" && call.ReadOnly && len(call.Op.Actions) == 0 {
			return nil, fmt.Errorf("%s: operation %s must be called through %s", tool, call.Op.Name, routeFor(call.ReadOnly))
		}
		if lane != "" {
			var release func()
			ctx, _, release = d.lanes.ContextFor(ctx, lane)
			defer release()
		}
		if tool == "act" && d.idempotency != nil {
			if rawKey, _ := args["idempotency_key"].(string); strings.TrimSpace(rawKey) != "" {
				return d.executeIdempotent(ctx, rawKey, call)
			}
		}
		return d.Execute(ctx, call, true)
	case "batch_read", "batch":
		parallel := tool == "batch_read" || args["parallel"] == true
		stopOnError := !parallel
		if override, given := args["stop_on_error"]; given {
			if parallel {
				return nil, errors.New("stop_on_error applies to sequential batch calls only")
			}
			b, ok := override.(bool)
			if !ok {
				return nil, errors.New("stop_on_error must be boolean")
			}
			stopOnError = b
		}
		calls, ok := args["calls"].([]any)
		if !ok {
			return nil, errors.New("calls must be an array")
		}
		return d.batch(ctx, calls, parallel, stopOnError, lane)
	default:
		return nil, errors.New("unregistered gateway operation")
	}
}

func (d *Dispatcher) resolveDescribeOperation(name, actionFilter string) (Operation, error) {
	if described, known := d.catalog[name]; known {
		if actionFilter != "" {
			return described.ActionSummary(actionFilter)
		}
		return described.DescriptionSummary(true), nil
	}
	if described, known := d.published[name]; known {
		if actionFilter != "" {
			return described.ActionSummary(actionFilter)
		}
		return described.DescriptionSummary(true), nil
	}
	if strings.HasPrefix(name, "pi:") && d.piextLookup != nil {
		if piOp, ok := d.piextLookup(strings.TrimPrefix(name, "pi:")); ok {
			if actionFilter != "" {
				return piOp.ActionSummary(actionFilter)
			}
			return piOp.DescriptionSummary(true), nil
		}
	}
	return Operation{}, d.UnknownOperationError(name)
}

func (d *Dispatcher) handleDescribe(args map[string]any) (any, error) {
	actionFilter := strings.TrimSpace(argutil.Str(args, "action", ""))
	if rawNames, hasNames := args["names"]; hasNames && rawNames != nil {
		var requested []string
		switch v := rawNames.(type) {
		case []any:
			for _, item := range v {
				s, _ := item.(string)
				requested = append(requested, strings.TrimSpace(s))
			}
		case []string:
			for _, s := range v {
				requested = append(requested, strings.TrimSpace(s))
			}
		}
		if len(requested) > 0 {
			items := make([]Operation, 0, len(requested))
			for _, reqName := range requested {
				resolved, err := d.resolveDescribeOperation(reqName, actionFilter)
				if err != nil {
					return nil, err
				}
				items = append(items, resolved)
			}
			return map[string]any{"ok": true, "operations": items}, nil
		}
	}
	if name, _ := args["name"].(string); name != "" {
		return d.resolveDescribeOperation(name, actionFilter)
	}
	includeSchemas := args["include_schemas"] == true
	compact := args["compact"] == true
	query := strings.ToLower(strings.TrimSpace(argutil.Str(args, "query", "")))

	var extra map[string]any
	if d.describeExtra != nil {
		extra = d.describeExtra()
	}

	var items []Operation
	if query == "" && !includeSchemas {
		if compact {
			items = slices.Clone(d.compactVisible)
		} else {
			items = slices.Clone(d.conciseVisible)
		}
	} else {
		type scoredOp struct {
			op    Operation
			score int
		}
		candidates := make([]scoredOp, 0, len(d.sortedVisible))
		for _, item := range d.sortedVisible {
			if query != "" {
				score := scoreOperationIntent(item, query)
				if score == 0 {
					continue
				}
				candidates = append(candidates, scoredOp{op: item, score: score})
			} else {
				candidates = append(candidates, scoredOp{op: item, score: 1})
			}
		}
		if query != "" && len(extra) > 0 {
			for _, pt := range extractPiDescribeTools(extra) {
				name := pt.Name
				if !strings.HasPrefix(name, "pi:") {
					name = "pi:" + name
				}
				if _, exists := d.catalog[name]; exists {
					continue
				}
				piOp := Operation{
					Name:        name,
					Description: pt.Description,
					ReadOnly:    false,
					backend:     "piext",
				}
				if includeSchemas && d.piextLookup != nil {
					if fullOp, ok := d.piextLookup(strings.TrimPrefix(name, "pi:")); ok {
						piOp = fullOp
					}
				}
				if score := scoreOperationIntent(piOp, query); score > 0 {
					candidates = append(candidates, scoredOp{op: piOp, score: score})
				}
			}
		}
		if query != "" {
			sort.SliceStable(candidates, func(i, j int) bool {
				if candidates[i].score != candidates[j].score {
					return candidates[i].score > candidates[j].score
				}
				return candidates[i].op.Name < candidates[j].op.Name
			})
		}
		items = make([]Operation, 0, len(candidates))
		for _, c := range candidates {
			item := c.op
			if includeSchemas {
				items = append(items, item.DescriptionSummary(true))
				continue
			}
			desc := item.Description
			if strings.HasPrefix(item.Name, "pi:") {
				desc = TruncatePiDescription(desc)
			}
			if compact {
				entry := Operation{
					Name:        item.Name,
					Description: truncatePiDescriptionLimit(desc, 40),
					ReadOnly:    item.ReadOnly,
					ArgsHint:    item.buildArgsHint(36),
				}
				if len(item.Actions) > 0 {
					for _, act := range slices.Sorted(maps.Keys(item.Actions)) {
						if item.Actions[act] {
							entry.ReadActions = append(entry.ReadActions, act)
						} else {
							entry.WriteActions = append(entry.WriteActions, act)
						}
					}
				}
				items = append(items, entry)
				continue
			}
			// Concise default discovery entry: name, description, read_only, args_hint, and action map (schemas load on demand via name=...).
			concise := Operation{
				Name:        item.Name,
				Description: desc,
				ReadOnly:    item.ReadOnly,
				ArgsHint:    item.BuildArgsHint(),
			}
			if len(item.Actions) > 0 {
				concise.Actions = item.Actions
			}
			items = append(items, concise)
		}
	}
	resp := map[string]any{"ok": true, "operations": items}
	if len(extra) > 0 {
		includeExtra := query == ""
		if !includeExtra {
			for _, kw := range []string{"pi", "ext", "extension", "command", "plugin", "skill", "package"} {
				if strings.Contains(query, kw) {
					includeExtra = true
					break
				}
			}
		}
		if includeExtra {
			for k, v := range extra {
				if k == "pi_tools" || k == "pi_commands" {
					resp[k] = truncatePiExtraEntries(v, compact)
					continue
				}
				if k == "pi_extensions" {
					if m, ok := v.(map[string]any); ok {
						cp := make(map[string]any, len(m))
						for mk, mv := range m {
							if mk == "tools" || mk == "commands" {
								cp[mk] = truncatePiExtraEntries(mv, compact)
							} else {
								cp[mk] = mv
							}
						}
						resp[k] = cp
						continue
					}
				}
				resp[k] = v
			}
		} else if matchedExtra := filterPiDescribeExtra(extra, query, compact); matchedExtra != nil {
			resp["pi_extensions"] = matchedExtra
		}
	}
	return resp, nil
}

var intentSynonyms = map[string][]string{
	"stop":        {"cancel", "kill", "halt", "abort", "control"},
	"cancel":      {"stop", "kill", "abort", "control"},
	"kill":        {"stop", "cancel", "control"},
	"edit":        {"modify", "replace", "patch", "write", "multi"},
	"modify":      {"edit", "replace", "patch", "write"},
	"replace":     {"edit", "patch"},
	"search":      {"find", "grep", "symbol", "query", "lookup"},
	"find":        {"search", "grep", "symbol", "tree"},
	"grep":        {"search", "regex", "file_search"},
	"symbol":      {"search", "file_search", "semantic", "lsp"},
	"log":         {"tail", "progress", "inspect", "job"},
	"logs":        {"tail", "progress", "inspect", "job"},
	"progress":    {"job_inspect", "status", "tail", "metrics"},
	"job":         {"jobs", "background", "start", "inspect", "control"},
	"jobs":        {"job", "background", "start", "inspect", "control"},
	"ext":         {"extension", "extensions", "pi", "compat", "plugin"},
	"extension":   {"extensions", "pi", "compat", "plugin"},
	"plugin":      {"extension", "extensions", "pi"},
	"compat":      {"compatibility", "pi_extensions", "verify"},
	"skill":       {"skills", "skill_manage"},
	"skills":      {"skill", "skill_manage"},
	"git":         {"commit", "branch", "diff", "status", "push", "pull", "stash", "show", "blame"},
	"browser":     {"cdp", "chrome", "dom", "screenshot", "web"},
	"web":         {"fetch", "http", "url", "browser", "cdp"},
	"test":        {"tests", "pytest", "cargo", "npm", "go"},
	"terminal":    {"pty", "shell", "exec", "repl"},
	"shell":       {"exec", "command", "pty", "code"},
	"lock":        {"lease", "mutex", "resource_lock"},
	"gpu":         {"vram", "nvidia", "telemetry", "status"},
	"image":       {"screenshot", "png", "file_read", "browser_cdp", "artifact_manage"},
	"screenshot":  {"image", "png", "browser_cdp", "artifact_manage", "desktop_manage"},
	"png":         {"image", "screenshot", "file_read", "browser_cdp", "artifact_manage"},
	"restart":     {"server", "service", "pty_session", "job_control", "job_start", "desktop_manage"},
	"server":      {"restart", "service", "pty_session", "job_start", "web_fetch", "lsp_query"},
	"service":     {"restart", "server", "pty_session", "job_start", "job_control", "monitor"},
	"blame":       {"git_ops", "git", "history", "commit", "author", "log"},
	"references":  {"usages", "lsp_query", "semantic_nav", "symbol", "definition"},
	"usages":      {"references", "lsp_query", "semantic_nav", "symbol", "definition"},
	"diagnostics": {"lsp_query", "lint", "errors", "warnings", "typecheck", "pi:lsp_diagnostics"},
}

func scoreOperationIntent(op Operation, query string) int {
	nameLower := strings.ToLower(op.Name)
	descLower := strings.ToLower(op.Description)
	backendLower := strings.ToLower(op.backend)

	if nameLower == query {
		return 100
	}
	score := 0
	if strings.HasPrefix(nameLower, query) {
		score += 70
	} else if strings.Contains(nameLower, query) {
		score += 50
	}
	if strings.Contains(descLower, query) {
		score += 25
	}
	if backendLower == query {
		score += 20
	} else if strings.Contains(backendLower, query) {
		score += 10
	}

	nameTokens := splitOpTokens(nameLower)
	qTokens := splitOpTokens(query)
	if len(qTokens) == 0 {
		return score
	}
	for _, qt := range qTokens {
		if qt == "" {
			continue
		}
		matched := false
		for _, nt := range nameTokens {
			if nt == qt {
				score += 40
				matched = true
				break
			}
			if strings.HasPrefix(nt, qt) || strings.HasPrefix(qt, nt) {
				score += 24
				matched = true
				break
			}
		}
		for act := range op.Actions {
			actLower := strings.ToLower(act)
			if actLower == qt {
				score += 35
				matched = true
				break
			}
			if strings.Contains(actLower, qt) {
				score += 18
				matched = true
				break
			}
		}
		if !matched && strings.Contains(descLower, qt) {
			score += 16
			matched = true
		}
		if !matched && strings.Contains(backendLower, qt) {
			score += 12
			matched = true
		}
		if !matched {
			for _, syn := range intentSynonyms[qt] {
				if strings.Contains(nameLower, syn) {
					score += 14
					break
				}
				if _, ok := op.Actions[syn]; ok {
					score += 12
					break
				}
				if strings.Contains(descLower, syn) {
					score += 8
					break
				}
			}
		}
	}
	return score
}

type idempotencyKeyCtxKey struct{}

// WithIdempotencyKey attaches the caller's raw idempotency key to ctx for downstream forwarding.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyCtxKey{}, strings.TrimSpace(key))
}

// IdempotencyKey extracts the caller's raw idempotency key from ctx, if present.
func IdempotencyKey(ctx context.Context) string {
	v, _ := ctx.Value(idempotencyKeyCtxKey{}).(string)
	return v
}

func (d *Dispatcher) executeIdempotent(ctx context.Context, rawKey string, call PreparedCall) (any, error) {
	key := idempotency.Key(gateway.Principal(ctx), "", rawKey)
	reqHash := idempotency.RequestHash(call.Op.Name, call.Args)
	execCtx := WithIdempotencyKey(ctx, rawKey)
	val, replayed, execErr := d.idempotency.ExecuteWithHash(execCtx, key, reqHash, func() (any, error) {
		return d.Execute(execCtx, call, true)
	})
	if execErr != nil {
		return nil, execErr
	}
	if replayed {
		if m, ok := val.(map[string]any); ok {
			cp := make(map[string]any, len(m)+1)
			for k, v := range m {
				cp[k] = v
			}
			cp["replayed"] = true
			return cp, nil
		}
	}
	return val, nil
}

func routeFor(readOnly bool) string {
	if readOnly {
		return "inspect"
	}
	return "act"
}

// PreparedCall holds a validated operation ready for Execute.
type PreparedCall struct {
	Op              Operation
	Args            map[string]any
	ReadOnly        bool
	requireReadOnly bool
}

// Prepare binds and validates arguments for operation name.
func (d *Dispatcher) Prepare(name string, args map[string]any) (PreparedCall, error) {
	if strings.HasPrefix(name, "pi:") && d.piextLookup != nil {
		toolName := strings.TrimPrefix(name, "pi:")
		if strings.TrimSpace(toolName) == "" {
			return PreparedCall{}, fmt.Errorf("%s: missing Pi tool name", name)
		}
		if piOp, ok := d.piextLookup(toolName); ok {
			if args == nil {
				args = map[string]any{}
			}
			if err := checkNativeArgument(args); err != nil {
				return PreparedCall{}, fmt.Errorf("%s: %w", piOp.Name, err)
			}
			if len(piOp.piSchema) > 0 {
				if err := cua.ArgumentShape(piOp.piSchema).Check(piOp.Name, args); err != nil {
					return PreparedCall{}, err
				}
			}
			return PreparedCall{Op: piOp, Args: args, ReadOnly: false}, nil
		}
	}
	op, known := d.catalog[name]
	if name == "code_run" || name == "describe" {
		op, known = d.published[name]
	}
	if !known {
		return PreparedCall{}, d.UnknownOperationError(name)
	}
	bound, readOnly, err := op.Bind(args)
	return PreparedCall{Op: op, Args: bound, ReadOnly: readOnly}, err
}

// UnknownOperationError returns an error with close operation name suggestions.
func (d *Dispatcher) UnknownOperationError(name string) error {
	suggestions := d.suggestOperations(name, 4)
	if len(suggestions) == 0 {
		return fmt.Errorf("unknown operation %q", name)
	}
	return fmt.Errorf("unknown operation %q (did you mean: %s)", name, strings.Join(suggestions, ", "))
}

func (d *Dispatcher) suggestOperations(query string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(d.catalog)+1)
	names := make([]string, 0, len(d.catalog)+1)
	for opName, op := range d.catalog {
		if op.hideFromDescribe {
			continue
		}
		seen[opName] = struct{}{}
		names = append(names, opName)
	}
	if _, ok := d.published["code_run"]; ok {
		if _, exists := seen["code_run"]; !exists {
			names = append(names, "code_run")
		}
	}
	if len(names) == 0 {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	qTokens := splitOpTokens(q)
	type candidate struct {
		name   string
		tier   int
		shared int
		dist   int
	}
	ranked := make([]candidate, 0, len(names))
	maxTier3Dist := max(3, len([]rune(q))/2)
	for _, n := range names {
		c := strings.ToLower(n)
		dist := editDistance(q, c)
		shared := countSharedTokens(qTokens, splitOpTokens(c))
		tier := 3
		switch {
		case q != "" && (strings.HasPrefix(c, q) || strings.HasPrefix(q, c)):
			tier = 0
		case q != "" && (strings.Contains(c, q) || strings.Contains(q, c)):
			tier = 1
		case shared > 0:
			tier = 2
		default:
			if q == "" || dist > maxTier3Dist {
				continue
			}
		}
		ranked = append(ranked, candidate{name: n, tier: tier, shared: shared, dist: dist})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].tier != ranked[j].tier {
			return ranked[i].tier < ranked[j].tier
		}
		if ranked[i].tier == 2 && ranked[i].shared != ranked[j].shared {
			return ranked[i].shared > ranked[j].shared
		}
		if ranked[i].dist != ranked[j].dist {
			return ranked[i].dist < ranked[j].dist
		}
		return ranked[i].name < ranked[j].name
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]string, len(ranked))
	for i, r := range ranked {
		out[i] = r.name
	}
	return out
}

func splitOpTokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ' '
	})
}

func countSharedTokens(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	set := make(map[string]struct{}, len(b))
	for _, tok := range b {
		set[tok] = struct{}{}
	}
	count := 0
	counted := make(map[string]struct{}, len(a))
	for _, tok := range a {
		if _, dup := counted[tok]; dup {
			continue
		}
		if _, ok := set[tok]; ok {
			counted[tok] = struct{}{}
			count++
		}
	}
	return count
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

func cloneArgValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneArgMap(x)
	case []any:
		if x == nil {
			return nil
		}
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = cloneArgValue(item)
		}
		return cp
	default:
		return v
	}
}

func cloneArgMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = cloneArgValue(v)
	}
	return cp
}

type maskedError struct {
	msg   string
	cause error
}

func (e maskedError) Error() string { return e.msg }
func (e maskedError) Unwrap() error { return e.cause }

func (d *Dispatcher) sanitizeError(ctx context.Context, opName string, args map[string]any, err error) error {
	if err == nil {
		return nil
	}
	origErr := err
	if d.maskError != nil {
		err = d.maskError(err)
		if err == nil {
			return nil
		}
		if (errors.Is(origErr, context.Canceled) && !errors.Is(err, context.Canceled)) ||
			(errors.Is(origErr, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded)) {
			err = maskedError{msg: err.Error(), cause: origErr}
		}
	}
	if d.postProcess != nil {
		orig := err.Error()
		if masked, ok := d.postProcess(ctx, opName, args, orig).(string); ok && masked != orig {
			return maskedError{msg: masked, cause: err}
		}
	}
	return err
}

func auditToolLabel(opName string, args map[string]any) string {
	if opName != "browser_cdp" && !strings.HasPrefix(opName, "cua_") {
		return opName
	}
	rawIntent := strings.TrimSpace(argutil.Str(args, "intent", ""))
	if rawIntent == "" {
		return opName
	}
	clean := strings.Join(strings.Fields(rawIntent), " ")
	const maxIntentRunes = 160
	if runes := []rune(clean); len(runes) > maxIntentRunes {
		clean = string(runes[:maxIntentRunes])
	}
	return opName + " intent=" + clean
}

// Execute runs a PreparedCall through tool hooks, policy enforcement, project routing, backend dispatch, and receipt compaction.
func (d *Dispatcher) Execute(ctx context.Context, call PreparedCall, auditCall bool) (value any, err error) {
	if auditCall {
		started := time.Now()
		auditTool := auditToolLabel(call.Op.Name, call.Args)
		defer func() { d.RecordValue("operation", auditTool, CallSucceeded(value, err), started, value) }()
	}
	latchAttached := false
	if !call.ReadOnly {
		if d.latch.Err() != nil {
			return nil, ErrEmergencyStop
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		detach := context.AfterFunc(d.latch, cancel)
		defer cancel()
		defer detach()
		latchAttached = true
		if d.latch.Err() != nil {
			return nil, ErrEmergencyStop
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if call.Op.backend == "gateway" && call.Op.Name == "describe" {
		return d.handleDescribe(call.Args)
	}
	backend, exists := d.routes[call.Op.backend]
	if !exists {
		return nil, fmt.Errorf("%s is unavailable", call.Op.Name)
	}
	callArgs := call.Args
	if call.Op.backend != "piext" && d.beforeTool != nil {
		mutated, hookErr := d.beforeTool(ctx, call.Op.Name, cloneArgMap(callArgs))
		if hookErr != nil {
			return nil, d.sanitizeError(ctx, call.Op.Name, callArgs, hookErr)
		}
		if mutated != nil && !reflect.DeepEqual(mutated, callArgs) {
			rebindArgs := stripUntouchedCrossActionDefaults(call.Op, callArgs, mutated)
			reprepared, prepErr := d.Prepare(call.Op.Name, rebindArgs)
			if prepErr != nil {
				return nil, d.sanitizeError(ctx, call.Op.Name, mutated, prepErr)
			}
			if !reprepared.ReadOnly {
				if d.latch.Err() != nil {
					return nil, ErrEmergencyStop
				}
				if call.requireReadOnly {
					return nil, fmt.Errorf("inspect: operation %s must be called through %s", reprepared.Op.Name, routeFor(reprepared.ReadOnly))
				}
				if !latchAttached {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					detach := context.AfterFunc(d.latch, cancel)
					defer cancel()
					defer detach()
					latchAttached = true
					if d.latch.Err() != nil {
						return nil, ErrEmergencyStop
					}
				}
			}
			call.ReadOnly = reprepared.ReadOnly
			callArgs = reprepared.Args
		}
	}
	preRouteArgs := callArgs
	if d.projectRouter != nil {
		routed, routeErr := d.projectRouter(ctx, call.Op.Name, callArgs)
		if routeErr != nil {
			return nil, d.sanitizeError(ctx, call.Op.Name, callArgs, routeErr)
		}
		if routed != nil {
			callArgs = routed
		}
	}
	res, err := backend(ctx, call.Op.Name, callArgs)
	if err != nil {
		if res != nil && d.postProcess != nil {
			res = d.postProcess(ctx, call.Op.Name, callArgs, res)
		}
		return res, d.sanitizeError(ctx, call.Op.Name, callArgs, err)
	}
	if call.Op.backend != "piext" && d.afterTool != nil {
		modified, hookErr := d.afterTool(ctx, call.Op.Name, preRouteArgs, res)
		if hookErr != nil {
			return nil, d.sanitizeError(ctx, call.Op.Name, preRouteArgs, hookErr)
		}
		if modified != nil {
			res = modified
		}
	}
	compacted := routing.CompactToolReceipt(call.Op.Name, res)
	if d.postProcess != nil {
		compacted = d.postProcess(ctx, call.Op.Name, callArgs, compacted)
	}
	return compacted, nil
}

// CallSucceeded reports whether a tool execution result represents success.
func CallSucceeded(value any, err error) bool {
	if err != nil {
		return false
	}
	if result, ok := value.(map[string]any); ok {
		if okVal, exists := result["ok"].(bool); exists {
			return okVal
		}
		if errMsg, exists := result["error"].(string); exists && strings.TrimSpace(errMsg) != "" {
			return false
		}
		return true
	}
	if result, ok := value.(BatchResponse); ok {
		return result.OK
	}
	if result, ok := value.(interface{ ToolFailed() bool }); ok {
		return !result.ToolFailed()
	}
	if result, ok := value.(interface{ Succeeded() bool }); ok {
		return result.Succeeded()
	}
	if okVal, found := structOKField(value); found {
		return okVal
	}
	return true
}

func structOKField(value any) (bool, bool) {
	if value == nil {
		return false, false
	}
	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return false, false
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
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
	cur := rv
	for _, idx := range field.Index {
		if cur.Kind() == reflect.Pointer {
			if cur.IsNil() {
				return false, false
			}
			cur = cur.Elem()
		}
		cur = cur.Field(idx)
	}
	return cur.Bool(), true
}

// BatchItem represents a single operation outcome in a batch response.
type BatchItem struct {
	Name   string          `json:"name"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Skip   bool            `json:"skipped,omitempty"`
}

// BatchResponse summarizes the outcomes of a batch or batch_read call.
type BatchResponse struct {
	OK             bool        `json:"ok"`
	SucceededCount int         `json:"succeeded_count"`
	FailedCount    int         `json:"failed_count"`
	PartialOK      bool        `json:"partial_ok,omitempty"`
	Interrupted    bool        `json:"interrupted,omitempty"`
	InterruptedAt  *int        `json:"interrupted_at,omitempty"`
	LaneEpoch      uint64      `json:"lane_epoch,omitempty"`
	Results        []BatchItem `json:"results"`
}

func (d *Dispatcher) validateBatchEntry(entry any, index int, parallel bool) (PreparedCall, string, error) {
	object, err := asObject(entry)
	if err != nil {
		return PreparedCall{}, "", fmt.Errorf("call %d: %w", index+1, err)
	}
	name, _ := object["name"].(string)
	for key := range object {
		if key != "name" && key != "args" {
			return PreparedCall{}, name, fmt.Errorf("call %d: unknown field %q", index+1, key)
		}
	}
	if name == "" {
		return PreparedCall{}, "", fmt.Errorf("call %d: name must be a nonempty string", index+1)
	}
	var args map[string]any
	if value, present := object["args"]; present {
		args, err = asObject(value)
		if err != nil {
			return PreparedCall{}, name, fmt.Errorf("call %d args: %w", index+1, err)
		}
	}
	call, err := d.Prepare(name, args)
	if err != nil {
		return PreparedCall{}, name, fmt.Errorf("call %d: %w", index+1, err)
	}
	if parallel {
		if !call.ReadOnly {
			label := call.Op.Name
			if act, ok := call.Args["action"].(string); ok && act != "" {
				label = fmt.Sprintf("%s(%s)", call.Op.Name, act)
			}
			return PreparedCall{}, name, fmt.Errorf("call %d: %s is mutating; parallel batches require read-only operations (use act or batch)", index+1, label)
		}
		call.requireReadOnly = true
	}
	if parallel && call.Op.Name == "team_board" {
		if waitSec, err := argutil.ParseInt(call.Args, "wait_sec", 0, 0, 1<<30); err != nil || waitSec > 0 {
			return PreparedCall{}, name, fmt.Errorf("call %d: team_board(read) with wait_sec > 0 is not allowed inside batch_read; call inspect directly", index+1)
		}
	}
	return call, call.Op.Name, nil
}

func (d *Dispatcher) batch(ctx context.Context, entries []any, parallel, stopOnError bool, lane string) (BatchResponse, error) {
	var laneEpoch uint64
	if lane != "" {
		var release func()
		ctx, laneEpoch, release = d.lanes.ContextFor(ctx, lane)
		defer release()
	}
	calls := make([]PreparedCall, len(entries))
	results := make([]BatchItem, len(entries))
	valid := make([]bool, len(entries))
	var (
		interrupted   bool
		interruptedAt int
	)
	for i, entry := range entries {
		call, name, err := d.validateBatchEntry(entry, i, parallel)
		if err != nil {
			if !parallel && stopOnError {
				return BatchResponse{}, err
			}
			msg := safefs.TruncateUTF8(err.Error(), 2048)
			results[i] = BatchItem{Name: name, OK: false, Error: msg}
			continue
		}
		calls[i] = call
		valid[i] = true
	}
	if parallel {
		values := make([]any, len(entries))
		alreadySpilled := make([]bool, len(entries))
		canceled := make([]bool, len(entries))
		var workers sync.WaitGroup
		workerCount := min(len(calls), MaxParallelReads)
		for worker := 0; worker < workerCount; worker++ {
			workers.Go(func() {
				for i := worker; i < len(calls); i += workerCount {
					if !valid[i] {
						continue
					}
					select {
					case d.reads <- struct{}{}:
						item, rawVal, spilled, wasCanceled := d.batchResultWithValue(ctx, calls[i])
						results[i] = item
						values[i] = rawVal
						alreadySpilled[i] = spilled
						canceled[i] = wasCanceled
						<-d.reads
					case <-ctx.Done():
						canceled[i] = true
						results[i] = BatchItem{Name: calls[i].Op.Name, Error: ctx.Err().Error(), Skip: true}
					}
				}
			})
		}
		workers.Wait()
		if ctx.Err() != nil {
			interrupted = true
			interruptedAt = len(results)
			for i := range results {
				if results[i].Skip {
					interruptedAt = i
					break
				}
			}
			if interruptedAt == len(results) {
				for i := range results {
					if valid[i] && canceled[i] {
						interruptedAt = i
						break
					}
				}
			}
		}
		if d.batchSpiller != nil {
			cumulativeBytes := 0
			for i := range results {
				if !results[i].OK || len(results[i].Result) == 0 {
					continue
				}
				cumulativeBytes += len(results[i].Result)
			}
			if cumulativeBytes > MaxBatchEnvelopeBytes {
				candidates := make([]int, 0, len(results))
				for i := range results {
					if !results[i].OK || alreadySpilled[i] || values[i] == nil || len(results[i].Result) < MinBatchSpillBytes {
						continue
					}
					candidates = append(candidates, i)
				}
				sort.Slice(candidates, func(a, b int) bool {
					ia, ib := candidates[a], candidates[b]
					if len(results[ia].Result) != len(results[ib].Result) {
						return len(results[ia].Result) > len(results[ib].Result)
					}
					return ia > ib
				})
				for _, i := range candidates {
					if cumulativeBytes <= MaxBatchEnvelopeBytes {
						break
					}
					if spilled, ok := d.batchSpiller(ctx, results[i].Name, values[i]); ok {
						if encoded, err := json.Marshal(spilled); err == nil {
							origOK := results[i].OK
							cumulativeBytes = cumulativeBytes - len(results[i].Result) + len(encoded)
							results[i].Result = encoded
							results[i].OK = origOK && CallSucceeded(spilled, nil)
						}
					}
				}
			}
		}
	} else {
		failed := false
		for i, call := range calls {
			if !valid[i] {
				failed = true
				continue
			}
			if ctx.Err() != nil {
				if !interrupted {
					interrupted = true
					interruptedAt = i
				}
				results[i] = BatchItem{Name: call.Op.Name, Error: ctx.Err().Error(), Skip: true}
				continue
			}
			if failed && stopOnError {
				results[i] = BatchItem{Name: call.Op.Name, Skip: true}
				continue
			}
			results[i] = d.batchResult(ctx, call)
			failed = failed || !results[i].OK
		}
	}
	response := BatchResponse{
		OK:        true,
		LaneEpoch: laneEpoch,
		Results:   results,
	}
	if interrupted {
		at := interruptedAt
		response.Interrupted = true
		response.InterruptedAt = &at
	}
	for _, result := range results {
		response.OK = response.OK && result.OK
		if result.OK {
			response.SucceededCount++
		} else {
			response.FailedCount++
		}
	}
	if response.SucceededCount > 0 && response.FailedCount > 0 {
		response.PartialOK = true
	}
	return response, nil
}

func (d *Dispatcher) batchResult(ctx context.Context, call PreparedCall) BatchItem {
	item, _, _, _ := d.batchResultWithValue(ctx, call)
	return item
}

func (d *Dispatcher) batchResultWithValue(ctx context.Context, call PreparedCall) (BatchItem, any, bool, bool) {
	value, err := d.Execute(ctx, call, true)
	canceled := err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
	item := BatchItem{Name: call.Op.Name, OK: CallSucceeded(value, err)}
	spilled := false
	if err == nil {
		item.Result, err = json.Marshal(value)
		if err == nil && len(item.Result) > MaxBatchResult {
			if d.batchSpiller != nil {
				if replacement, ok := d.batchSpiller(ctx, call.Op.Name, value); ok {
					if encoded, spillErr := json.Marshal(replacement); spillErr == nil && len(encoded) <= MaxBatchResult {
						origOK := item.OK
						item.Result = encoded
						item.OK = origOK && CallSucceeded(replacement, nil)
						value = replacement
						spilled = true
					} else {
						item.Result = nil
						err = errors.New("result exceeds batch output limit; call the operation individually")
					}
				} else {
					item.Result = nil
					err = errors.New("result exceeds batch output limit; call the operation individually")
				}
			} else {
				item.Result = nil
				err = errors.New("result exceeds batch output limit; call the operation individually")
			}
		}
	}
	if err != nil {
		item.OK = false
		item.Error = safefs.TruncateUTF8(err.Error(), 2048)
	}
	return item, value, spilled, canceled
}

func asObject(value any) (map[string]any, error) {
	if object, ok := value.(map[string]any); ok {
		return object, nil
	}
	return nil, errors.New("expected a JSON object")
}

func checkNativeArgument(value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(encoded) > MaxArgumentJSON {
		return fmt.Errorf("exceeds %d bytes", MaxArgumentJSON)
	}
	return nil
}

func decodeArgumentJSON(input string) (any, error) {
	if len(input) > MaxArgumentJSON {
		return nil, fmt.Errorf("exceeds %d bytes", MaxArgumentJSON)
	}
	return gateway.DecodeJSON(strings.NewReader(input), 32)
}

func truncatePiExtraEntries(raw any, compact bool) any {
	maxChars := MaxPiSummaryChars
	if compact {
		maxChars = 36
	}
	switch entries := raw.(type) {
	case []map[string]string:
		out := make([]map[string]string, len(entries))
		for i, e := range entries {
			c := make(map[string]string, len(e))
			for k, v := range e {
				if k == "description" {
					c[k] = truncatePiDescriptionLimit(v, maxChars)
				} else {
					c[k] = v
				}
			}
			out[i] = c
		}
		return out
	case []PiSummaryEntry:
		out := make([]PiSummaryEntry, len(entries))
		for i, e := range entries {
			e.Description = truncatePiDescriptionLimit(e.Description, maxChars)
			out[i] = e
		}
		return out
	default:
		return raw
	}
}

func truncatePiDescriptionLimit(desc string, maxChars int) string {
	s := TruncatePiDescription(desc)
	runes := []rune(s)
	if maxChars > 0 && len(runes) > maxChars {
		if maxChars <= 3 {
			return string(runes[:maxChars])
		}
		return strings.TrimSpace(string(runes[:maxChars-3])) + "..."
	}
	return s
}

func extractPiSummaryEntries(raw any) []PiSummaryEntry {
	switch entries := raw.(type) {
	case []PiSummaryEntry:
		return entries
	case []map[string]string:
		out := make([]PiSummaryEntry, 0, len(entries))
		for _, e := range entries {
			if e["name"] != "" {
				out = append(out, PiSummaryEntry{Name: e["name"], Description: e["description"]})
			}
		}
		return out
	case []map[string]any:
		out := make([]PiSummaryEntry, 0, len(entries))
		for _, e := range entries {
			name, _ := e["name"].(string)
			desc, _ := e["description"].(string)
			if name != "" {
				out = append(out, PiSummaryEntry{Name: name, Description: desc})
			}
		}
		return out
	default:
		return nil
	}
}

func extractPiDescribeTools(extra map[string]any) []PiSummaryEntry {
	var out []PiSummaryEntry
	if pe, ok := extra["pi_extensions"].(map[string]any); ok {
		out = append(out, extractPiSummaryEntries(pe["tools"])...)
	}
	if len(out) == 0 {
		out = append(out, extractPiSummaryEntries(extra["pi_tools"])...)
	}
	return out
}

func filterPiDescribeExtra(extra map[string]any, query string, compact bool) map[string]any {
	pe, ok := extra["pi_extensions"].(map[string]any)
	if !ok {
		return nil
	}
	maxChars := MaxPiSummaryChars
	if compact {
		maxChars = 48
	}
	matchEntries := func(raw any) []map[string]string {
		var matched []map[string]string
		for _, e := range extractPiSummaryEntries(raw) {
			op := Operation{Name: e.Name, Description: e.Description, backend: "piext"}
			if scoreOperationIntent(op, query) > 0 {
				matched = append(matched, map[string]string{
					"name":        e.Name,
					"description": truncatePiDescriptionLimit(e.Description, maxChars),
				})
			}
		}
		return matched
	}
	tools := matchEntries(pe["tools"])
	cmds := matchEntries(pe["commands"])
	if len(tools) == 0 && len(cmds) == 0 {
		return nil
	}
	res := make(map[string]any, 2)
	if len(tools) > 0 {
		res["tools"] = tools
	}
	if len(cmds) > 0 {
		res["commands"] = cmds
	}
	return res
}

// stripUntouchedCrossActionDefaults removes default-populated keys from prev
// that beforeTool did not modify so re-running Prepare after a hook mutation
// does not reject untouched defaults belonging to other actions. Any key added
// or modified by beforeTool is preserved and strictly validated by Prepare.
func stripUntouchedCrossActionDefaults(op Operation, prev, mutated map[string]any) map[string]any {
	out := make(map[string]any, len(mutated))
	for k, v := range mutated {
		if pv, existed := prev[k]; existed && reflect.DeepEqual(pv, v) {
			if arg, ok := op.Arguments[k]; ok && arg.Default != nil && reflect.DeepEqual(v, arg.Default) {
				continue
			}
		}
		out[k] = v
	}
	return out
}
