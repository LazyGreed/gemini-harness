package dispatch_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func fullBackendDispatcher(t *testing.T, backend dispatch.CallBackend) *dispatch.Dispatcher {
	t.Helper()
	ops := dispatch.HarnessCatalog(60)
	backends := map[string]dispatch.CallBackend{}
	for _, op := range ops {
		if b := op.Backend(); b != "" {
			backends[b] = backend
		}
	}
	return dispatch.New(ops, dispatch.ToolSignatures("compact", nil), backends, nil, nil)
}

func TestActionValidationHintsAndReadOnlyPredicates(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	d := fullBackendDispatcher(t, func(_ context.Context, name string, args map[string]any) (any, error) {
		mu.Lock()
		calls = append(calls, name)
		mu.Unlock()
		return args, nil
	})
	ctx := context.Background()

	// Unknown action: typo gets closest suggestion + sorted valid actions.
	_, err := d.Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "blam"},
	})
	if err == nil {
		t.Fatal("expected error for unknown git_ops action")
	}
	if !strings.Contains(err.Error(), `did you mean "blame"`) || !strings.Contains(err.Error(), "valid:") {
		t.Fatalf("expected closest suggestion and valid list, got %q", err.Error())
	}

	// Unknown action: gibberish lists valid actions without bogus suggestion.
	_, err = d.Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "zzzzzzzzzz"},
	})
	if err == nil {
		t.Fatal("expected error for gibberish git_ops action")
	}
	if strings.Contains(err.Error(), "did you mean") || !strings.Contains(err.Error(), "valid:") {
		t.Fatalf("expected valid list without suggestion, got %q", err.Error())
	}

	// Per-action arg validation: cross-action arg rejected with action-scoped valid list.
	_, err = d.Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "status", "grep": "fix"},
	})
	if err == nil {
		t.Fatal("expected error for grep arg on git_ops(status)")
	}
	if !strings.Contains(err.Error(), `unknown argument "grep"`) || strings.Contains(err.Error(), "branch_action") || strings.Contains(err.Error(), "start_line") {
		t.Fatalf("expected action-scoped unknown arg error, got %q", err.Error())
	}

	// Alias preservation (project -> project_id) on action-scoped op.
	res, err := d.Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "status", "project": "demo"},
	})
	if err != nil {
		t.Fatalf("expected project alias to be accepted on git_ops(status), got %v", err)
	}
	if got := res.(map[string]any)["project_id"]; got != "demo" {
		t.Fatalf("expected project alias bound to project_id, got %v", got)
	}

	// git_ops branch/tag/stash read-only when sub-action is "" or "list".
	for _, tc := range []struct {
		action   string
		subKey   string
		subVal   string
		mutating bool
	}{
		{"branch", "branch_action", "", false},
		{"branch", "branch_action", "list", false},
		{"branch", "branch_action", "create", true},
		{"tag", "tag_action", "", false},
		{"tag", "tag_action", "list", false},
		{"tag", "tag_action", "delete", true},
		{"stash", "stash_action", "", false},
		{"stash", "stash_action", "list", false},
		{"stash", "stash_action", "push", true},
	} {
		args := map[string]any{"action": tc.action}
		if tc.subVal != "" {
			args[tc.subKey] = tc.subVal
		}
		_, err := d.Call(ctx, "inspect", map[string]any{"name": "git_ops", "args": args})
		if tc.mutating && err == nil {
			t.Errorf("git_ops(%s, %s=%q) should be rejected by inspect", tc.action, tc.subKey, tc.subVal)
		}
		if !tc.mutating && err != nil {
			t.Errorf("git_ops(%s, %s=%q) should be allowed by inspect, got %v", tc.action, tc.subKey, tc.subVal, err)
		}
	}

	// batch_read accepts read-only branch/tag/stash list calls and rejects mutating ones.
	brVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "git_ops", "args": map[string]any{"action": "branch", "branch_action": "list"}},
			map[string]any{"name": "git_ops", "args": map[string]any{"action": "tag"}},
			map[string]any{"name": "git_ops", "args": map[string]any{"action": "stash", "stash_action": "list"}},
			map[string]any{"name": "git_ops", "args": map[string]any{"action": "branch", "branch_action": "create"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read failed: %v", err)
	}
	br := brVal.(dispatch.BatchResponse)
	if br.SucceededCount != 3 || br.FailedCount != 1 {
		t.Fatalf("expected 3 succeeded and 1 failed, got %+v", br)
	}
	if !strings.Contains(br.Results[3].Error, "git_ops(branch)") || !strings.Contains(br.Results[3].Error, "use act or batch") {
		t.Fatalf("expected op/action name and 'use act or batch' in error, got %q", br.Results[3].Error)
	}
}

