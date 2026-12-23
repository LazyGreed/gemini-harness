package harness_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Alice Tester",
		"GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=Alice Tester",
		"GIT_COMMITTER_EMAIL=alice@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func spillFilesSnapshot(t *testing.T) map[string]bool {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "gemini-harness-spill-*"))
	if err != nil {
		t.Fatalf("glob spill files: %v", err)
	}
	set := make(map[string]bool, len(matches))
	for _, m := range matches {
		set[m] = true
	}
	return set
}

func assertNoNewSpillFiles(t *testing.T, before map[string]bool) {
	t.Helper()
	after := spillFilesSnapshot(t)
	for path := range after {
		if !before[path] {
			t.Errorf("leaked spill file: %s", path)
		}
	}
}

func TestTestRunSpillHydrationNoLeakAndForwarding(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	ws := app.Config().WorkspaceRoot
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/spilltest\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(ws, "subpkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	testSrc := `package subpkg_test

import (
	"fmt"
	"strings"
	"testing"
)

func TestVerbosePass(t *testing.T) {
	if !testing.Verbose() {
		t.Fatal("expected verbose flag forwarded")
	}
	t.Log("VERBOSE_MARKER_PRESENT")
}

func TestLargeOutputFailure(t *testing.T) {
	for i := 0; i < 300; i++ {
		fmt.Printf("padding-line-%03d %s\n", i, strings.Repeat("x", 60))
	}
	t.Fatal("PAST_TWELVE_KB_FAILURE_MARKER")
}
`
	if err := os.WriteFile(filepath.Join(subDir, "sub_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	beforeSpills := spillFilesSnapshot(t)
	res, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "test_run",
		"args": map[string]any{
			"runner":  "go",
			"package": "./subpkg",
			"verbose": true,
		},
	})
	if err != nil {
		t.Fatalf("test_run dispatch: %v", err)
	}
	assertNoNewSpillFiles(t, beforeSpills)

	m := toJSONMap(t, res)
	if m["ok"] != false {
		t.Fatalf("expected failing test_run ok=false, got: %+v", m)
	}
	if int(m["passed"].(float64)) < 1 || int(m["failed"].(float64)) < 1 {
		t.Fatalf("expected passed>=1 and failed>=1 from full hydrated output, got passed=%v failed=%v", m["passed"], m["failed"])
	}
	raw, _ := json.Marshal(m)
	if !strings.Contains(string(raw), "PAST_TWELVE_KB_FAILURE_MARKER") && !strings.Contains(string(raw), "TestLargeOutputFailure") {
		t.Fatalf("expected failure past 12KB boundary captured in test_run result, got: %s", raw)
	}
}

func TestOutputMiddlewareTailMaskingCodemodeSpillAndContextMetadata(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.EnableSecretMasking = true
	cfg.TrustedProxy = true
	cfg.UnixSocket = "/tmp/test-trusted-mcp.sock"
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	// 1. tail and tail_lines secret masking on job_inspect.
	fakeSecret := "ghp_1234567890abcdefghijklmnopqrstuvwx"
	startMap, errText, isErr := callAsPrincipal(t, app, "test-user", "act", "job_start", map[string]any{
		"command": "printf 'line1\\ntoken=" + fakeSecret + "\\nline3\\n'",
	})
	if isErr {
		t.Fatalf("job_start: %s", errText)
	}
	jobID, _ := startMap["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id, got %+v", startMap)
	}
	if _, errText, isErr := callAsPrincipal(t, app, "test-user", "inspect", "job_control", map[string]any{
		"action": "wait", "job_id": jobID, "wait_sec": 10,
	}); isErr {
		t.Fatalf("job_control wait: %s", errText)
	}
	inspMap, errText, isErr := callAsPrincipal(t, app, "test-user", "inspect", "job_inspect", map[string]any{
		"job_id": jobID, "tail_lines": 20,
	})
	if isErr {
		t.Fatalf("job_inspect: %s", errText)
	}
	inspJSON, _ := json.Marshal(inspMap)
	if strings.Contains(string(inspJSON), fakeSecret) {
		t.Fatalf("expected secret masked in tail and tail_lines, got: %s", inspJSON)
	}
	if !strings.Contains(inspMap["tail"].(string), "{{") {
		t.Fatalf("expected masked token placeholder in tail, got: %q", inspMap["tail"])
	}

	// 2. codemode >16 KB output spill hydration + cleanup + context_mode metadata.
	beforeSpills := spillFilesSnapshot(t)
	cmRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "codemode",
		"args": map[string]any{
			"language": "python",
			"code":     "print('FIRST_LINE_PREVIEW_TOKEN')\nfor i in range(400):\n    print(f'row-{i:03d}-' + 'a'*50)\nprint('CODEMODE_END_MARKER_XYZ')\n",
		},
	})
	if err != nil {
		t.Fatalf("codemode: %v", err)
	}
	assertNoNewSpillFiles(t, beforeSpills)

	cmMap := toJSONMap(t, cmRes)
	if cmMap["context_indexed"] != true {
		t.Fatalf("expected codemode large output to be context_indexed, got: %+v", cmMap)
	}
	ctxID, _ := cmMap["context_id"].(string)
	if ctxID == "" {
		t.Fatalf("expected context_id, got: %+v", cmMap)
	}
	ctxBytes, _ := cmMap["context_bytes"].(float64)
	if ctxBytes <= 16384 {
		t.Fatalf("expected hydrated spill context_bytes > 16384, got: %v", ctxBytes)
	}
	readRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "context_mode",
		"args": map[string]any{
			"action":     "read_range",
			"entry_id":   ctxID,
			"start_line": 395,
			"end_line":   410,
		},
	})
	if err != nil {
		t.Fatalf("context_mode read_range: %v", err)
	}
	if !strings.Contains(toJSONMap(t, readRes)["content"].(string), "CODEMODE_END_MARKER_XYZ") {
		t.Fatalf("expected end marker past 16KB in hydrated context_mode entry, got: %+v", readRes)
	}

	// 3. shell_exec indexed entry carries sanitized command & preview metadata in context_mode list.
	shRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{
			"command": "printf 'SHELL_PREVIEW_HEAD\\n'; head -c 14000 /dev/zero | tr '\\0' 'z'",
		},
	})
	if err != nil {
		t.Fatalf("shell_exec: %v", err)
	}
	shCtxID, _ := toJSONMap(t, shRes)["context_id"].(string)
	if shCtxID == "" {
		t.Fatalf("expected shell_exec context_id, got: %+v", shRes)
	}

	listRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "context_mode",
		"args": map[string]any{"action": "list"},
	})
	if err != nil {
		t.Fatalf("context_mode list: %v", err)
	}
	entries, _ := toJSONMap(t, listRes)["entries"].([]any)
	foundShellMeta := false
	for _, item := range entries {
		em, ok := item.(map[string]any)
		if !ok || em["id"] != shCtxID {
			continue
		}
		meta, _ := em["metadata"].(map[string]any)
		cmdMeta, _ := meta["command"].(string)
		preview, _ := meta["preview"].(string)
		if !strings.Contains(cmdMeta, "SHELL_PREVIEW_HEAD") {
			t.Fatalf("expected metadata.command to contain command, got: %+v", meta)
		}
		if preview != "SHELL_PREVIEW_HEAD" || len(preview) > 120 {
			t.Fatalf("expected metadata.preview='SHELL_PREVIEW_HEAD' (<=120), got: %q", preview)
		}
		foundShellMeta = true
	}
	if !foundShellMeta {
		t.Fatalf("expected shell_exec entry %q in context_mode list, got: %+v", shCtxID, entries)
	}
}

func TestGitOpsShowBlameLogFiltersAndBranchRemote(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.AllowGit = true
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	ws := app.Config().WorkspaceRoot
	runGitCmd(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, ws, "add", "main.go")
	runGitCmd(t, ws, "commit", "-m", "initial alpha commit")

	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() { println(\"hi\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, ws, "add", "main.go")
	runGitCmd(t, ws, "commit", "-m", "second beta commit")

	bareDir := t.TempDir()
	runGitCmd(t, bareDir, "init", "--bare")
	runGitCmd(t, ws, "remote", "add", "origin", bareDir)
	runGitCmd(t, ws, "push", "-u", "origin", "main")

	// show
	showRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "show", "ref": "HEAD", "stat": true},
	})
	if err != nil {
		t.Fatalf("git_ops show: %v", err)
	}
	showJSON, _ := json.Marshal(showRes)
	if !strings.Contains(string(showJSON), "second beta commit") {
		t.Fatalf("expected commit message in git_ops show, got: %s", showJSON)
	}

	// blame
	blameRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "blame", "paths": []any{"main.go"}, "start_line": 1, "end_line": 3},
	})
	if err != nil {
		t.Fatalf("git_ops blame: %v", err)
	}
	blameJSON, _ := json.Marshal(blameRes)
	if !strings.Contains(string(blameJSON), "Alice Tester") {
		t.Fatalf("expected author in git_ops blame, got: %s", blameJSON)
	}

	// log with grep + author + stat
	logRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "log", "grep": "alpha", "author": "Alice", "stat": true},
	})
	if err != nil {
		t.Fatalf("git_ops log: %v", err)
	}
	logJSON, _ := json.Marshal(logRes)
	if !strings.Contains(string(logJSON), "initial alpha commit") || strings.Contains(string(logJSON), "second beta commit") {
		t.Fatalf("expected grep-filtered log containing only alpha commit, got: %s", logJSON)
	}

	// branch with include_remote
	brRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "branch", "branch_action": "list", "include_remote": true},
	})
	if err != nil {
		t.Fatalf("git_ops branch include_remote: %v", err)
	}
	brJSON, _ := json.Marshal(brRes)
	if !strings.Contains(string(brJSON), "origin/main") {
		t.Fatalf("expected origin/main in remote branch list, got: %s", brJSON)
	}
}

func TestMonitorJobAndPTYStreams(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.TrustedProxy = true
	cfg.UnixSocket = "/tmp/test-trusted-mcp.sock"
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	// Job stream monitor
	jobMap, errText, isErr := callAsPrincipal(t, app, "test-user", "act", "job_start", map[string]any{
		"command": "sleep 0.2; echo JOB_READY_TOKEN_ABC",
	})
	if isErr {
		t.Fatalf("job_start: %s", errText)
	}
	jobID := jobMap["job_id"].(string)

	monJobMap, errText, isErr := callAsPrincipal(t, app, "test-user", "inspect", "monitor", map[string]any{
		"kind":        "log",
		"job_id":      jobID,
		"pattern":     "JOB_READY_TOKEN_ABC",
		"from_start":  true,
		"timeout_sec": 10,
		"interval_ms": 100,
	})
	if isErr {
		t.Fatalf("monitor job_id: %s", errText)
	}
	if monJobMap["matched"] != true {
		t.Fatalf("expected monitor(job_id) matched=true, got: %+v", monJobMap)
	}

	// PTY stream monitor
	ptyOpenRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "pty_session",
		"args": map[string]any{"action": "open", "command": "/bin/sh"},
	})
	if err != nil {
		t.Fatalf("pty_session open: %v", err)
	}
	ptyMap := toJSONMap(t, ptyOpenRes)
	sessionID, _ := ptyMap["session_id"].(string)
	if sessionID == "" {
		if sess, ok := ptyMap["session"].(map[string]any); ok {
			sessionID, _ = sess["session_id"].(string)
		}
	}
	if sessionID == "" {
		t.Fatalf("expected pty session_id, got: %+v", ptyMap)
	}
	defer func() {
		_, _ = app.Dispatch().Call(ctx, "act", map[string]any{
			"name": "pty_session",
			"args": map[string]any{"action": "close", "session_id": sessionID},
		})
	}()

	_, err = app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "pty_session",
		"args": map[string]any{
			"action":         "write",
			"session_id":     sessionID,
			"input":          "echo PTY_READY_TOKEN_XYZ",
			"append_newline": true,
		},
	})
	if err != nil {
		t.Fatalf("pty_session write: %v", err)
	}

	monPTYRes, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "monitor",
		"args": map[string]any{
			"kind":        "log",
			"session_id":  sessionID,
			"pattern":     "PTY_READY_TOKEN_XYZ",
			"from_start":  true,
			"timeout_sec": 10,
			"interval_ms": 100,
		},
	})
	if err != nil {
		t.Fatalf("monitor session_id: %v", err)
	}
	if toJSONMap(t, monPTYRes)["matched"] != true {
		t.Fatalf("expected monitor(session_id) matched=true, got: %+v", monPTYRes)
	}
}

func TestSemanticNavSymbolsInPathAndCloseFlush(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false

	if err := os.MkdirAll(filepath.Join(ws, "pkg_a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "pkg_b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg_a", "a.go"), []byte("package pkg_a\n\nfunc AlphaUniqueSymbol() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg_b", "b.go"), []byte("package pkg_b\n\nfunc BetaUniqueSymbol() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	ctx := context.Background()

	res, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "semantic_nav",
		"args": map[string]any{"action": "symbols", "path": "pkg_a"},
	})
	if err != nil {
		t.Fatalf("semantic_nav symbols: %v", err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), "AlphaUniqueSymbol") {
		t.Fatalf("expected AlphaUniqueSymbol in pkg_a, got: %s", raw)
	}
	if strings.Contains(string(raw), "BetaUniqueSymbol") {
		t.Fatalf("expected BetaUniqueSymbol excluded by path=pkg_a, got: %s", raw)
	}

	if err := app.Close(); err != nil {
		t.Fatalf("app.Close: %v", err)
	}
	statePath := filepath.Join(ws, ".harness", "state", "semantic-index.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("expected semantic-index.json flushed on app.Close(): %v", err)
	}
}

func TestAutoCheckpointAndDryRunReceiptSuppression(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	ws := app.Config().WorkspaceRoot
	if err := os.WriteFile(filepath.Join(ws, "target.txt"), []byte("line one\nline two\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// file_edit dry_run=true: no checkpoint_id, no receipt.
	dryEditRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"path":     "target.txt",
			"old_text": "line one",
			"new_text": "LINE ONE",
			"dry_run":  true,
		},
	})
	if err != nil {
		t.Fatalf("file_edit dry_run: %v", err)
	}
	dryEditMap := toJSONMap(t, dryEditRes)
	if _, hasCP := dryEditMap["checkpoint_id"]; hasCP {
		t.Fatalf("expected no checkpoint_id on file_edit dry_run=true, got: %+v", dryEditMap)
	}
	if _, hasRcpt := dryEditMap["receipt"]; hasRcpt {
		t.Fatalf("expected no receipt on file_edit dry_run=true, got: %+v", dryEditMap)
	}

	// file_edit dry_run=false: checkpoint_id + receipt present.
	realEditRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"path":     "target.txt",
			"old_text": "line one",
			"new_text": "LINE ONE",
		},
	})
	if err != nil {
		t.Fatalf("file_edit: %v", err)
	}
	realEditMap := toJSONMap(t, realEditRes)
	if cpID, _ := realEditMap["checkpoint_id"].(string); cpID == "" {
		t.Fatalf("expected checkpoint_id on file_edit, got: %+v", realEditMap)
	}
	if _, hasRcpt := realEditMap["receipt"]; !hasRcpt {
		t.Fatalf("expected receipt on real file_edit, got: %+v", realEditMap)
	}

	// file_write on existing file: checkpoint_id present.
	writeRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_write",
		"args": map[string]any{
			"path":    "target.txt",
			"content": "line one\nline two\n",
		},
	})
	if err != nil {
		t.Fatalf("file_write: %v", err)
	}
	if cpID, _ := toJSONMap(t, writeRes)["checkpoint_id"].(string); cpID == "" {
		t.Fatalf("expected checkpoint_id on file_write, got: %+v", writeRes)
	}

	// apply_patch dry_run=true vs false.
	patchText := "--- a/target.txt\n+++ b/target.txt\n@@ -1,2 +1,2 @@\n-line one\n+patched one\n line two\n"
	dryPatchRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "apply_patch",
		"args": map[string]any{"patch": patchText, "dry_run": true},
	})
	if err != nil {
		t.Fatalf("apply_patch dry_run: %v", err)
	}
	dryPatchMap := toJSONMap(t, dryPatchRes)
	if _, hasCP := dryPatchMap["checkpoint_id"]; hasCP {
		t.Fatalf("expected no checkpoint_id on apply_patch dry_run=true, got: %+v", dryPatchMap)
	}
	if _, hasRcpt := dryPatchMap["receipt"]; hasRcpt {
		t.Fatalf("expected no receipt on apply_patch dry_run=true, got: %+v", dryPatchMap)
	}
	realPatchRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "apply_patch",
		"args": map[string]any{"patch": patchText},
	})
	if err != nil {
		t.Fatalf("apply_patch: %v", err)
	}
	if cpID, _ := toJSONMap(t, realPatchRes)["checkpoint_id"].(string); cpID == "" {
		t.Fatalf("expected checkpoint_id on apply_patch, got: %+v", realPatchRes)
	}

	// multi_edit dry_run=true vs false.
	edits := []any{
		map[string]any{"path": "target.txt", "old_text": "patched one", "new_text": "multi one"},
	}
	dryMultiRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "multi_edit",
		"args": map[string]any{"edits": edits, "dry_run": true},
	})
	if err != nil {
		t.Fatalf("multi_edit dry_run: %v", err)
	}
	if _, hasCP := toJSONMap(t, dryMultiRes)["checkpoint_id"]; hasCP {
		t.Fatalf("expected no checkpoint_id on multi_edit dry_run=true, got: %+v", dryMultiRes)
	}
	realMultiRes, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "multi_edit",
		"args": map[string]any{"edits": edits},
	})
	if err != nil {
		t.Fatalf("multi_edit: %v", err)
	}
	if cpID, _ := toJSONMap(t, realMultiRes)["checkpoint_id"].(string); cpID == "" {
		t.Fatalf("expected checkpoint_id on multi_edit, got: %+v", realMultiRes)
	}
}

func TestPiExtensionsReloadNotifiesToolsListChanged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	before := app.Gateway().ToolsListChangedCount()
	_, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "pi_extensions",
		"args": map[string]any{"action": "reload"},
	})
	if err != nil {
		t.Fatalf("pi_extensions reload: %v", err)
	}
	after := app.Gateway().ToolsListChangedCount()
	if after <= before {
		t.Fatalf("expected ToolsListChangedCount to increment after pi_extensions reload, before=%d after=%d", before, after)
	}
}

func TestSessionHandoffFullOmitsPerExtConfinementAndDedupsWarnings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	ws := app.Config().WorkspaceRoot
	extDir := filepath.Join(ws, ".pi", "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extCodeA := `export default function (pi) {
  for (let i = 0; i < 3; i++) {
    pi.on("context", () => {});
  }
  pi.registerTool({
    name: "hello_ext_a",
    description: "hello a",
    parameters: { type: "object", properties: {} },
    execute: async () => ({ content: [{ type: "text", text: "ok" }] })
  });
}
`
	extCodeB := `export default function (pi) {
  for (let i = 0; i < 3; i++) {
    pi.on("context", () => {});
  }
  pi.registerTool({
    name: "hello_ext_b",
    description: "hello b",
    parameters: { type: "object", properties: {} },
    execute: async () => ({ content: [{ type: "text", text: "ok" }] })
  });
}
`
	if err := os.WriteFile(filepath.Join(extDir, "ext_a.js"), []byte(extCodeA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "ext_b.js"), []byte(extCodeB), 0o644); err != nil {
		t.Fatal(err)
	}

	// Reload so the extension is loaded.
	ctxReload, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := app.Dispatch().Call(ctxReload, "act", map[string]any{
		"name": "pi_extensions",
		"args": map[string]any{"action": "reload"},
	}); err != nil {
		t.Fatalf("pi_extensions reload: %v", err)
	}

	res, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "session_handoff",
		"args": map[string]any{"full": true},
	})
	if err != nil {
		t.Fatalf("session_handoff full: %v", err)
	}
	m := toJSONMap(t, res)
	piMap, ok := m["pi_extensions"].(map[string]any)
	if !ok {
		t.Fatalf("expected pi_extensions in session_handoff(full=true), got: %+v", m)
	}
	if _, hasTopConf := piMap["confinement"]; !hasTopConf {
		t.Fatalf("expected top-level pi_extensions.confinement, got: %+v", piMap)
	}
	exts, ok := piMap["extensions"].([]any)
	if !ok || len(exts) != 2 {
		t.Fatalf("expected 2 extensions in session_handoff(full=true), got: %+v", piMap["extensions"])
	}
	for _, item := range exts {
		em, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if _, hasDupConf := em["confinement"]; hasDupConf {
			t.Fatalf("expected per-extension confinement omitted in session_handoff(full=true), got: %+v", em)
		}
		extWarnings, _ := em["warnings"].([]any)
		if len(extWarnings) != 1 {
			t.Fatalf("expected 3 identical hook warnings deduplicated to 1 on extension %v, got: %+v", em["name"], extWarnings)
		}
	}
	if warnings, ok := piMap["warnings"].([]any); ok {
		seen := make(map[string]bool, len(warnings))
		for _, w := range warnings {
			b, _ := json.Marshal(w)
			key := string(b)
			if seen[key] {
				t.Fatalf("duplicate warning %s in pi_extensions.warnings: %+v", key, warnings)
			}
			seen[key] = true
		}
	}
}

func TestFileEditEditsInheritTopLevelDefaults(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()
	ws := app.Config().WorkspaceRoot

	// 1. Top-level path + edits[] with omitted per-edit path, plus replace_all and expected_sha256 inheritance.
	alphaPath := filepath.Join(ws, "alpha.txt")
	alphaInit := "foo bar foo\nkeep stay\n"
	if err := os.WriteFile(alphaPath, []byte(alphaInit), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(alphaInit))
	alphaSHA := hex.EncodeToString(sum[:])

	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"path":            "alpha.txt",
			"replace_all":     true,
			"expected_sha256": alphaSHA,
			"edits": []any{
				map[string]any{"old_text": "foo", "new_text": "FOO"},
				map[string]any{"old_text": "keep", "new_text": "KEEP", "replace_all": false},
			},
		},
	}); err != nil {
		t.Fatalf("file_edit inheriting top-level path/defaults: %v", err)
	}
	gotAlpha, err := os.ReadFile(alphaPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAlpha) != "FOO bar FOO\nKEEP stay\n" {
		t.Fatalf("unexpected alpha.txt after inherited multi-edit: %q", string(gotAlpha))
	}

	// 2. Top-level path + edits[] mixing omitted per-edit path and explicit per-edit path.
	betaPath := filepath.Join(ws, "beta.txt")
	if err := os.WriteFile(betaPath, []byte("beta one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum2 := sha256.Sum256(gotAlpha)
	alphaSHA2 := hex.EncodeToString(sum2[:])
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"path":            "alpha.txt",
			"expected_sha256": alphaSHA2,
			"edits": []any{
				map[string]any{"old_text": "stay", "new_text": "STAY"},
				map[string]any{"path": "beta.txt", "old_text": "one", "new_text": "TWO"},
			},
		},
	}); err != nil {
		t.Fatalf("file_edit mixed inherited and explicit paths: %v", err)
	}
	gotAlpha2, _ := os.ReadFile(alphaPath)
	gotBeta, _ := os.ReadFile(betaPath)
	if string(gotAlpha2) != "FOO bar FOO\nKEEP STAY\n" {
		t.Fatalf("unexpected alpha.txt after mixed edit: %q", string(gotAlpha2))
	}
	if string(gotBeta) != "beta TWO\n" {
		t.Fatalf("unexpected beta.txt after mixed edit: %q", string(gotBeta))
	}

	// 3. project_id + top-level path + edits[] omitting per-edit path resolves under project root.
	projRel := filepath.Join("projects", "subproj")
	projAbs := filepath.Join(ws, projRel)
	if err := os.MkdirAll(projAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "project_manage",
		"args": map[string]any{
			"action":     "upsert",
			"project_id": "subproj",
			"name":       "subproj",
			"root_path":  projRel,
		},
	}); err != nil {
		t.Fatalf("project_manage upsert: %v", err)
	}
	projFile := filepath.Join(projAbs, "main.go")
	projInit := "package main\nvar a = 1\nvar b = 2\n"
	if err := os.WriteFile(projFile, []byte(projInit), 0o644); err != nil {
		t.Fatal(err)
	}
	projSum := sha256.Sum256([]byte(projInit))
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "file_edit",
		"args": map[string]any{
			"project_id":      "subproj",
			"path":            "main.go",
			"expected_sha256": hex.EncodeToString(projSum[:]),
			"edits": []any{
				map[string]any{"old_text": "var a = 1", "new_text": "var a = 10"},
				map[string]any{"old_text": "var b = 2", "new_text": "var b = 20"},
			},
		},
	}); err != nil {
		t.Fatalf("project-routed file_edit inheriting top-level path: %v", err)
	}
	gotProj, err := os.ReadFile(projFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotProj) != "package main\nvar a = 10\nvar b = 20\n" {
		t.Fatalf("unexpected project main.go: %q", string(gotProj))
	}
}
