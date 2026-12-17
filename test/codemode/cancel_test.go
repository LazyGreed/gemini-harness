package codemode_test

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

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
subprocess.Popen(["sh", "-c", "echo $$ > child.pid.tmp && mv child.pid.tmp child.pid && exec sleep 30"])
time.sleep(10)
`,
		},
		{
			language: "js",
			tool:     "node",
			code: `const { spawn } = require("child_process");
spawn("sh", ["-c", "echo $$ > child.pid.tmp && mv child.pid.tmp child.pid && exec sleep 30"], { stdio: "ignore" });
await new Promise((resolve) => setTimeout(resolve, 10000));
`,
		},
	}
	for _, test := range tests {
		t.Run(test.language, func(t *testing.T) {
			if test.language == "js" {
				if _, err := codemode.ResolveJSRuntime(exec.LookPath); err != nil {
					t.Skipf("js runtime unavailable: %v", err)
				}
			} else if _, err := exec.LookPath(test.tool); err != nil {
				t.Skipf("%s unavailable: %v", test.tool, err)
			}
			root := t.TempDir()
			runner := codemode.New(root,
				func(context.Context, string, map[string]any) (any, error) { return map[string]any{"ok": true}, nil },
				func() []codemode.ToolSpec { return nil },
				func(name string) (any, error) { return map[string]any{"name": name}, nil },
			)
			runner.SetHostMode(func() bool { return true })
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

			pidPath := filepath.Join(root, "child.pid")
			testutil.WaitForFile(t, pidPath, 5*time.Second)
			pid, err := strconv.Atoi(strings.TrimSpace(testutil.ReadFile(t, pidPath)))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid child pid: %v (%d)", err, pid)
			}

			cancel()
			if err := testutil.WaitForChan(t, done, 5*time.Second, "codemode return after cancel"); err != nil {
				t.Fatal(err)
			}

			testutil.WaitUntil(t, 2*time.Second, "child process exit", func() bool {
				return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			})
		})
	}
}
