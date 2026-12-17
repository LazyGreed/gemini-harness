package codemode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const staleSwarmToolName = "swarm_manage"

func newParallelTestRunner(t *testing.T, invoke codemode.InvokeFunc) *codemode.Runner {
	t.Helper()
	specs := []codemode.ToolSpec{
		{Name: "repo_map", Description: "map repo", ReadOnly: true},
		{Name: "git_ops", Description: "git ops", ReadOnly: true},
	}
	r := codemode.New(
		t.TempDir(),
		invoke,
		func() []codemode.ToolSpec { return specs },
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)
	r.SetHostMode(func() bool { return true })
	return r
}

func TestParallelJSThunksConcurrentRPC(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var mu sync.Mutex
	called := make([]string, 0, 2)

	// Signal channel ensures both RPC handlers overlap in flight, proving concurrent execution.
	bothStarted := make(chan struct{})
	var started atomic.Int32

	r := newParallelTestRunner(t, func(ctx context.Context, name string, args map[string]any) (any, error) {
		if name == staleSwarmToolName {
			t.Errorf("parallel() must not invoke stale %s", staleSwarmToolName)
			return nil, fmt.Errorf("unexpected %s call", staleSwarmToolName)
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if started.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}

		mu.Lock()
		called = append(called, name)
		mu.Unlock()

		switch name {
		case "repo_map":
			return map[string]any{"tool": "repo_map", "path": args["path"], "files": 42}, nil
		case "git_ops":
			return map[string]any{"tool": "git_ops", "action": args["action"], "clean": true}, nil
		default:
			return nil, fmt.Errorf("unexpected tool %q", name)
		}
	})

	raw, err := r.Call(context.Background(), "codemode", map[string]any{
		"language": "js",
		"code": `
const [repo, git] = await parallel([
  () => tools.repo_map({ path: "." }),
  () => tools.git_ops({ action: "status" }),
]);
text(JSON.stringify({ repo, git }));
`,
	})
	if err != nil {
		t.Fatalf("Runner.Call returned error: %v", err)
	}
	res, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type %T", raw)
	}
	if res["ok"] != true {
		t.Fatalf("expected ok=true, got %v (stderr=%q)", res["ok"], res["stderr"])
	}
	if res["exit_code"] != 0 {
		t.Fatalf("expected exit_code=0, got %v (stderr=%q)", res["exit_code"], res["stderr"])
	}
	if res["tool_calls"] != 2 {
		t.Fatalf("expected tool_calls=2, got %v", res["tool_calls"])
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent execution (maxInFlight >= 2), got %d", maxInFlight.Load())
	}

	var parsed struct {
		Repo map[string]any `json:"repo"`
		Git  map[string]any `json:"git"`
	}
	outStr, _ := res["output"].(string)
	if err := json.Unmarshal([]byte(outStr), &parsed); err != nil {
		t.Fatalf("failed to parse output JSON %q: %v", outStr, err)
	}
	if parsed.Repo["tool"] != "repo_map" || parsed.Git["tool"] != "git_ops" {
		t.Fatalf("unexpected parallel output order/content: %+v", parsed)
	}
}

func TestParallelJSEdgeCases(t *testing.T) {
	r := newParallelTestRunner(t, func(ctx context.Context, name string, args map[string]any) (any, error) {
		if name == staleSwarmToolName {
			return nil, fmt.Errorf("unexpected %s call", staleSwarmToolName)
		}
		return map[string]any{"tool": name, "args": args}, nil
	})

	raw, err := r.Call(context.Background(), "codemode", map[string]any{
		"language": "js",
		"code": `
const empty = await parallel([]);
const direct = await parallel([
  tools.repo_map({ path: "internal" }),
  { tool: "git_ops", args: { action: "diff" } },
]);
text(JSON.stringify({ empty, direct }));
`,
	})
	if err != nil {
		t.Fatalf("Runner.Call returned error: %v", err)
	}
	res := raw.(map[string]any)
	if res["ok"] != true || res["exit_code"] != 0 {
		t.Fatalf("expected ok=true exit_code=0, got ok=%v exit=%v stderr=%q", res["ok"], res["exit_code"], res["stderr"])
	}
	if res["tool_calls"] != 2 {
		t.Fatalf("expected tool_calls=2, got %v", res["tool_calls"])
	}
}

func TestParallelPythonThunksConcurrentRPC(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	bothStarted := make(chan struct{})
	var started atomic.Int32

	r := newParallelTestRunner(t, func(ctx context.Context, name string, args map[string]any) (any, error) {
		if name == staleSwarmToolName {
			t.Errorf("python parallel() must not invoke stale %s", staleSwarmToolName)
			return nil, fmt.Errorf("unexpected %s call", staleSwarmToolName)
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if started.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}

		return map[string]any{"tool": name, "args": args}, nil
	})

	raw, err := r.Call(context.Background(), "codemode", map[string]any{
		"language": "python",
		"code": `
res = parallel([
    lambda: tools.repo_map(path="."),
    lambda: tools.git_ops(action="status"),
])
text(res)
`,
	})
	if err != nil {
		t.Fatalf("Runner.Call returned error: %v", err)
	}
	res := raw.(map[string]any)
	if res["ok"] != true || res["exit_code"] != 0 {
		t.Fatalf("expected ok=true exit_code=0, got ok=%v exit=%v stderr=%q", res["ok"], res["exit_code"], res["stderr"])
	}
	if res["tool_calls"] != 2 {
		t.Fatalf("expected tool_calls=2, got %v", res["tool_calls"])
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent python execution (maxInFlight >= 2), got %d", maxInFlight.Load())
	}
}

func TestStartRPCBridgeRegistersAndUnregistersLoopbackPort(t *testing.T) {
	ctx := context.Background()
	var observedURL *url.URL
	var validateDuringErr error

	r := newParallelTestRunner(t, func(ctx context.Context, name string, args map[string]any) (any, error) {
		rawURL, _ := args["rpc_url"].(string)
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, fmt.Errorf("parse rpc_url %q: %w", rawURL, err)
		}
		observedURL = u
		validateDuringErr = netguard.DefaultFetchPolicy.ValidateURL(ctx, u)
		return map[string]any{"ok": true}, nil
	})

	raw, err := r.Call(ctx, "codemode", map[string]any{
		"language": "js",
		"code":     `await tools.repo_map({ rpc_url: process.env.CODEMODE_RPC_URL });`,
	})
	if err != nil {
		t.Fatalf("Runner.Call returned error: %v", err)
	}
	res := raw.(map[string]any)
	if res["ok"] != true || res["exit_code"] != 0 {
		t.Fatalf("expected ok=true exit_code=0, got ok=%v exit=%v stderr=%q", res["ok"], res["exit_code"], res["stderr"])
	}
	if observedURL == nil {
		t.Fatal("expected CODEMODE_RPC_URL to be observed during execution")
	}
	if !errors.Is(validateDuringErr, netguard.ErrBlockedPort) {
		t.Fatalf("ValidateURL(%q) while registered = %v, want ErrBlockedPort", observedURL, validateDuringErr)
	}
	if err := netguard.DefaultFetchPolicy.ValidateURL(ctx, observedURL); err != nil {
		t.Fatalf("ValidateURL(%q) after Call = %v, want nil", observedURL, err)
	}
}
