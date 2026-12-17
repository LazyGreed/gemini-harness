package codemode_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func newErgonomicsRunner(t *testing.T, invoke codemode.InvokeFunc) *codemode.Runner {
	t.Helper()
	if invoke == nil {
		invoke = func(_ context.Context, name string, args map[string]any) (any, error) {
			return map[string]any{"tool": name, "args": args}, nil
		}
	}
	r := codemode.New(
		t.TempDir(),
		invoke,
		func() []codemode.ToolSpec {
			return []codemode.ToolSpec{
				{Name: "echo", Description: "Echo", ReadOnly: true},
				{Name: "block", Description: "Block until canceled", ReadOnly: true},
			}
		},
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)
	r.SetHostMode(func() bool { return true })
	return r
}

func TestSelectAliasAndSyncJSProjection(t *testing.T) {
	r := newErgonomicsRunner(t, nil)

	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		res, err := r.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"code": `
const sample = { a: { b: 42, secret: "drop" }, extra: "no" };
const list = [{ a: { b: 1, secret: "x" } }, { a: { b: 2, secret: "y" } }];
const syncAlias = select(sample, ["a.b"]);
const syncFull = selectFields(sample, ["a.b"]);
const awaitedAlias = await select(sample, ["a.b"]);
const awaitedFull = await selectFields(sample, ["a.b"]);
const projectedList = select(list, ["a.b"]);
return { syncAlias, syncFull, awaitedAlias, awaitedFull, projectedList };
`,
		})
		if err != nil {
			t.Fatalf("js select test failed: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != true {
			t.Fatalf("expected js ok=true, got %+v", m)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(m["output"].(string)), &parsed); err != nil {
			t.Fatalf("unmarshal js output: %v (raw=%q)", err, m["output"])
		}
		for _, key := range []string{"syncAlias", "syncFull", "awaitedAlias", "awaitedFull"} {
			obj, ok := parsed[key].(map[string]any)
			if !ok {
				t.Fatalf("%s not an object: %#v", key, parsed[key])
			}
			aObj, ok := obj["a"].(map[string]any)
			if !ok || aObj["b"] != float64(42) {
				t.Fatalf("%s unexpected projection: %#v", key, obj)
			}
			if _, hasSecret := aObj["secret"]; hasSecret {
				t.Fatalf("%s leaked secret field: %#v", key, obj)
			}
			if _, hasExtra := obj["extra"]; hasExtra {
				t.Fatalf("%s leaked extra field: %#v", key, obj)
			}
		}
		arr, ok := parsed["projectedList"].([]any)
		if !ok || len(arr) != 2 {
			t.Fatalf("expected 2 projected list items, got %#v", parsed["projectedList"])
		}
	}

	if _, err := exec.LookPath("python3"); err == nil {
		res, err := r.Call(context.Background(), "codemode", map[string]any{
			"language": "python",
			"code": `
sample = {"a": {"b": 42, "secret": "drop"}, "extra": "no"}
via_alias = select(sample, ["a.b"])
via_full = select_fields(sample, ["a.b"])
text({"via_alias": via_alias, "via_full": via_full})
`,
		})
		if err != nil {
			t.Fatalf("python select test failed: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != true {
			t.Fatalf("expected python ok=true, got %+v", m)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(m["output"].(string)), &parsed); err != nil {
			t.Fatalf("unmarshal python output: %v (raw=%q)", err, m["output"])
		}
		for _, key := range []string{"via_alias", "via_full"} {
			obj := parsed[key].(map[string]any)
			aObj := obj["a"].(map[string]any)
			if aObj["b"] != float64(42) {
				t.Fatalf("%s unexpected projection: %#v", key, obj)
			}
			if _, hasSecret := aObj["secret"]; hasSecret {
				t.Fatalf("%s leaked secret field: %#v", key, obj)
			}
		}
	}
}