func TestWaveOneActionsAndArgsRegistered(t *testing.T) {
	d := fullBackendDispatcher(t, func(_ context.Context, _ string, args map[string]any) (any, error) {
		return args, nil
	})
	ctx := context.Background()

	requiredArgs := map[string][]string{
		"git_ops":     {"grep", "author", "since", "until", "include_remote", "start_line", "end_line"},
		"job_inspect": {"limit", "strip_ansi", "pattern"},
		"pty_session": {"env"},
		"browser_cdp": {"request_id", "max_bytes"},
		"monitor":     {"job_id", "session_id"},
		"file_tree":   {"format"},
		"file_read":   {"max_entries"},
		"lsp_query":   {"limit"},
		"test_run":    {"verbose", "package"},
	}
	for opName, args := range requiredArgs {
		op, ok := d.CatalogOperation(opName)
		if !ok {
			t.Fatalf("missing catalog operation %q", opName)
		}
		for _, arg := range args {
			if _, exists := op.Arguments[arg]; !exists {
				t.Errorf("%s missing argument %q", opName, arg)
			}
		}
	}

	readOnlyActions := map[string][]string{
		"git_ops":     {"show", "blame"},
		"pty_session": {"attach"},
		"browser_cdp": {"network_body"},
	}
	for opName, actions := range readOnlyActions {
		op, _ := d.CatalogOperation(opName)
		for _, act := range actions {
			ro, ok := op.Actions[act]
			if !ok {
				t.Errorf("%s missing action %q", opName, act)
			} else if !ro {
				t.Errorf("%s action %q should be read-only", opName, act)
			}
		}
	}

	// Verify action-scoped describe schemas include new Wave 1 actions & args.
	for _, check := range []struct {
		op     string
		action string
		want   []string
	}{
		{"git_ops", "show", []string{"ref", "stat"}},
		{"git_ops", "blame", []string{"paths", "start_line", "end_line"}},
		{"git_ops", "log", []string{"grep", "author", "since", "until"}},
		{"git_ops", "branch", []string{"include_remote"}},
		{"pty_session", "attach", []string{"session_id"}},
		{"pty_session", "open", []string{"env"}},
		{"browser_cdp", "network_body", []string{"request_id", "max_bytes"}},
		{"lsp_query", "references", []string{"limit"}},
	} {
		val, err := d.Call(ctx, "describe", map[string]any{"name": check.op, "action": check.action})
		if err != nil {
			t.Fatalf("describe(%s, %s) failed: %v", check.op, check.action, err)
		}
		wire := toWireMap(t, val)
		argsMap, _ := wire["arguments"].(map[string]any)
		if argsMap == nil {
			if schema, ok := wire["input_schema"].(map[string]any); ok {
				argsMap, _ = schema["properties"].(map[string]any)
			}
		}
		for _, arg := range check.want {
			if _, ok := argsMap[arg]; !ok {
				t.Errorf("describe(%s, %s) missing arg %q in wire %v", check.op, check.action, arg, wire)
			}
		}
	}
}

