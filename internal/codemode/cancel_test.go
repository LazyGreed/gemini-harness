package codemode

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func waitForCodemodePath(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(name); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("codemode script never created %s", name)
}

func TestCodemodeCancelKillsChildProcesses(t *testing.T) {
	tests := []struct {
		language string
		tool     string
		code     string
	}{
		{
			language: "python",
			tool:     "python3",
			code: `import subprocess, time
subprocess.Popen(["sh", "-c", "sleep 2; touch orphaned"])
open("started", "w").close()
time.sleep(10)
`,
		},
		{
			language: "js",
			tool:     "node",
			code: `const { spawn } = require("child_process");
const fs = require("fs");
spawn("sh", ["-c", "sleep 2; touch orphaned"], { stdio: "ignore" });
fs.writeFileSync("started", "");
await new Promise((resolve) => setTimeout(resolve, 10000));
`,
		},
	}
	for _, test := range tests {
		t.Run(test.language, func(t *testing.T) {
			if test.language == "js" {
				if _, err := resolveJSRuntime(exec.LookPath); err != nil {
					t.Skipf("js runtime unavailable: %v", err)
				}
			} else if _, err := exec.LookPath(test.tool); err != nil {
				t.Skipf("%s unavailable: %v", test.tool, err)
			}
			root := t.TempDir()
			runner := New(root,
				func(context.Context, string, map[string]any) (any, error) { return map[string]any{"ok": true}, nil },
				func() []ToolSpec { return nil },
				func(name string) (any, error) { return map[string]any{"name": name}, nil },
			)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := runner.Call(ctx, "codemode", map[string]any{
					"language":    test.language,
					"code":        test.code,
					"timeout_sec": 30,
				})
				done <- err
			}()
			waitForCodemodePath(t, filepath.Join(root, "started"))
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("codemode did not return after cancellation")
			}
			time.Sleep(2200 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(root, "orphaned")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("codemode child survived cancellation: %v", err)
			}
		})
	}
}