func TestScriptAndPlanTimeoutReportsExplicitFields(t *testing.T) {
	// 1. Script timeout (JS & Python) reports ok=false, timed_out=true, canceled=false, actionable error.
	timeoutRunner := newErgonomicsRunner(t, nil)

	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		res, err := timeoutRunner.Call(context.Background(), "codemode", map[string]any{
			"language":    "js",
			"timeout_sec": 1,
			"code":        `await new Promise((resolve) => setTimeout(resolve, 10000));`,
		})
		if err != nil {
			t.Fatalf("js timeout call returned Go error: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != false || m["timed_out"] != true || m["canceled"] != false {
			t.Fatalf("expected js timed_out=true canceled=false ok=false, got %+v", m)
		}
		errMsg, _ := m["error"].(string)
		if !strings.Contains(strings.ToLower(errMsg), "timed out") {
			t.Fatalf("expected js timeout error message, got %q (%+v)", errMsg, m)
		}
	}

	if _, err := exec.LookPath("python3"); err == nil {
		res, err := timeoutRunner.Call(context.Background(), "codemode", map[string]any{
			"language":    "python",
			"timeout_sec": 1,
			"code":        `import threading; threading.Event().wait(10)`,
		})
		if err != nil {
			t.Fatalf("python timeout call returned Go error: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != false || m["timed_out"] != true || m["canceled"] != false {
			t.Fatalf("expected python timed_out=true canceled=false ok=false, got %+v", m)
		}
		errMsg, _ := m["error"].(string)
		if !strings.Contains(strings.ToLower(errMsg), "timed out") {
			t.Fatalf("expected python timeout error message, got %q (%+v)", errMsg, m)
		}
	}

	// 2. Caller ctx cancel reports ok=false, canceled=true, timed_out=false, actionable error.
	if _, err := exec.LookPath("python3"); err == nil {
		started := make(chan struct{}, 1)
		cancelRunner := newErgonomicsRunner(t, func(ctx context.Context, name string, _ map[string]any) (any, error) {
			if name == "block" {
				started <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return map[string]any{"ok": true}, nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type callOut struct {
			res any
			err error
		}
		done := make(chan callOut, 1)
		go func() {
			res, err := cancelRunner.Call(ctx, "codemode", map[string]any{
				"language":    "python",
				"timeout_sec": 30,
				"code":        `tools.block()`,
			})
			done <- callOut{res: res, err: err}
		}()

		testutil.WaitForChan(t, started, 5*time.Second, "script to enter block tool")
		cancel()
		out := testutil.WaitForChan(t, done, 5*time.Second, "codemode return after cancel")
		if out.err != nil {
			t.Fatalf("cancel call returned Go error: %v", out.err)
		}
		m := out.res.(map[string]any)
		if m["ok"] != false || m["canceled"] != true || m["timed_out"] != false {
			t.Fatalf("expected canceled=true timed_out=false ok=false, got %+v", m)
		}
		errMsg, _ := m["error"].(string)
		if !strings.Contains(strings.ToLower(errMsg), "cancel") {
			t.Fatalf("expected cancel error message, got %q (%+v)", errMsg, m)
		}
	}

	// 3. RunPlan timeout and cancel set TimedOut / Canceled booleans.
	planRunner := newErgonomicsRunner(t, func(ctx context.Context, _ string, _ map[string]any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer timeoutCancel()
	planRes, err := planRunner.RunPlan(timeoutCtx, codemode.Plan{
		TimeoutSec: 5,
		Steps:      []codemode.Step{{ID: "slow", Tool: "block"}},
	})
	if err != nil {
		t.Fatalf("RunPlan timeout returned Go error: %v", err)
	}
	if planRes.OK || !planRes.TimedOut || planRes.Canceled || planRes.Error == "" {
		t.Fatalf("expected PlanResult OK=false TimedOut=true Canceled=false, got %+v", planRes)
	}

	cancelCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	cancelPlanRes, err := planRunner.RunPlan(cancelCtx, codemode.Plan{
		TimeoutSec: 5,
		Steps:      []codemode.Step{{ID: "canceled_step", Tool: "block"}},
	})
	if err != nil {
		t.Fatalf("RunPlan cancel returned Go error: %v", err)
	}
	if cancelPlanRes.OK || !cancelPlanRes.Canceled || cancelPlanRes.TimedOut || cancelPlanRes.Error == "" {
		t.Fatalf("expected PlanResult OK=false Canceled=true TimedOut=false, got %+v", cancelPlanRes)
	}
}

func TestToolCallBudgetExactCountOnRejection(t *testing.T) {
	var invoked atomic.Int32
	r := newErgonomicsRunner(t, func(_ context.Context, name string, args map[string]any) (any, error) {
		invoked.Add(1)
		return map[string]any{"tool": name, "args": args}, nil
	})

	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		invoked.Store(0)
		res, err := r.Call(context.Background(), "codemode", map[string]any{
			"language":       "js",
			"max_tool_calls": 2,
			"code": `
await tools.echo({ n: 1 });
await tools.echo({ n: 2 });
let rejected = 0;
for (let i = 0; i < 3; i++) {
  try {
    await tools.echo({ n: 3 + i });
  } catch (e) {
    if (String(e).includes("max_tool_calls")) rejected++;
  }
}
return { rejected };
`,
		})
		if err != nil {
			t.Fatalf("js budget test failed: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != true {
			t.Fatalf("expected js ok=true with caught rejections, got %+v", m)
		}
		if m["tool_calls"] != 2 {
			t.Fatalf("expected exact tool_calls=2, got %v (invoked=%d)", m["tool_calls"], invoked.Load())
		}
		if invoked.Load() != 2 {
			t.Fatalf("expected invoke called exactly 2 times, got %d", invoked.Load())
		}
		if !strings.Contains(m["output"].(string), `"rejected": 3`) {
			t.Fatalf("expected 3 caught rejections, got %q", m["output"])
		}
	}

	if _, err := exec.LookPath("python3"); err == nil {
		invoked.Store(0)
		res, err := r.Call(context.Background(), "codemode", map[string]any{
			"language":       "python",
			"max_tool_calls": 1,
			"code":           `tools.echo(n=1); tools.echo(n=2)`,
		})
		if err != nil {
			t.Fatalf("python budget test failed: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != false || !strings.Contains(m["stderr"].(string), "max_tool_calls") {
			t.Fatalf("expected python budget failure, got %+v", m)
		}
		if m["tool_calls"] != 1 {
			t.Fatalf("expected exact python tool_calls=1, got %v", m["tool_calls"])
		}
		if invoked.Load() != 1 {
			t.Fatalf("expected python invoke count=1, got %d", invoked.Load())
		}
	}

	invoked.Store(0)
	planRes, err := r.RunPlan(context.Background(), codemode.Plan{
		MaxToolCalls: 1,
		Steps: []codemode.Step{
			{ID: "first", Tool: "echo", Args: map[string]any{"n": 1}},
			{ID: "second", Tool: "echo", Args: map[string]any{"n": 2}},
		},
	})
	if err != nil {
		t.Fatalf("RunPlan budget test failed: %v", err)
	}
	if planRes.OK || !strings.Contains(planRes.Error, "max_tool_calls") {
		t.Fatalf("expected plan budget failure, got %+v", planRes)
	}
	if planRes.ToolCalls != 1 {
		t.Fatalf("expected exact PlanResult.ToolCalls=1, got %d", planRes.ToolCalls)
	}
	if invoked.Load() != 1 {
		t.Fatalf("expected plan invoke count=1, got %d", invoked.Load())
	}
}

func TestEmptyInputErrorMentionsCodeAndPlan(t *testing.T) {
	checkEmptyErr := func(t *testing.T, label string, r *codemode.Runner) {
		t.Helper()
		_, err := r.Call(context.Background(), "codemode", map[string]any{})
		if err == nil {
			t.Fatalf("%s: expected error for empty input, got nil", label)
		}
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "code") || !strings.Contains(msg, "plan") {
			t.Fatalf("%s: expected error mentioning both code and plan, got %q", label, err.Error())
		}
	}

	// Host mode enabled.
	hostRunner := newErgonomicsRunner(t, nil)
	checkEmptyErr(t, "host-mode", hostRunner)

	// Sandbox / host mode false.
	sandboxRunner := newErgonomicsRunner(t, nil)
	sandboxRunner.SetHostMode(func() bool { return false })
	checkEmptyErr(t, "sandbox-mode", sandboxRunner)

	// Host mode unset (fail-closed): empty input still reports missing code/plan,
	// while non-empty code still fails closed on host mode.
	unsetRunner := codemode.New(
		t.TempDir(),
		func(context.Context, string, map[string]any) (any, error) { return map[string]any{"ok": true}, nil },
		nil,
		nil,
	)
	checkEmptyErr(t, "unset-host-mode", unsetRunner)

	if _, err := unsetRunner.Call(context.Background(), "codemode", map[string]any{
		"language": "python",
		"code":     `text("blocked")`,
	}); err == nil || !strings.Contains(err.Error(), `execution_mode = "host"`) {
		t.Fatalf("expected fail-closed host mode error when code is provided, got %v", err)
	}
}

func TestJSUnawaitedPromiseFailLoudAndPyVarsJSONSerializable(t *testing.T) {
	r := newErgonomicsRunner(t, nil)

	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		// 1. Unawaited Promise inside returned object must fail loudly.
		res, err := r.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"vars":     map[string]any{"k": "v"},
			"code":     `return { v: vars.get("k") };`,
		})
		if err != nil {
			t.Fatalf("js unawaited promise call failed: %v", err)
		}
		m := res.(map[string]any)
		stderrStr, _ := m["stderr"].(string)
		if m["ok"] != false || !strings.Contains(strings.ToLower(stderrStr), "await") {
			t.Fatalf("expected fail-loud error mentioning await for unawaited promise, got %+v", m)
		}

		// 2. Returning vars helper directly must fail loudly.
		res, err = r.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"vars":     map[string]any{"k": "v"},
			"code":     `return vars;`,
		})
		if err != nil {
			t.Fatalf("js return vars call failed: %v", err)
		}
		m = res.(map[string]any)
		stderrStr, _ = m["stderr"].(string)
		if m["ok"] != false || !strings.Contains(stderrStr, "vars.all()") {
			t.Fatalf("expected fail-loud error pointing to vars.all(), got %+v", m)
		}
	}

	if _, err := exec.LookPath("python3"); err == nil {
		res, err := r.Call(context.Background(), "codemode", map[string]any{
			"language": "python",
			"vars": map[string]any{
				"seeded": "yes",
				"nested": map[string]any{"key": "deep"},
			},
			"code": `
import json
vars.set("added", 123)
vars["bracket"] = "ok"
dumped = json.loads(json.dumps(vars))
text({
    "dumped": dumped,
    "nested": vars.get("nested.key"),
    "missing_default": vars.get("no.such.key", "fallback"),
    "direct_text": json.loads(json.dumps(dict(vars))),
})
text(vars)
`,
		})
		if err != nil {
			t.Fatalf("python vars json test failed: %v", err)
		}
		m := res.(map[string]any)
		if m["ok"] != true {
			t.Fatalf("expected python ok=true, got %+v", m)
		}
		out := m["output"].(string)
		if strings.Contains(out, "_Vars object") {
			t.Fatalf("vars serialized as object repr instead of JSON: %q", out)
		}
		for _, want := range []string{`"seeded": "yes"`, `"added": 123`, `"bracket": "ok"`, `"nested": "deep"`, `"missing_default": "fallback"`} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %s in python output, got:\n%s", want, out)
			}
		}
	}
}

