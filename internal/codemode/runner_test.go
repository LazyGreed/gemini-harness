package codemode

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestCodemodeJSAndPythonOrchestration(t *testing.T) {
	root := t.TempDir()
	runner := New(
		root,
		func(_ context.Context, name string, args map[string]any) (any, error) {
			if name == "echo" {
				return map[string]any{"echoed": args["msg"]}, nil
			}
			return map[string]any{"tool": name}, nil
		},
		func() []ToolSpec {
			return []ToolSpec{
				{Name: "echo", Description: "Echo a message", ReadOnly: true},
				{Name: "file_read", Description: "Read a file", ReadOnly: true},
			}
		},
		func(name string) (any, error) {
			return map[string]any{"name": name, "args": []string{"msg"}}, nil
		},
	)

	if _, err := exec.LookPath("node"); err == nil {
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
