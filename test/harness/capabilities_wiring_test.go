package harness_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestDeterministicOutputMiddlewareMaskingAndIndexing(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	// 1. ANSI escape codes and consecutive duplicate lines are masked deterministically.
	noisy := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": `printf '\033[31mERROR\033[0m line\nrepeat\nrepeat\nrepeat\nrepeat\n'`,
	})
	stdout, _ := noisy["stdout"].(string)
	if strings.Contains(stdout, "\x1b[") {
		t.Fatalf("expected ANSI escape codes to be stripped, got %q", stdout)
	}
	if !strings.Contains(stdout, "ERROR line") {
		t.Fatalf("expected meaningful output preserved, got %q", stdout)
	}

	// 2. Oversized command output is indexed locally in contextmode and returns a bounded excerpt + context_id.
	large := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": `i=1; while [ "$i" -le 280 ]; do echo "build-log-line-$i payload-alpha-beta-gamma-needle-$i"; i=$((i+1)); done`,
	})
	ctxID, _ := large["context_id"].(string)
	if ctxID == "" || large["context_indexed"] != true {
		t.Fatalf("expected oversized output to be indexed with context_id, got %+v", large)
	}
	excerpt, _ := large["stdout"].(string)
	if len(excerpt) > cfg.MaxOutputChars {
		t.Fatalf("expected bounded excerpt <= %d bytes, got %d", cfg.MaxOutputChars, len(excerpt))
	}
	if !strings.Contains(excerpt, "build-log-line-1 ") || !strings.Contains(excerpt, "needle-280") || !strings.Contains(excerpt, "... [truncated ") {
		t.Fatalf("expected head+tail excerpt preserving start and end, got %q", excerpt)
	}
	hint, _ := large["context_hint"].(string)
	if !strings.Contains(hint, `inspect(name="context_mode"`) {
		t.Fatalf("expected compact context_hint to reference inspect(name=\"context_mode\", ...), got %q", hint)
	}

	// 3. Query and read_range retrieve the full indexed output locally.
	qRes := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":    "query",
		"query":     "needle-275",
		"entry_ids": []any{ctxID},
	})
	if qRes["ok"] != true {
		t.Fatalf("context_mode query failed: %+v", qRes)
	}
	rRes := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":     "read_range",
		"entry_id":   ctxID,
		"start_line": 270,
		"end_line":   280,
	})
	rangeContent, _ := rRes["content"].(string)
	if !strings.Contains(rangeContent, "needle-275") {
		t.Fatalf("expected line range to contain needle-275, got %q", rangeContent)
	}
}