func TestMaxOutputCharsHonorsSmallLimit(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	r := newErgonomicsRunner(t, nil)

	res, err := r.Call(context.Background(), "codemode", map[string]any{
		"language":         "python",
		"max_output_chars": 200,
		"code":             `text("x" * 1000)`,
	})
	if err != nil {
		t.Fatalf("small max_output_chars call failed: %v", err)
	}
	m := res.(map[string]any)
	out := m["output"].(string)
	if m["ok"] != true || m["truncated"] != true {
		t.Fatalf("expected ok=true truncated=true, got %+v", m)
	}
	if len(out) > 200 {
		t.Fatalf("expected len(output) <= 200, got %d (%q)", len(out), out)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("truncated output is not valid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, "\n...[truncated]") {
		t.Fatalf("expected truncation suffix, got %q", out)
	}
	spillPath, _ := m["spill_path"].(string)
	if spillPath == "" {
		t.Fatalf("expected spill_path for truncated output, got %+v", m)
	}
	defer os.Remove(spillPath)
	rawSpill, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("read spill file: %v", err)
	}
	var payload struct {
		Stdout string `json:"stdout"`
	}
	if err := json.Unmarshal(rawSpill, &payload); err != nil {
		t.Fatalf("unmarshal spill file: %v", err)
	}
	if len(payload.Stdout) != 1000 {
		t.Fatalf("expected full 1000-byte stdout in spill file, got %d", len(payload.Stdout))
	}

	// Very small limit (smaller than truncation suffix) still enforces len(output) <= maxOut with valid UTF-8.
	tinyRes, err := r.Call(context.Background(), "codemode", map[string]any{
		"language":         "python",
		"max_output_chars": 10,
		"code":             `text("😀" * 20)`,
	})
	if err != nil {
		t.Fatalf("tiny max_output_chars call failed: %v", err)
	}
	tinyMap := tinyRes.(map[string]any)
	tinyOut := tinyMap["output"].(string)
	if tinyMap["truncated"] != true || len(tinyOut) > 10 || !utf8.ValidString(tinyOut) {
		t.Fatalf("expected truncated valid UTF-8 <= 10 bytes, got len=%d valid=%v map=%+v", len(tinyOut), utf8.ValidString(tinyOut), tinyMap)
	}
	if sp, _ := tinyMap["spill_path"].(string); sp != "" {
		defer os.Remove(sp)
	}
}

