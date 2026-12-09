package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/idempotency"
)

const (
	maxBatchCalls    = 16
	maxParallelReads = 4
	maxArgumentJSON  = 256 << 10
	maxBatchResult   = 256 << 10
)

var errEmergencyStop = errors.New("emergency stop is engaged; mutating tools are disabled until restart")

type callBackend func(context.Context, string, map[string]any) (any, error)

type dispatcher struct {
	catalog       map[string]operation
	published     map[string]operation
	routes        map[string]callBackend
	reads         chan struct{}
	latch         context.Context
	trip          context.CancelFunc
	stop          func()
	stopOnce      sync.Once
	stopped       chan struct{}
	audit         *auditLog
	idempotency   *idempotency.Store
	projectRouter func(context.Context, string, map[string]any) (map[string]any, error)
	beforeTool    func(context.Context, string, map[string]any) (map[string]any, error)
	afterTool     func(context.Context, string, map[string]any, any) (any, error)
	describeExtra func() map[string]any
	piextLookup   func(toolName string) (operation, bool)
}

func newDispatcher(operations, published []operation, routes map[string]callBackend, audit *auditLog, stop func()) *dispatcher {
	latch, trip := context.WithCancel(context.Background())
	d := &dispatcher{catalog: make(map[string]operation), published: make(map[string]operation), routes: routes,
		reads: make(chan struct{}, maxParallelReads), latch: latch, trip: trip, stop: stop, stopped: make(chan struct{}), audit: audit}
	for _, op := range operations {
		d.catalog[op.Name] = op
	}
	for _, op := range published {
		d.published[op.Name] = op
	}
	return d
}

func (d *dispatcher) emergencyStop() {
	d.stopOnce.Do(func() {
		started := time.Now()
		d.trip()
		d.record("emergency_stop", "", true, started)
		go func() {
			defer close(d.stopped)
			if d.stop != nil {
				d.stop()
			}
		}()
	})
}

func (d *dispatcher) record(event, tool string, ok bool, started time.Time) {
	d.recordValue(event, tool, ok, started, nil)
}

func (d *dispatcher) recordValue(event, tool string, ok bool, started time.Time, value any) {
	if d.audit != nil {
		respBytes := 0
		if value != nil {
			if raw, err := json.Marshal(value); err == nil {
				respBytes = len(raw)
			}
		}
		if err := d.audit.write(event, tool, ok, started, respBytes); err != nil {
			log.Print("could not write tool audit")
		}
	}
}