func TestOutputMiddlewareFullSpillRecoveryAndDeterministicContextIDs(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	// (a) >12 KB stdout is fully recoverable via context_mode with zero data loss past 12 KB.
	bigOut := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": `python3 -c 'for i in range(1, 501): print(f"stdout-row-{i:04d} payload-chunk-alpha-beta-gamma-marker-{i:04d}")'`,
	})
	ctxID, _ := bigOut["context_id"].(string)
	if ctxID == "" || bigOut["context_indexed"] != true {
		t.Fatalf("expected >12KB stdout to be indexed, got %+v", bigOut)
	}
	ctxBytes, _ := bigOut["context_bytes"].(float64)
	if ctxBytes <= 12000 {
		t.Fatalf("expected indexed context_bytes > 12000 (full output, not 12KB prefix), got %v (%+v)", bigOut["context_bytes"], bigOut)
	}
	if bigOut["truncated"] == true {
		t.Fatalf("expected truncated != true for output within spill cap, got %+v", bigOut)
	}
	if _, hasSpill := bigOut["spill_path"]; hasSpill && bigOut["spill_path"] != nil {
		t.Fatalf("expected temp spill_path to be cleaned up after indexing, got %+v", bigOut["spill_path"])
	}
	hint, _ := bigOut["context_hint"].(string)
	if !strings.Contains(hint, "Full output indexed locally") {
		t.Fatalf("expected full-output hint when not truncated, got %q", hint)
	}
	ctxIDs, ok := bigOut["context_ids"].(map[string]any)
	if !ok || ctxIDs["stdout"] != ctxID {
		t.Fatalf("expected context_ids[stdout]=%q, got %#v", ctxID, bigOut["context_ids"])
	}
	tailRead := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":     "read_range",
		"entry_id":   ctxID,
		"start_line": 495,
		"end_line":   500,
	})
	if content, _ := tailRead["content"].(string); !strings.Contains(content, "marker-0500") {
		t.Fatalf("expected line 500 past 12KB to be fully recoverable, got %q", content)
	}
	tailQuery := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":   "query",
		"query":    "marker-0500",
		"entry_id": ctxID,
	})
	if tailQuery["ok"] != true {
		t.Fatalf("context_mode query for tail marker failed: %+v", tailQuery)
	}

	// (b) When both stdout and stderr exceed threshold (and >12KB), BOTH handles are returned
	// deterministically in context_ids, context_id points to stdout, and both are readable.
	for iter := 0; iter < 5; iter++ {
		both := v020Call(t, app, "act", "shell_exec", map[string]any{
			"command": `python3 -c '
import sys
for i in range(1, 351):
    print(f"out-line-{i:04d} stdout-body-padding-alpha-beta-gamma-outneedle-{i:04d}")
    print(f"err-line-{i:04d} stderr-body-padding-delta-epsilon-zeta-errneedle-{i:04d}", file=sys.stderr)
'`,
		})
		ids, ok := both["context_ids"].(map[string]any)
		if !ok {
			t.Fatalf("iter %d: expected context_ids map, got %T (%#v)", iter, both["context_ids"], both["context_ids"])
		}
		outID, _ := ids["stdout"].(string)
		errID, _ := ids["stderr"].(string)
		if outID == "" || errID == "" || outID == errID {
			t.Fatalf("iter %d: expected distinct stdout and stderr handles in context_ids, got %#v", iter, ids)
		}
		if both["context_id"] != outID {
			t.Fatalf("iter %d: expected deterministic context_id=%q (stdout), got %v", iter, outID, both["context_id"])
		}
		if iter == 0 {
			outRange := v020Call(t, app, "inspect", "context_mode", map[string]any{
				"action":     "read_range",
				"entry_id":   outID,
				"start_line": 345,
				"end_line":   350,
			})
			if content, _ := outRange["content"].(string); !strings.Contains(content, "outneedle-0350") {
				t.Fatalf("expected stdout tail marker recoverable via context_ids[stdout], got %q", content)
			}
			errRange := v020Call(t, app, "inspect", "context_mode", map[string]any{
				"action":     "read_range",
				"entry_id":   errID,
				"start_line": 345,
				"end_line":   350,
			})
			if content, _ := errRange["content"].(string); !strings.Contains(content, "errneedle-0350") {
				t.Fatalf("expected stderr tail marker recoverable via context_ids[stderr], got %q", content)
			}
		}
	}

	// (c) Output exceeding the 4 MiB hard spill cap is genuinely truncated and MUST NOT claim
	// "Full output indexed locally".
	huge := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": `python3 -c 'import sys; sys.stdout.write("A" * 4700000)'`,
	})
	if huge["truncated"] != true {
		t.Fatalf("expected truncated=true for >4MiB output, got %+v", huge)
	}
	if huge["context_indexed"] != true {
		t.Fatalf("expected captured prefix to still be indexed, got %+v", huge)
	}
	hugeHint, _ := huge["context_hint"].(string)
	if strings.Contains(hugeHint, "Full output indexed locally") {
		t.Fatalf("truncated output must NOT claim 'Full output indexed locally', got %q", hugeHint)
	}
	if !strings.Contains(strings.ToLower(hugeHint), "truncated") {
		t.Fatalf("expected truncated hint to mention truncation, got %q", hugeHint)
	}
}