func TestJSProjectObjectBlocksPrototypePollution(t *testing.T) {
	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err != nil {
		t.Skipf("no js runtime available: %v", err)
	}
	r := newErgonomicsRunner(t, nil)
	res, err := r.Call(context.Background(), "codemode", map[string]any{
		"language": "js",
		"code": `
const payload = JSON.parse('{"__proto__":{"polluted":"yes"},"constructor":{"prototype":{"polluted2":"yes"}},"prototype":{"x":1},"safe":{"nested":"ok"}}');
const projected = selectFields(payload, ["__proto__.polluted", "constructor.prototype.polluted2", "prototype.x", "safe.nested"]);
return {
  projected,
  protoNull: Object.getPrototypeOf(projected) === null,
  nestedProtoNull: Object.getPrototypeOf(projected.safe) === null,
  objectPolluted: ({}).polluted === "yes",
  objectPolluted2: ({}).polluted2 === "yes",
  hasProtoKey: Object.prototype.hasOwnProperty.call(projected, "__proto__"),
  hasConstructorKey: Object.prototype.hasOwnProperty.call(projected, "constructor"),
  hasPrototypeKey: Object.prototype.hasOwnProperty.call(projected, "prototype"),
};
`,
	})
	if err != nil {
		t.Fatalf("js prototype pollution test failed: %v", err)
	}
	m := res.(map[string]any)
	if m["ok"] != true {
		t.Fatalf("expected js ok=true, got %+v", m)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(m["output"].(string)), &parsed); err != nil {
		t.Fatalf("unmarshal js output: %v (raw=%q)", err, m["output"])
	}
	if parsed["protoNull"] != true || parsed["nestedProtoNull"] != true {
		t.Fatalf("expected null-prototype projected objects, got %+v", parsed)
	}
	if parsed["objectPolluted"] != false || parsed["objectPolluted2"] != false {
		t.Fatalf("Object.prototype was polluted: %+v", parsed)
	}
	if parsed["hasProtoKey"] != false || parsed["hasConstructorKey"] != false || parsed["hasPrototypeKey"] != false {
		t.Fatalf("forbidden keys leaked into projected object: %+v", parsed)
	}
	projected, _ := parsed["projected"].(map[string]any)
	safe, _ := projected["safe"].(map[string]any)
	if safe["nested"] != "ok" {
		t.Fatalf("expected safe.nested=ok, got %#v", projected)
	}
}

