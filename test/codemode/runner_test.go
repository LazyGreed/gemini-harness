package codemode_test

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
)

func TestCodemodeJSAndPythonOrchestration(t *testing.T) {
	root := t.TempDir()
	runner := codemode.New(
		root,
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "echo" {
				return map[string]any{"echoed": args["msg"]}, nil
			}
			return map[string]any{"tool": name}, nil
		},
		func() []codemode.ToolSpec {
			return []codemode.ToolSpec{
				{Name: "echo", Description: "Echo a message", ReadOnly: true},
				{Name: "file_read", Description: "Read a file", ReadOnly: true},
			}
		},
		func(name string) (any, error) {
			return map[string]any{"name": name, "args": []string{"msg"}}, nil
		},
	)

	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"code": `
				const found = await searchTools("echo");
				const r1 = await tools.echo({ msg: "hello-js" });
				const d = await describeTool("echo");
				return { count: found.length, echoed: r1.echoed, descName: d.name };
			`,
		})
		if err != nil {
			t.Fatal(err)
		}
		m := res.(map[string]any)
		if m["ok"] != true || m["tool_calls"] != 1 || !strings.Contains(m["output"].(string), "hello-js") {
			t.Fatalf("unexpected js codemode result: %v", m)
		}
	}

	if _, err := exec.LookPath("python3"); err == nil {
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "python",
			"code": `
found = search_tools("echo")
r1 = tools.echo(msg="hello-py")
text(f"{len(found)}:{r1['echoed']}")
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		m := res.(map[string]any)
		if m["ok"] != true || m["tool_calls"] != 1 || strings.TrimSpace(m["output"].(string)) != "1:hello-py" {
			t.Fatalf("unexpected python codemode result: %v", m)
		}

		// Enforce max_tool_calls limit.
		capRes, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language":       "python",
			"max_tool_calls": 1,
			"code":           `tools.echo(msg="1"); tools.echo(msg="2")`,
		})
		if err != nil {
			t.Fatal(err)
		}
		if capRes.(map[string]any)["ok"] != false || !strings.Contains(capRes.(map[string]any)["stderr"].(string), "max_tool_calls") {
			t.Fatalf("expected max_tool_calls failure, got: %v", capRes)
		}
	}
}

func TestCodemodeHostModeAndStdinAndPyHelpers(t *testing.T) {
	root := t.TempDir()
	var swarmMu sync.Mutex
	var swarmCalls []map[string]any
	runner := codemode.New(
		root,
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "swarm_manage" {
				swarmMu.Lock()
				swarmCalls = append(swarmCalls, args)
				swarmMu.Unlock()
				switch args["action"] {
				case "spawn":
					return map[string]any{"ok": true, "output": "out:" + args["prompt"].(string)}, nil
				case "swarm":
					return map[string]any{"ok": true, "group_id": args["group_id"], "count": len(args["agents"].([]any))}, nil
				}
			}
			return map[string]any{"ok": true}, nil
		},
		func() []codemode.ToolSpec { return []codemode.ToolSpec{{Name: "swarm_manage", Description: "Swarm"}} },
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)

	// Host mode gate: refused when hostMode returns false.
	runner.SetHostMode(func() bool { return false })
	if _, err := runner.Call(context.Background(), "codemode", map[string]any{
		"language": "python",
		"code":     `text("nope")`,
	}); err == nil || !strings.Contains(err.Error(), `execution_mode = "host"`) {
		t.Fatalf("expected host mode refusal, got: %v", err)
	}
	runner.SetHostMode(func() bool { return true })

	// Large code payload (>140 KiB) passed via stdin (would fail with E2BIG via env).
	bigComment := strings.Repeat("# padding-line-for-stdin-test\n", 5000)
	if _, err := exec.LookPath("python3"); err == nil {
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "python",
			"code":     bigComment + "\ntext('big-py-ok')\n",
		})
		if err != nil {
			t.Fatal(err)
		}
		if m := res.(map[string]any); m["ok"] != true || strings.TrimSpace(m["output"].(string)) != "big-py-ok" {
			t.Fatalf("unexpected large py result: %v", m)
		}

		// Python agent / parallel / pipeline helpers.
		res, err = runner.Call(context.Background(), "codemode", map[string]any{
			"language": "python",
			"code": `
a = agent({"role": "felix", "prompt": "step0"})
p = parallel([lambda: agent({"role": "vera", "prompt": "p1"}), lambda: agent({"role": "nora", "prompt": "p2"})])
pipe = pipeline([
    {"role": "felix", "prompt": "first"},
    {"role": "vera", "prompt": "second"},
])
text({"a": a["output"], "p": len(p), "pipe_len": len(pipe), "pipe2": pipe[1]["output"]})
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		m := res.(map[string]any)
		out := m["output"].(string)
		if m["ok"] != true || !strings.Contains(out, "out:step0") || !strings.Contains(out, "Previous step output:") {
			t.Fatalf("unexpected py helper result: %v", m)
		}
	}

	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err == nil {
		jsComment := strings.Repeat("// padding-line-for-stdin-test\n", 5000)
		res, err := runner.Call(context.Background(), "codemode", map[string]any{
			"language": "js",
			"code":     jsComment + "\ntext('big-js-ok');\n",
		})
		if err != nil {
			t.Fatal(err)
		}
		if m := res.(map[string]any); m["ok"] != true || strings.TrimSpace(m["output"].(string)) != "big-js-ok" {
			t.Fatalf("unexpected large js result: %v", m)
		}
	}
}