func TestContextModeAndArtifactsDispatch(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	// Context mode full lifecycle: index -> get -> list -> query -> read_range -> delete.
	idxRes := v020Call(t, app, "act", "context_mode", map[string]any{
		"action":   "index",
		"source":   "unit:logs",
		"content":  "line1 alpha\nline2 beta unique_token_xyz\nline3 gamma\n",
		"metadata": map[string]any{"env": "test"},
	})
	entry, _ := idxRes["entry"].(map[string]any)
	entryID, _ := entry["id"].(string)
	if entryID == "" {
		t.Fatalf("context_mode index missing entry.id: %+v", idxRes)
	}
	if got := v020Call(t, app, "inspect", "context_mode", map[string]any{"action": "get", "entry_id": entryID}); got["ok"] != true {
		t.Fatalf("context_mode get failed: %+v", got)
	}
	if list := v020Call(t, app, "inspect", "context_mode", map[string]any{"action": "list"}); list["ok"] != true {
		t.Fatalf("context_mode list failed: %+v", list)
	}
	if del := v020Call(t, app, "act", "context_mode", map[string]any{"action": "delete", "entry_id": entryID}); del["ok"] != true {
		t.Fatalf("context_mode delete failed: %+v", del)
	}

	// Artifact manage full lifecycle: put -> get -> read -> list -> delete.
	putRes := v020Call(t, app, "act", "artifact_manage", map[string]any{
		"action":     "put",
		"name":       "summary.md",
		"kind":       "report",
		"content":    "# Verification Report\nAll checks passed.\n",
		"labels":     map[string]any{"suite": "wiring"},
		"session_id": "sess-1",
	})
	art, _ := putRes["artifact"].(map[string]any)
	artID, _ := art["id"].(string)
	if artID == "" {
		t.Fatalf("artifact_manage put missing artifact.id: %+v", putRes)
	}
	if got := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "get", "artifact_id": artID}); got["ok"] != true {
		t.Fatalf("artifact_manage get failed: %+v", got)
	}
	readRes := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "read", "artifact_id": artID})
	if !strings.Contains(readRes["content"].(string), "All checks passed") {
		t.Fatalf("artifact_manage read unexpected content: %+v", readRes)
	}
	listRes := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "list", "kind": "report"})
	if listRes["ok"] != true {
		t.Fatalf("artifact_manage list failed: %+v", listRes)
	}
	// Binary artifact round-trip via content_base64.
	binPut := v020Call(t, app, "act", "artifact_manage", map[string]any{
		"action":         "put",
		"name":           "blob.bin",
		"kind":           "binary",
		"content_base64": base64.StdEncoding.EncodeToString([]byte{0xff, 0x00, 0xfe, 0x01}),
	})
	binID := binPut["artifact"].(map[string]any)["id"].(string)
	binRead := v020Call(t, app, "inspect", "artifact_manage", map[string]any{"action": "read", "artifact_id": binID})
	if binRead["encoding"] != "base64" || binRead["content_base64"] == "" {
		t.Fatalf("expected base64 encoding for binary artifact, got %+v", binRead)
	}
	if del := v020Call(t, app, "act", "artifact_manage", map[string]any{"action": "delete", "artifact_id": artID}); del["ok"] != true {
		t.Fatalf("artifact_manage delete failed: %+v", del)
	}
}

func TestSemanticNavAndBrowserCDPCatalog(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	root := app.Config().WorkspaceRoot

	// Seed a tiny Go module so semantic_nav can index symbols, references, dependencies, and affected files.
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/sample\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg", "mathutil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "mathutil", "add.go"), []byte("package mathutil\n\nfunc AddNumbers(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nimport \"example.com/sample/pkg/mathutil\"\n\nfunc RunCalc() int { return mathutil.AddNumbers(2, 3) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if res := v020Call(t, app, "act", "semantic_nav", map[string]any{"action": "refresh"}); res["ok"] != true {
		t.Fatalf("semantic_nav refresh failed: %+v", res)
	}
	syms := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "symbols", "query": "AddNumbers"})
	if syms["ok"] != true || syms["count"].(float64) < 1 {
		t.Fatalf("semantic_nav symbols expected match, got %+v", syms)
	}
	refs := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "references", "symbol": "AddNumbers"})
	if refs["ok"] != true || refs["count"].(float64) < 1 {
		t.Fatalf("semantic_nav references expected match, got %+v", refs)
	}
	deps := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "dependencies", "path": "main.go"})
	if deps["ok"] != true {
		t.Fatalf("semantic_nav dependencies failed: %+v", deps)
	}
	affected := v020Call(t, app, "inspect", "semantic_nav", map[string]any{"action": "affected_files", "changed_paths": []any{"pkg/mathutil/add.go"}})
	if affected["ok"] != true {
		t.Fatalf("semantic_nav affected_files failed: %+v", affected)
	}

	// Verify browser_cdp exposes all v0.3.0 intelligence actions.
	op, ok := app.Dispatch().CatalogOperation("browser_cdp")
	if !ok {
		t.Fatal("browser_cdp missing from catalog")
	}
	for _, action := range []string{"accessibility_snapshot", "capture_dom_snapshot", "dom_diff", "console_errors", "responsive_verify"} {
		if _, exists := op.Actions[action]; !exists {
			t.Fatalf("browser_cdp missing action %q", action)
		}
	}
}