func TestPythonVarsGetDistinguishesStoredNoneFromMissing(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skipf("python3 not available: %v", err)
	}
	r := newErgonomicsRunner(t, nil)
	res, err := r.Call(context.Background(), "codemode", map[string]any{
		"language": "python",
		"vars": map[string]any{
			"seeded_none": nil,
		},
		"code": `
vars.set("stored_none", None)
vars.set("nested", {"empty": None, "val": 7})
text({
    "stored_none": vars.get("stored_none", "fallback"),
    "seeded_none": vars.get("seeded_none", "fallback"),
    "nested_none": vars.get("nested.empty", "fallback"),
    "nested_val": vars.get("nested.val", "fallback"),
    "missing": vars.get("does_not_exist", "fallback"),
    "missing_nested": vars.get("nested.missing", "fallback"),
    "missing_default_none": vars.get("does_not_exist"),
})
`,
	})
	if err != nil {
		t.Fatalf("python vars.get None test failed: %v", err)
	}
	m := res.(map[string]any)
	if m["ok"] != true {
		t.Fatalf("expected python ok=true, got %+v", m)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(m["output"].(string)), &parsed); err != nil {
		t.Fatalf("unmarshal python output: %v (raw=%q)", err, m["output"])
	}
	if parsed["stored_none"] != nil {
		t.Fatalf("expected stored_none=nil, got %#v", parsed["stored_none"])
	}
	if parsed["seeded_none"] != nil {
		t.Fatalf("expected seeded_none=nil, got %#v", parsed["seeded_none"])
	}
	if parsed["nested_none"] != nil {
		t.Fatalf("expected nested_none=nil, got %#v", parsed["nested_none"])
	}
	if parsed["nested_val"] != float64(7) {
		t.Fatalf("expected nested_val=7, got %#v", parsed["nested_val"])
	}
	if parsed["missing"] != "fallback" {
		t.Fatalf("expected missing='fallback', got %#v", parsed["missing"])
	}
	if parsed["missing_nested"] != "fallback" {
		t.Fatalf("expected missing_nested='fallback', got %#v", parsed["missing_nested"])
	}
	if parsed["missing_default_none"] != nil {
		t.Fatalf("expected missing_default_none=nil, got %#v", parsed["missing_default_none"])
	}
}