func TestResolveJSRuntimePreferenceAndFallback(t *testing.T) {
	// Prefers bun when both bun and node are installed.
	rt, err := codemode.ResolveJSRuntime(func(name string) (string, error) {
		if name == "bun" || name == "node" {
			return "/usr/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	})
	if err != nil || rt != "bun" {
		t.Fatalf("expected bun when both installed, got rt=%q err=%v", rt, err)
	}

	// Falls back to node when bun is absent.
	rt, err = codemode.ResolveJSRuntime(func(name string) (string, error) {
		if name == "node" {
			return "/usr/bin/node", nil
		}
		return "", exec.ErrNotFound
	})
	if err != nil || rt != "node" {
		t.Fatalf("expected node fallback when bun absent, got rt=%q err=%v", rt, err)
	}

	// Errors cleanly when neither is installed.
	if _, err := codemode.ResolveJSRuntime(func(string) (string, error) { return "", exec.ErrNotFound }); err == nil {
		t.Fatal("expected error when neither bun nor node is installed")
	}
}

func TestCodemodeJSHelpers(t *testing.T) {
	if _, err := codemode.ResolveJSRuntime(exec.LookPath); err != nil {
		t.Skipf("no JS runtime available: %v", err)
	}
	root := t.TempDir()
	runner := codemode.New(
		root,
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "swarm_manage" {
				switch args["action"] {
				case "spawn":
					return map[string]any{"ok": true, "output": "out:" + args["prompt"].(string)}, nil
				case "swarm":
					return map[string]any{"ok": true, "group_id": args["group_id"], "count": len(args["agents"].([]any))}, nil
				}
			}
			return map[string]any{"ok": true}, nil
		},
		func() []codemode.ToolSpec { return []codemode.ToolSpec{{Name: "swarm_manage", Description: "Swarm"}} },
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)

	res, err := runner.Call(context.Background(), "codemode", map[string]any{
		"language": "js",
		"code": `
const a = await agent({ role: "felix", prompt: "step0" });
const p = await parallel([{ role: "vera", prompt: "p1" }, { role: "nora", prompt: "p2" }], "grp_js");
const pipe = await pipeline([
  { role: "felix", prompt: "first" },
  { role: "vera", prompt: "second" },
]);
text({ a: a.output, p: p.length, pipe_len: pipe.length, pipe2: pipe[1].output, all: ALL_TOOLS.length });
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	out := m["output"].(string)
	if m["ok"] != true || !strings.Contains(out, "out:step0") || !strings.Contains(out, "Previous step output:") || !strings.Contains(out, `"p": 2`) {
		t.Fatalf("unexpected js helper result: %v", m)
	}
}

func TestCodemodeUTF8SafeTruncation(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	root := t.TempDir()
	runner := codemode.New(
		root,
		func(context.Context, string, map[string]any) (any, error) { return nil, nil },
		func() []codemode.ToolSpec { return nil },
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)

	res, err := runner.Call(context.Background(), "codemode", map[string]any{
		"language":         "python",
		"max_output_chars": 512,
		"code":             `text("a" + "😀" * 200)`,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	out := m["output"].(string)
	if m["truncated"] != true {
		t.Fatalf("expected truncated=true, got %+v", m)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("truncated output is not valid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, "\n...[truncated]") {
		t.Fatalf("expected truncation marker, got %q", out)
	}
}
