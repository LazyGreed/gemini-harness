//go:build linux

package jobs_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func hostMockBuilder(root string) jobs.Builder {
	return func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		if args["detached"] != true {
			return nil, errors.New("builder did not receive detached mode")
		}
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args["command"].(string))
		cwd := args["cwd"].(string)
		if filepath.IsAbs(cwd) {
			cmd.Dir = cwd
		} else {
			cmd.Dir = filepath.Join(root, cwd)
		}
		return cmd, nil
	}
}

func TestHostModeOutsideWorkspaceCWD(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideCanon, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(root, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(outside, "notadir.txt")
	if err := os.WriteFile(regularFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := manager(t, root, hostMockBuilder(root), jobs.Options{})

	// Absolute outside-workspace directory succeeds in host mode.
	started := call(t, m, "job_start", map[string]any{
		"command": "pwd",
		"cwd":     outside,
	})
	if started["cwd"] != outsideCanon {
		t.Fatalf("expected canonical outside cwd %q, got %+v", outsideCanon, started["cwd"])
	}
	done := call(t, m, "job_control", map[string]any{"job_id": started["id"], "action": "wait", "wait_sec": 4})
	if done["status"] != string(jobs.StatusCompleted) || exitCode(t, done) != 0 {
		t.Fatalf("outside-workspace job did not complete cleanly: %+v", done)
	}
	inspected := call(t, m, "job_inspect", map[string]any{"job_id": started["id"]})
	if inspected["tail"] != outsideCanon {
		t.Fatalf("expected pwd output %q, got %q", outsideCanon, inspected["tail"])
	}

	// Relative traversal to a valid sibling outside-workspace directory succeeds in host mode.
	relOutside, err := filepath.Rel(root, outside)
	if err != nil {
		t.Fatal(err)
	}
	relStarted := call(t, m, "job_start", map[string]any{
		"command": "pwd",
		"cwd":     relOutside,
	})
	if relStarted["cwd"] != outsideCanon {
		t.Fatalf("expected canonical outside cwd %q for relative traversal, got %+v", outsideCanon, relStarted["cwd"])
	}
	waitFor(t, m, relStarted["id"].(string), jobs.StatusCompleted)

	// Workspace-internal directories (both relative and absolute) normalize to relative paths.
	for _, inWS := range []string{"sub", subDir} {
		wsJob := call(t, m, "job_start", map[string]any{
			"command": "pwd",
			"cwd":     inWS,
		})
		if wsJob["cwd"] != "sub" {
			t.Fatalf("expected workspace-relative cwd \"sub\" for %q, got %+v", inWS, wsJob["cwd"])
		}
		waitFor(t, m, wsJob["id"].(string), jobs.StatusCompleted)
	}

	// Protected .harness paths and invalid targets MUST be rejected.
	harnessLink := filepath.Join(root, "harness-link")
	if err := os.Symlink(filepath.Join(root, ".harness"), harnessLink); err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []string{
		".harness",
		".harness/jobs",
		filepath.Join(root, ".harness"),
		filepath.Join("..", filepath.Base(root), ".harness"),
		"harness-link",
		filepath.Join(outside, "does-not-exist"),
		regularFile,
	} {
		if _, err := m.Call(context.Background(), "job_start", map[string]any{
			"command": "true",
			"cwd":     blocked,
		}); err == nil {
			t.Fatalf("expected invalid/protected cwd %q to be rejected", blocked)
		}
	}

	// Confined mode (host mode disabled) rejects outside-workspace cwd.
	m.SetHostMode(func() bool { return false })
	if _, err := m.Call(context.Background(), "job_start", map[string]any{
		"command": "true",
		"cwd":     outside,
	}); err == nil {
		t.Fatal("expected outside-workspace cwd to be rejected when host mode is disabled")
	}
}