func (d *dispatcher) call(ctx context.Context, tool string, raw map[string]any) (value any, err error) {
	started := time.Now()
	auditName := ""
	defer func() { d.recordValue("tool_request", auditName, callSucceeded(value, err), started, value) }()
	op, published := d.published[tool]
	if !published {
		return nil, errors.New("unknown tool")
	}
	auditName = op.Name
	args, readOnly, err := op.bind(raw)
	if err != nil {
		return nil, err
	}
	if op.backend != "gateway" {
		return d.execute(ctx, preparedCall{op, args, readOnly}, false)
	}
	switch tool {
	case "describe":
		if name, _ := args["name"].(string); name != "" {
			if described, known := d.catalog[name]; known {
				return described.description(true), nil
			}
			if described, known := d.published[name]; known {
				return described.description(true), nil
			}
			if strings.HasPrefix(name, "pi:") && d.piextLookup != nil {
				if piOp, ok := d.piextLookup(strings.TrimPrefix(name, "pi:")); ok {
					return piOp.description(true), nil
				}
			}
			return nil, d.unknownOperationError(name)
		}
		items := make([]operation, 0, len(d.catalog))
		includeSchemas := args["include_schemas"] == true
		compact := args["compact"] == true
		query := strings.ToLower(strings.TrimSpace(stringValue(args["query"])))
		for _, item := range sortedOperations(d.catalog) {
			if item.hideFromDescribe {
				continue
			}
			if query != "" && !strings.Contains(strings.ToLower(item.Name), query) &&
				!strings.Contains(strings.ToLower(item.Description), query) &&
				!strings.Contains(strings.ToLower(item.backend), query) {
				continue
			}
			if compact {
				items = append(items, operation{
					Name:        item.Name,
					Description: item.Description,
					ReadOnly:    item.ReadOnly,
				})
				continue
			}
			items = append(items, item.description(includeSchemas))
		}
		resp := map[string]any{"ok": true, "operations": items}
		if d.describeExtra != nil {
			for k, v := range d.describeExtra() {
				resp[k] = v
			}
		}
		return resp, nil
	case "inspect", "act":
		inner, _ := args["args"].(map[string]any)
		call, err := d.prepare(args["name"].(string), inner)
		if err != nil {
			return nil, err
		}
		if tool == "inspect" && !call.readOnly {
			return nil, fmt.Errorf("%s: operation %s must be called through %s", tool, call.op.Name, routeFor(call.readOnly))
		}
		if tool == "act" && call.readOnly && len(call.op.Actions) == 0 {
			return nil, fmt.Errorf("%s: operation %s must be called through %s", tool, call.op.Name, routeFor(call.readOnly))
		}
		if tool == "act" && d.idempotency != nil {
			if rawKey, _ := args["idempotency_key"].(string); strings.TrimSpace(rawKey) != "" {
				key := idempotency.Key(gateway.Principal(ctx), "", rawKey)
				reqHash := idempotency.RequestHash(call.op.Name, call.args)
				val, replayed, execErr := d.idempotency.ExecuteWithHash(ctx, key, reqHash, func() (any, error) {
					return d.execute(ctx, call, true)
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
		}
		return d.execute(ctx, call, true)
	case "batch_read", "batch":
		parallel := tool == "batch_read" || args["parallel"] == true
		stopOnError := !parallel
		if override, given := args["stop_on_error"]; given {
			if parallel {
				return nil, errors.New("stop_on_error applies to sequential batch calls only")
			}
			stopOnError = override.(bool)
		}
		return d.batch(ctx, args["calls"].([]any), parallel, stopOnError)
	default:
		return nil, errors.New("unregistered gateway operation")
	}
}

func routeFor(readOnly bool) string {
	if readOnly {
		return "inspect"
	}
	return "act"
}

type preparedCall struct {
	op       operation
	args     map[string]any
	readOnly bool
}

func (d *dispatcher) prepare(name string, args map[string]any) (preparedCall, error) {
	if strings.HasPrefix(name, "pi:") && d.piextLookup != nil {
		if piOp, ok := d.piextLookup(strings.TrimPrefix(name, "pi:")); ok {
			if args == nil {
				args = map[string]any{}
			}
			return preparedCall{op: piOp, args: args, readOnly: false}, nil
		}
	}
	op, known := d.catalog[name]
	if name == "code_run" {
		op, known = d.published[name]
	}
	if !known {
		return preparedCall{}, d.unknownOperationError(name)
	}
	bound, readOnly, err := op.bind(args)
	return preparedCall{op, bound, readOnly}, err
}

func (d *dispatcher) unknownOperationError(name string) error {
	suggestions := d.suggestOperations(name, 4)
	if len(suggestions) == 0 {
		return fmt.Errorf("unknown operation %q", name)
	}
	return fmt.Errorf("unknown operation %q (did you mean: %s)", name, strings.Join(suggestions, ", "))
}

func (d *dispatcher) suggestOperations(query string, limit int) []string {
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
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ' '
	})
	return parts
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

func (d *dispatcher) execute(ctx context.Context, call preparedCall, audit bool) (value any, err error) {
	if audit {
		started := time.Now()
		defer func() { d.recordValue("operation", call.op.Name, callSucceeded(value, err), started, value) }()
	}
	if !call.readOnly {
		if d.latch.Err() != nil {
			return nil, errEmergencyStop
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		detach := context.AfterFunc(d.latch, cancel)
		defer cancel()
		defer detach()
		if d.latch.Err() != nil {
			return nil, errEmergencyStop
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backend, exists := d.routes[call.op.backend]
	if !exists {
		return nil, fmt.Errorf("%s is unavailable", call.op.Name)
	}
	callArgs := call.args
	if d.projectRouter != nil {
		routed, routeErr := d.projectRouter(ctx, call.op.Name, callArgs)
		if routeErr != nil {
			return nil, routeErr
		}
		if routed != nil {
			callArgs = routed
		}
	}
	if call.op.backend != "piext" && d.beforeTool != nil {
		mutated, hookErr := d.beforeTool(ctx, call.op.Name, callArgs)
		if hookErr != nil {
			return nil, hookErr
		}
		if mutated != nil {
			callArgs = mutated
		}
	}
	res, err := backend(ctx, call.op.Name, callArgs)
	if err != nil {
		return res, err
	}
	if call.op.backend != "piext" && d.afterTool != nil {
		modified, hookErr := d.afterTool(ctx, call.op.Name, callArgs, res)
		if hookErr == nil && modified != nil {
			res = modified
		}
	}
	return compactToolReceipt(call.op.Name, res), nil
}

func callSucceeded(value any, err error) bool {
	if err != nil {
		return false
	}
	if result, ok := value.(map[string]any); ok {
		if ok, exists := result["ok"].(bool); exists {
			return ok
		}
	}
	if result, ok := value.(batchResponse); ok {
		return result.OK
	}
	if result, ok := value.(interface{ ToolFailed() bool }); ok {
		return !result.ToolFailed()
	}
	return true
}

type batchItem struct {
	Name   string          `json:"name"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Skip   bool            `json:"skipped,omitempty"`
}

type batchResponse struct {
	OK             bool        `json:"ok"`
	SucceededCount int         `json:"succeeded_count"`
	FailedCount    int         `json:"failed_count"`
	PartialOK      bool        `json:"partial_ok,omitempty"`
	Results        []batchItem `json:"results"`
}

func (d *dispatcher) batch(ctx context.Context, entries []any, parallel, stopOnError bool) (batchResponse, error) {
	calls := make([]preparedCall, len(entries))
	for i, entry := range entries {
		object, err := asObject(entry)
		if err != nil {
			return batchResponse{}, fmt.Errorf("call %d: %w", i+1, err)
		}
		for key := range object {
			if key != "name" && key != "args" {
				return batchResponse{}, fmt.Errorf("call %d: unknown field %q", i+1, key)
			}
		}
		name, ok := object["name"].(string)
		if !ok || name == "" {
			return batchResponse{}, fmt.Errorf("call %d: name must be a nonempty string", i+1)
		}
		var args map[string]any
		if value, present := object["args"]; present {
			args, err = asObject(value)
			if err != nil {
				return batchResponse{}, fmt.Errorf("call %d args: %w", i+1, err)
			}
		}
		calls[i], err = d.prepare(name, args)
		if err != nil {
			return batchResponse{}, fmt.Errorf("call %d: %w", i+1, err)
		}
		if parallel && !calls[i].readOnly {
			return batchResponse{}, fmt.Errorf("call %d: parallel batches require read-only operations", i+1)
		}
	}
	results := make([]batchItem, len(calls))
	if parallel {
		var workers sync.WaitGroup
		for worker := 0; worker < min(len(calls), maxParallelReads); worker++ {
			workers.Go(func() {
				for i := worker; i < len(calls); i += min(len(calls), maxParallelReads) {
					select {
					case d.reads <- struct{}{}:
						results[i] = d.batchResult(ctx, calls[i])
						<-d.reads
					case <-ctx.Done():
						results[i] = batchItem{Name: calls[i].op.Name, Error: ctx.Err().Error(), Skip: true}
					}
				}
			})
		}
		workers.Wait()
	} else {
		failed := false
		for i, call := range calls {
			if (failed && stopOnError) || ctx.Err() != nil {
				results[i] = batchItem{Name: call.op.Name, Skip: true}
				continue
			}
			results[i] = d.batchResult(ctx, call)
			failed = failed || !results[i].OK
		}
	}
	response := batchResponse{OK: true, Results: results}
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

func (d *dispatcher) batchResult(ctx context.Context, call preparedCall) batchItem {
	value, err := d.execute(ctx, call, true)
	item := batchItem{Name: call.op.Name, OK: callSucceeded(value, err)}
	if err == nil {
		item.Result, err = json.Marshal(value)
		if len(item.Result) > maxBatchResult {
			item.Result = nil
			err = errors.New("result exceeds batch output limit; call the operation individually")
		}
	}
	if err != nil {
		item.OK = false
		item.Error = err.Error()
		if len(item.Error) > 2048 {
			item.Error = item.Error[:2048]
		}
	}
	return item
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
	if len(encoded) > maxArgumentJSON {
		return fmt.Errorf("exceeds %d bytes", maxArgumentJSON)
	}
	return nil
}

func decodeArgumentJSON(input string) (any, error) {
	if len(input) > maxArgumentJSON {
		return nil, fmt.Errorf("exceeds %d bytes", maxArgumentJSON)
	}
	return gateway.DecodeJSON(strings.NewReader(input), 32)
}
