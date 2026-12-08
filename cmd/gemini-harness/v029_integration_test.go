package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestV029MultiProjectIdempotencyAndCompactReceipts(t *testing.T) {
	cfg := defaultConfig()
	cfg.ExecutionMode = "host"
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	// 1. Six advertised MCP entrypoints in compact mode.
	if got := len(app.dispatch.published); got != 6 {
		t.Fatalf("expected exactly 6 advertised MCP entrypoints, got %d", got)
	}

	// 2. Register 5 independent projects and exercise them concurrently via explicit project_id.
	const numProjects = 5
	for i := 1; i <= numProjects; i++ {
		pid := fmt.Sprintf("proj-%d", i)
		pdir := filepath.Join("projects", pid)
		if err := os.MkdirAll(filepath.Join(app.currentConfig().WorkspaceRoot, pdir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", pdir, err)
		}
		if _, err := app.dispatch.call(ctx, "act", map[string]any{
			"name": "project_manage",
			"args": map[string]any{
				"action":     "upsert",
				"project_id": pid,
				"name":       pid,
				"root_path":  pdir,
			},
		}); err != nil {
			t.Fatalf("upsert %s: %v", pid, err)
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, numProjects*2)
	for i := 1; i <= numProjects; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			pid := fmt.Sprintf("proj-%d", i)
			content := fmt.Sprintf("def fn_%d():\n    return %d\n", i, i)
			if _, err := app.dispatch.call(ctx, "act", map[string]any{
				"name": "file_write",
				"args": map[string]any{
					"project_id": pid,
					"path":       "mod.py",
					"content":    content,
				},
			}); err != nil {
				errCh <- fmt.Errorf("%s write: %w", pid, err)
				return
			}
			rm, err := app.dispatch.call(ctx, "inspect", map[string]any{
				"name": "repo_map",
				"args": map[string]any{
					"project_id": pid,
					"path":       ".",
				},
			})
			if err != nil {
				errCh <- fmt.Errorf("%s repo_map: %w", pid, err)
				return
			}
			raw, _ := json.Marshal(rm)
			want := fmt.Sprintf("def fn_%d()", i)
			if !strings.Contains(string(raw), want) {
				errCh <- fmt.Errorf("%s repo_map missing %q: %s", pid, want, string(raw))
				return
			}
			// Ensure no cross-project leakage from another project.
			other := fmt.Sprintf("def fn_%d()", (i%numProjects)+1)
			if strings.Contains(string(raw), other) {
				errCh <- fmt.Errorf("%s repo_map leaked %q: %s", pid, other, string(raw))
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Unknown project_id must fail explicitly (no global active project).
	if _, err := app.dispatch.call(ctx, "inspect", map[string]any{
		"name": "file_read",
		"args": map[string]any{"project_id": "does-not-exist", "path": "mod.py"},
	}); err == nil {
		t.Fatal("expected error for unknown project_id")
	}

	// 3. Idempotency key on act replays without re-executing mutation.
	r1, err := app.dispatch.call(ctx, "act", map[string]any{
		"name":            "file_write",
		"idempotency_key": "write-once-1",
		"args": map[string]any{
			"project_id": "proj-1",
			"path":       "idemp.txt",
			"content":    "v1",
		},
	})
	if err != nil {
		t.Fatalf("idempotent write 1: %v", err)
	}
	if m, ok := r1.(map[string]any); ok && m["replayed"] == true {
		t.Fatalf("first call must not be marked replayed: %v", r1)
	}
	// Overwrite directly on disk; replayed idempotent call must NOT overwrite disk back to v1!
	idempPath := filepath.Join(app.currentConfig().WorkspaceRoot, "projects", "proj-1", "idemp.txt")
	if err := os.WriteFile(idempPath, []byte("v2-sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2, err := app.dispatch.call(ctx, "act", map[string]any{
		"name":            "file_write",
		"idempotency_key": "write-once-1",
		"args": map[string]any{
			"project_id": "proj-1",
			"path":       "idemp.txt",
			"content":    "v1",
		},
	})
	if err != nil {
		t.Fatalf("idempotent write 2: %v", err)
	}
	if m, ok := r2.(map[string]any); !ok || m["replayed"] != true {
		t.Fatalf("expected replayed=true on second call, got %v", r2)
	}
	diskBytes, _ := os.ReadFile(idempPath)
	if string(diskBytes) != "v2-sentinel" {
		t.Fatalf("idempotent replay re-executed write! disk=%q", string(diskBytes))
	}

	// 4. Context efficiency: lean workspace_bootstrap vs full=true, and compact shell_exec receipt.
	leanBoot, err := app.dispatch.call(ctx, "inspect", map[string]any{
		"name": "workspace_bootstrap",
		"args": map[string]any{},
	})
	if err != nil {
		t.Fatalf("lean workspace_bootstrap: %v", err)
	}
	fullBoot, err := app.dispatch.call(ctx, "inspect", map[string]any{
		"name": "workspace_bootstrap",
		"args": map[string]any{"full": true},
	})
	if err != nil {
		t.Fatalf("full workspace_bootstrap: %v", err)
	}
	leanBytes, _ := json.Marshal(leanBoot)
	fullBytes, _ := json.Marshal(fullBoot)
	if len(leanBytes) >= len(fullBytes) {
		t.Fatalf("expected lean workspace_bootstrap (%d bytes) < full (%d bytes)", len(leanBytes), len(fullBytes))
	}

	shRes, err := app.dispatch.call(ctx, "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo hi"},
	})
	if err != nil {
		t.Fatalf("shell_exec: %v", err)
	}
	if sm, ok := shRes.(map[string]any); ok {
		for _, noisy := range []string{"spill_path", "canceled", "timed_out", "truncated", "used_systemd_scope", "stderr"} {
			if _, exists := sm[noisy]; exists {
				t.Fatalf("compact shell_exec receipt leaked noisy default key %q: %v", noisy, sm)
			}
		}
	}
	t.Logf("bootstrap lean=%d bytes vs full=%d bytes (%.1f%% smaller)", len(leanBytes), len(fullBytes), float64(len(fullBytes)-len(leanBytes))/float64(len(fullBytes))*100)
}