func TestDescribeQuerySynonymsPiCompactAndUnknownSuggestions(t *testing.T) {
	d := fullBackendDispatcher(t, func(_ context.Context, _ string, args map[string]any) (any, error) {
		return args, nil
	})
	d.SetDescribeExtra(func() map[string]any {
		return map[string]any{
			"pi_extensions": map[string]any{
				"tools": []map[string]any{
					{"name": "lint_diagnostics", "description": "Run lint diagnostics across workspace files"},
					{"name": "unrelated_tool", "description": "Play elevator music"},
				},
			},
		}
	})
	ctx := context.Background()

	// Expanded intent synonyms.
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"screenshot png image", "browser_cdp"},
		{"restart server service", "desktop_manage"},
		{"blame", "git_ops"},
		{"references usages", "lsp_query"},
		{"diagnostics", "lsp_query"},
	} {
		val, err := d.Call(ctx, "describe", map[string]any{"query": tc.query})
		if err != nil {
			t.Fatalf("describe(query=%q) failed: %v", tc.query, err)
		}
		wire := toWireMap(t, val)
		ops, _ := wire["operations"].([]any)
		found := false
		for _, raw := range ops {
			if raw.(map[string]any)["name"] == tc.want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("describe(query=%q) expected %q in results, got %v", tc.query, tc.want, ops)
		}
	}

	// Pi extensions scored in query mode even without pi/ext/plugin/skill/package keywords.
	diagVal, err := d.Call(ctx, "describe", map[string]any{"query": "diagnostics"})
	if err != nil {
		t.Fatalf("describe(query=diagnostics) failed: %v", err)
	}
	diagWire := toWireMap(t, diagVal)
	piExt, ok := diagWire["pi_extensions"].(map[string]any)
	if !ok {
		t.Fatalf("expected pi_extensions in diagnostics query response, got %+v", diagWire)
	}
	piTools, _ := piExt["tools"].([]any)
	if len(piTools) != 1 || piTools[0].(map[string]any)["name"] != "lint_diagnostics" {
		t.Fatalf("expected only lint_diagnostics in pi_extensions, got %+v", piTools)
	}

	// compact=true retains read_actions / write_actions only for ops with actions.
	compactVal, err := d.Call(ctx, "describe", map[string]any{"compact": true})
	if err != nil {
		t.Fatalf("describe(compact=true) failed: %v", err)
	}
	compactWire := toWireMap(t, compactVal)
	opsByName := map[string]map[string]any{}
	for _, raw := range compactWire["operations"].([]any) {
		m := raw.(map[string]any)
		opsByName[m["name"].(string)] = m
	}
	if _, hasRead := opsByName["file_read"]["read_actions"]; hasRead {
		t.Errorf("file_read (no actions) should omit read_actions in compact=true")
	}
	if _, hasWrite := opsByName["file_read"]["write_actions"]; hasWrite {
		t.Errorf("file_read (no actions) should omit write_actions in compact=true")
	}
	gitCompact := opsByName["git_ops"]
	if gitCompact["read_actions"] == nil || gitCompact["write_actions"] == nil {
		t.Fatalf("git_ops should expose read_actions and write_actions in compact=true, got %+v", gitCompact)
	}
	var gitReads []string
	for _, a := range gitCompact["read_actions"].([]any) {
		gitReads = append(gitReads, a.(string))
	}
	if !slices.Contains(gitReads, "blame") || !slices.Contains(gitReads, "show") {
		t.Errorf("expected blame and show in git_ops read_actions, got %v", gitReads)
	}

	// UnknownOperationError: gibberish has no suggestion; close typo suggests match.
	_, err = d.Call(ctx, "inspect", map[string]any{"name": "nonexistent_op"})
	if err == nil {
		t.Fatal("expected UnknownOperationError for nonexistent_op")
	}
	if strings.Contains(err.Error(), "did you mean") {
		t.Errorf("gibberish nonexistent_op should not suggest unrelated ops, got %q", err.Error())
	}

	_, err = d.Call(ctx, "inspect", map[string]any{"name": "file_raed"})
	if err == nil {
		t.Fatal("expected UnknownOperationError for file_raed")
	}
	if !strings.Contains(err.Error(), "did you mean") || !strings.Contains(err.Error(), "file_read") {
		t.Errorf("close typo file_raed should suggest file_read, got %q", err.Error())
	}
}