func TestMachineRouteAdaptivePiCompatAndReceipts(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.AllowMachineRoute = true
	app := runtimeFixture(t, cfg)
	root := app.Config().WorkspaceRoot

	// 1. machine_route: register local -> list -> exec -> unregister.
	reg := v020Call(t, app, "act", "machine_route", map[string]any{
		"action":         "register",
		"machine_id":     "local-dev",
		"label":          "Local Workstation",
		"transport":      "local",
		"workspace_root": root,
		"tags":           []any{"linux", "dev"},
		"enabled":        true,
	})
	if reg["ok"] != true {
		t.Fatalf("machine_route register failed: %+v", reg)
	}
	mlist := v020Call(t, app, "inspect", "machine_route", map[string]any{"action": "list", "tag": "linux"})
	if mlist["ok"] != true || mlist["count"].(float64) != 1 {
		t.Fatalf("machine_route list failed: %+v", mlist)
	}
	mexec := v020Call(t, app, "act", "machine_route", map[string]any{
		"action":     "exec",
		"machine_id": "local-dev",
		"command":    "echo",
		"args":       []any{"routed-ok"},
	})
	if mexec["ok"] != true || !strings.Contains(mexec["stdout"].(string), "routed-ok") {
		t.Fatalf("machine_route exec failed: %+v", mexec)
	}
	if unreg := v020Call(t, app, "act", "machine_route", map[string]any{"action": "unregister", "machine_id": "local-dev"}); unreg["ok"] != true {
		t.Fatalf("machine_route unregister failed: %+v", unreg)
	}

	// 3. adaptive_plan: deterministic strategy selection.
	planRes := v020Call(t, app, "inspect", "adaptive_plan", map[string]any{
		"tool_name":          "shell_exec",
		"command":            "go test ./...",
		"estimated_ms":       45000,
		"background_allowed": true,
	})
	if planRes["ok"] != true {
		t.Fatalf("adaptive_plan failed: %+v", planRes)
	}
	dec := planRes["decision"].(map[string]any)
	if dec["strategy"] != "background" {
		t.Fatalf("expected background strategy for long command, got %+v", dec)
	}

	// 4. pi_compat: verify a local Pi package directory.
	pkgDir := filepath.Join(root, "sample-pi-pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"sample-pi-pkg","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	compatRes := v020Call(t, app, "inspect", "pi_compat", map[string]any{"path": "sample-pi-pkg"})
	if compatRes["ok"] != true {
		t.Fatalf("pi_compat failed: %+v", compatRes)
	}

	// 5. Execution receipts on file_write, file_edit, and shell_exec.
	writeRes := v020Call(t, app, "act", "file_write", map[string]any{
		"path":    "receipt_demo.txt",
		"content": "hello world\n",
	})
	if _, hasReceipt := writeRes["receipt"].(map[string]any); !hasReceipt {
		t.Fatalf("expected execution receipt on file_write, got %+v", writeRes)
	}
	editRes := v020Call(t, app, "act", "file_edit", map[string]any{
		"path":     "receipt_demo.txt",
		"old_text": "hello",
		"new_text": "native",
	})
	if _, hasReceipt := editRes["receipt"].(map[string]any); !hasReceipt {
		t.Fatalf("expected execution receipt on file_edit, got %+v", editRes)
	}
	shellRes := v020Call(t, app, "act", "shell_exec", map[string]any{
		"command": "echo receipt-ok",
	})
	if _, hasReceipt := shellRes["receipt"].(map[string]any); !hasReceipt {
		t.Fatalf("expected execution receipt on shell_exec, got %+v", shellRes)
	}

	// 6. Advanced Code Mode declarative plan + vars + select.
	cmRes, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "codemode",
		"args": map[string]any{
			"vars": map[string]any{"target_file": "receipt_demo.txt"},
			"plan": map[string]any{
				"steps": []any{
					map[string]any{
						"id":   "read",
						"tool": "file_read",
						"args": map[string]any{"path": "${vars.target_file}"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("codemode plan dispatch failed: %v", err)
	}
	if cmRes == nil {
		t.Fatal("expected non-nil codemode plan result")
	}
}

func TestCodeRunBackgroundAndSync(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	// 1. Default synchronous code_run still executes directly and strips background=false.
	var syncRes map[string]any
	text, failed := schemaCall(t, app, "code_run", map[string]any{
		"language":   "bash",
		"code":       "echo sync-ok",
		"background": false,
	}, &syncRes)
	if failed {
		t.Fatalf("sync code_run failed: %s", text)
	}
	if syncRes["ok"] != true || !strings.Contains(syncRes["stdout"].(string), "sync-ok") {
		t.Fatalf("unexpected sync code_run result: %+v", syncRes)
	}

	// 2. background=true launches a managed background job and returns job_id immediately.
	for _, tc := range []struct {
		name     string
		language string
		code     string
		want     string
	}{
		{name: "bash", language: "bash", code: "echo bg-bash-ok", want: "bg-bash-ok"},
		{name: "python", language: "python3", code: "print('bg-py-ok')", want: "bg-py-ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bgRes map[string]any
			text, failed := schemaCall(t, app, "code_run", map[string]any{
				"language":   tc.language,
				"code":       tc.code,
				"background": true,
			}, &bgRes)
			if failed {
				t.Fatalf("background code_run (%s) failed: %s", tc.name, text)
			}
			jobID, _ := bgRes["job_id"].(string)
			if bgRes["ok"] != true || bgRes["background"] != true || jobID == "" || bgRes["id"] != jobID {
				t.Fatalf("expected ok=true, background=true, matching id/job_id, got %+v", bgRes)
			}

			waitRes := v020Call(t, app, "act", "job_control", map[string]any{
				"action":   "wait",
				"job_id":   jobID,
				"wait_sec": 30,
			})
			if waitRes["status"] != "completed" {
				t.Fatalf("expected background code_run job to complete, got %+v", waitRes)
			}
			prog := v020Call(t, app, "inspect", "job_inspect", map[string]any{
				"mode":   "progress",
				"job_id": jobID,
			})
			tailLines, _ := prog["tail_lines"].([]any)
			joined := make([]string, 0, len(tailLines))
			for _, line := range tailLines {
				if s, ok := line.(string); ok {
					joined = append(joined, s)
				}
			}
			if !strings.Contains(strings.Join(joined, "\n"), tc.want) {
				t.Fatalf("expected tail_lines to contain %q, got %v (%+v)", tc.want, tailLines, prog)
			}
		})
	}

	// 3. Explicit timeout_sec > 45 without stdin auto-promotes to a background job.
	t.Run("auto_promote_timeout_gt_45", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(app.Config().WorkspaceRoot, "subproj"), 0o755); err != nil {
			t.Fatalf("mkdir subproj: %v", err)
		}
		v020Call(t, app, "act", "project_manage", map[string]any{
			"action":     "upsert",
			"project_id": "proj-auto",
			"name":       "Auto Promote Project",
			"root_path":  "subproj",
		})
		var res map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo auto-promoted-ok",
			"timeout_sec": 60,
			"project_id":  "proj-auto",
		}, &res)
		if failed {
			t.Fatalf("auto-promoted code_run failed: %s", text)
		}
		jobID, _ := res["job_id"].(string)
		if res["ok"] != true || res["background"] != true || res["auto_promoted"] != true || jobID == "" {
			t.Fatalf("expected auto-promoted background job, got %+v", res)
		}
		if reason, _ := res["auto_promoted_reason"].(string); reason == "" {
			t.Fatalf("expected non-empty auto_promoted_reason, got %+v", res)
		}
		if res["cwd"] != "subproj" {
			t.Fatalf("expected project_id=proj-auto to resolve cwd=subproj, got %+v", res)
		}
		waitRes := v020Call(t, app, "act", "job_control", map[string]any{
			"action":   "wait",
			"job_id":   jobID,
			"wait_sec": 30,
		})
		if waitRes["status"] != "completed" {
			t.Fatalf("expected auto-promoted job to complete, got %+v", waitRes)
		}
	})

	// 4. Boundary timeout_sec == 45 stays synchronous.
	t.Run("sync_at_timeout_45", func(t *testing.T) {
		var res map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo boundary-45-ok",
			"timeout_sec": 45,
		}, &res)
		if failed {
			t.Fatalf("sync code_run at 45s failed: %s", text)
		}
		if res["ok"] != true || res["background"] == true || res["auto_promoted"] == true {
			t.Fatalf("expected synchronous execution at timeout_sec=45, got %+v", res)
		}
	})

	// 5. Non-empty stdin prevents auto-promotion so stdin is never silently dropped.
	t.Run("stdin_stays_sync_above_45", func(t *testing.T) {
		var res map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "cat",
			"stdin":       "keep-stdin\n",
			"timeout_sec": 60,
		}, &res)
		if failed {
			t.Fatalf("sync code_run with stdin failed: %s", text)
		}
		if res["ok"] != true || res["background"] == true || !strings.Contains(res["stdout"].(string), "keep-stdin") {
			t.Fatalf("expected synchronous execution preserving stdin, got %+v", res)
		}
	})

	// 6. Explicit background=true does not set auto_promoted.
	t.Run("explicit_bg_not_auto_promoted", func(t *testing.T) {
		var res map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo explicit-bg",
			"background":  true,
			"timeout_sec": 60,
		}, &res)
		if failed {
			t.Fatalf("explicit background code_run failed: %s", text)
		}
		if res["background"] != true || res["auto_promoted"] == true {
			t.Fatalf("expected background=true without auto_promoted, got %+v", res)
		}
		v020Call(t, app, "act", "job_control", map[string]any{
			"action":   "wait",
			"job_id":   res["job_id"],
			"wait_sec": 30,
		})
	})

	// 7. Explicit background=false overrides auto-promotion even when timeout_sec > 45.
	t.Run("explicit_bg_false_stays_sync", func(t *testing.T) {
		var res map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo explicit-sync-ok",
			"background":  false,
			"timeout_sec": 60,
		}, &res)
		if failed {
			t.Fatalf("explicit background=false code_run failed: %s", text)
		}
		if res["ok"] != true || res["background"] == true || res["auto_promoted"] == true {
			t.Fatalf("expected synchronous execution when background=false is explicit, got %+v", res)
		}
		if !strings.Contains(res["stdout"].(string), "explicit-sync-ok") {
			t.Fatalf("expected stdout to contain explicit-sync-ok, got %+v", res)
		}
	})

	// 8. json.Number timeout_sec > 45 triggers auto-promotion.
	t.Run("json_number_auto_promotes", func(t *testing.T) {
		var res map[string]any
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo json-number-ok",
			"timeout_sec": json.Number("60"),
		}, &res)
		if failed {
			t.Fatalf("json.Number code_run failed: %s", text)
		}
		jobID, _ := res["job_id"].(string)
		if res["ok"] != true || res["background"] != true || res["auto_promoted"] != true || jobID == "" {
			t.Fatalf("expected auto-promoted background job for json.Number timeout, got %+v", res)
		}
		v020Call(t, app, "act", "job_control", map[string]any{
			"action":   "wait",
			"job_id":   jobID,
			"wait_sec": 30,
		})
	})

	// 9. Out-of-bounds integer timeout_sec still auto-promotes and hits job_start max timeout validation.
	t.Run("excessive_timeout_rejected_on_auto_promote", func(t *testing.T) {
		text, failed := schemaCall(t, app, "code_run", map[string]any{
			"language":    "bash",
			"code":        "echo excessive-timeout",
			"timeout_sec": 999999,
		}, nil)
		if !failed {
			t.Fatalf("expected excessive timeout_sec to fail validation after auto-promotion, got %s", text)
		}
		if !strings.Contains(text, "timeout_sec") {
			t.Fatalf("expected timeout_sec error, got %q", text)
		}
	})
}
