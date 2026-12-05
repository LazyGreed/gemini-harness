package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"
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
	catalog   map[string]operation
	published map[string]operation
	routes    map[string]callBackend
	reads     chan struct{}
	latch     context.Context
	trip      context.CancelFunc
	stop      func()
	stopOnce  sync.Once
	stopped   chan struct{}
	audit     *auditLog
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
	if d.audit != nil {
		if err := d.audit.write(event, tool, ok, started); err != nil {
			log.Print("could not write tool audit")
		}
	}
}

func (d *dispatcher) call(ctx context.Context, tool string, raw map[string]any) (value any, err error) {
	started := time.Now()
	auditName := ""
	defer func() { d.record("tool_request", auditName, callSucceeded(value, err), started) }()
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
				return described, nil
			}
			if described, known := d.published[name]; known {
				return described, nil
			}
			return nil, fmt.Errorf("unknown operation %q", name)
		}
		items := make([]operation, 0, len(d.catalog))
		for _, item := range sortedOperations(d.catalog) {
			items = append(items, operation{Name: item.Name, Description: item.Description, ReadOnly: item.ReadOnly, Actions: item.Actions})
		}
		return map[string]any{"ok": true, "operations": items}, nil
	case "inspect", "act":
		var inner map[string]any
		if input, present := args["args_json"]; present {
			decoded, err := decodeArgumentJSON(input.(string))
			if err != nil {
				return nil, fmt.Errorf("args_json: %w", err)
			}
			inner, err = asObject(decoded)
			if err != nil {
				return nil, fmt.Errorf("args_json: %w", err)
			}
		}
		call, err := d.prepare(args["name"].(string), inner)
		if err != nil {
			return nil, err
		}
		if (tool == "inspect") != call.readOnly {
			return nil, fmt.Errorf("%s: operation %s must be called through %s", tool, call.op.Name, routeFor(call.readOnly))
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
		return d.batch(ctx, args["calls_json"].(string), parallel, stopOnError)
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
	op, known := d.catalog[name]
	if !known {
		return preparedCall{}, fmt.Errorf("unknown operation %q", name)
	}
	bound, readOnly, err := op.bind(args)
	return preparedCall{op, bound, readOnly}, err
}

func (d *dispatcher) execute(ctx context.Context, call preparedCall, audit bool) (value any, err error) {
	if audit {
		started := time.Now()
		defer func() { d.record("operation", call.op.Name, callSucceeded(value, err), started) }()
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
	return backend(ctx, call.op.Name, call.args)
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
	OK      bool        `json:"ok"`
	Results []batchItem `json:"results"`
}

func (d *dispatcher) batch(ctx context.Context, input string, parallel, stopOnError bool) (batchResponse, error) {
	decoded, err := decodeArgumentJSON(input)
	if err != nil {
		return batchResponse{}, fmt.Errorf("calls_json: %w", err)
	}
	entries, ok := decoded.([]any)
	if !ok || len(entries) < 1 || len(entries) > maxBatchCalls {
		return batchResponse{}, fmt.Errorf("calls_json must be an array of 1 to %d calls", maxBatchCalls)
	}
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

func decodeArgumentJSON(input string) (any, error) {
	if len(input) > maxArgumentJSON {
		return nil, fmt.Errorf("exceeds %d bytes", maxArgumentJSON)
	}
	decoder := json.NewDecoder(strings.NewReader(input))
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder, 0)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("expected exactly one JSON value")
	}
	return value, nil
}

func decodeJSONValue(decoder *json.Decoder, depth int) (any, error) {
	if depth > 32 {
		return nil, errors.New("JSON nesting exceeds 32 levels")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, duplicate := object[name]; duplicate {
				return nil, fmt.Errorf("duplicate JSON key %q", name)
			}
			object[name], err = decodeJSONValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
		}
		_, err := decoder.Token()
		return object, err
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			item, err := decodeJSONValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		_, err := decoder.Token()
		return array, err
	default:
		return token, nil
	}
}