func TestBatchDescribeStopOnErrorAndSpiller(t *testing.T) {
	var mu sync.Mutex
	var called []string
	d := fullBackendDispatcher(t, func(_ context.Context, name string, args map[string]any) (any, error) {
		mu.Lock()
		called = append(called, name)
		mu.Unlock()
		if p, ok := args["path"].(string); ok && strings.HasPrefix(p, "size:") {
			if sz, err := strconv.Atoi(strings.TrimPrefix(p, "size:")); err == nil && sz > 0 {
				return map[string]any{"blob": strings.Repeat("a", sz)}, nil
			}
		}
		return args, nil
	})
	ctx := context.Background()

	// 1. describe allowed inside batch_read.
	brVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "describe", "args": map[string]any{"name": "file_read"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "README.md"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read with describe failed: %v", err)
	}
	br := brVal.(dispatch.BatchResponse)
	if !br.OK || br.SucceededCount != 2 || !br.Results[0].OK || !br.Results[1].OK {
		t.Fatalf("expected both describe and file_read to succeed in batch_read, got %+v", br)
	}

	// 2. Sequential batch with stop_on_error: false records validation error and continues.
	called = nil
	seqVal, err := d.Call(ctx, "batch", map[string]any{
		"stop_on_error": false,
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "first.go"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "bad.go", "bogus": 1}},
			map[string]any{"name": "file_write", "args": map[string]any{"path": "last.go", "content": "ok"}},
		},
	})
	if err != nil {
		t.Fatalf("sequential batch with stop_on_error=false should not fail upfront: %v", err)
	}
	seq := seqVal.(dispatch.BatchResponse)
	if seq.OK || !seq.PartialOK || seq.SucceededCount != 2 || seq.FailedCount != 1 {
		t.Fatalf("unexpected stop_on_error=false response: %+v", seq)
	}
	if !seq.Results[0].OK || seq.Results[1].OK || !seq.Results[2].OK {
		t.Fatalf("expected item 0 & 2 OK and item 1 failed, got %+v", seq.Results)
	}
	if len(called) != 2 || called[0] != "file_read" || called[1] != "file_write" {
		t.Fatalf("expected only valid items dispatched, got %v", called)
	}

	// 3. Without spiller, item > MaxBatchResult hard-fails.
	oversize := dispatch.MaxBatchResult + 4096
	noSpillVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", oversize)}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read returned top-level error: %v", err)
	}
	noSpill := noSpillVal.(dispatch.BatchResponse)
	if noSpill.Results[0].OK || !strings.Contains(noSpill.Results[0].Error, "batch output limit") {
		t.Fatalf("expected oversize error without spiller, got %+v", noSpill.Results[0])
	}

	// 4. With spiller, single item > MaxBatchResult auto-spills cleanly.
	var spillCount atomic.Int32
	d.SetBatchSpiller(func(_ context.Context, opName string, _ any) (any, bool) {
		spillCount.Add(1)
		return map[string]any{"spilled": true, "op": opName}, true
	})
	spillVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", oversize)}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read with spiller failed: %v", err)
	}
	spilled := spillVal.(dispatch.BatchResponse)
	if !spilled.OK || !spilled.Results[0].OK {
		t.Fatalf("expected spilled item to succeed, got %+v", spilled)
	}
	if m := toWireMap(t, spilled.Results[0].Result); m["spilled"] != true {
		t.Fatalf("expected spilled payload, got %#v", m)
	}

	// 5. Cumulative MaxBatchEnvelopeBytes spills subsequent items in batch_read.
	spillCount.Store(0)
	chunk := 30 << 10 // 30 KiB each; 2 items = 60 KiB <= 64 KiB, 3rd crosses 64 KiB
	envVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", chunk)}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", chunk)}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", chunk)}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read envelope test failed: %v", err)
	}
	env := envVal.(dispatch.BatchResponse)
	if !env.OK || env.SucceededCount != 3 {
		t.Fatalf("expected all 3 items OK, got %+v", env)
	}
	if _, wasSpilled := toWireMap(t, env.Results[0].Result)["spilled"]; wasSpilled {
		t.Errorf("item 0 should remain inline")
	}
	if _, wasSpilled := toWireMap(t, env.Results[1].Result)["spilled"]; wasSpilled {
		t.Errorf("item 1 should remain inline")
	}
	if m2 := toWireMap(t, env.Results[2].Result); m2["spilled"] != true {
		t.Errorf("item 2 should have been spilled once cumulative bytes exceeded MaxBatchEnvelopeBytes, got %#v", m2)
	}
	if spillCount.Load() != 1 {
		t.Errorf("expected exactly 1 spill call, got %d", spillCount.Load())
	}

	// 6. Largest items (>= 1 KiB) spill first; small trailing items (< 1 KiB) are never spilled.
	spillCount.Store(0)
	mixedVal, err := d.Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", 20<<10)}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", 50<<10)}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": fmt.Sprintf("size:%d", 20<<10)}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "size:500"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read mixed-size envelope test failed: %v", err)
	}
	mixed := mixedVal.(dispatch.BatchResponse)
	if !mixed.OK || mixed.SucceededCount != 4 {
		t.Fatalf("expected all 4 mixed items OK, got %+v", mixed)
	}
	if _, wasSpilled := toWireMap(t, mixed.Results[0].Result)["spilled"]; wasSpilled {
		t.Errorf("item 0 (20 KiB) should remain inline after spilling largest item")
	}
	if m1 := toWireMap(t, mixed.Results[1].Result); m1["spilled"] != true {
		t.Errorf("item 1 (50 KiB, largest) should have been spilled first, got %#v", m1)
	}
	if _, wasSpilled := toWireMap(t, mixed.Results[2].Result)["spilled"]; wasSpilled {
		t.Errorf("item 2 (20 KiB) should remain inline after spilling largest item")
	}
	if _, wasSpilled := toWireMap(t, mixed.Results[3].Result)["spilled"]; wasSpilled {
		t.Errorf("item 3 (500 B < 1 KiB) must never be spilled")
	}
	if spillCount.Load() != 1 {
		t.Errorf("expected exactly 1 spill call for mixed-size batch, got %d", spillCount.Load())
	}
}
