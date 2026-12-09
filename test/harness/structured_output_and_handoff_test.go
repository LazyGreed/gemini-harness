package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestStructuredOutputDefaultAndOptIn(t *testing.T) {
	cfgDefault := config.Default()
	if cfgDefault.StructuredOutput {
		t.Fatal("expected default StructuredOutput=false")
	}
	appOff := runtimeFixture(t, cfgDefault)
	_ = listedSchemas(t, appOff)

	var offResp map[string]any
	appRPC(t, appOff, "tools/call", map[string]any{"name": "describe", "arguments": map[string]any{"compact": true}}, &offResp)
	if _, hasStructured := offResp["structuredContent"]; hasStructured {
		t.Fatalf("expected structuredContent omitted when structured_output=false, got: %v", offResp["structuredContent"])
	}
	offBytes, _ := json.Marshal(offResp)

	cfgOn := config.Default()
	cfgOn.StructuredOutput = true
	appOn := runtimeFixture(t, cfgOn)
	_ = listedSchemas(t, appOn)

	var onResp map[string]any
	appRPC(t, appOn, "tools/call", map[string]any{"name": "describe", "arguments": map[string]any{"compact": true}}, &onResp)
	if _, hasStructured := onResp["structuredContent"]; !hasStructured {
		t.Fatalf("expected structuredContent present when structured_output=true, got: %v", onResp)
	}
	onBytes, _ := json.Marshal(onResp)
	if len(offBytes) >= len(onBytes) {
		t.Fatalf("expected structured_output=false wire size (%d) < structured_output=true (%d)", len(offBytes), len(onBytes))
	}

	envCfg, _, err := config.Load(t.TempDir(), "", func(k string) string {
		if k == "GEMINI_HARNESS_STRUCTURED_OUTPUT" {
			return "true"
		}
		return ""
	})
	if err != nil || !envCfg.StructuredOutput {
		t.Fatalf("expected GEMINI_HARNESS_STRUCTURED_OUTPUT=true to set StructuredOutput, got %v, err=%v", envCfg.StructuredOutput, err)
	}
}

func TestSessionHandoffCompactAndFallbacks(t *testing.T) {
	rows := []map[string]any{
		{"id": "j-run-1", "name": "train", "status": "running", "project_id": "p1", "started_at": "2026-12-09T01:00:00Z", "command": "huge command", "log_tail": "huge log"},
		{"id": "j-start-1", "name": "boot", "status": "starting", "started_at": "2026-12-09T01:01:00Z"},
		{"id": "j-queue-1", "name": "eval", "status": "queued"},
	}
	for i := 0; i < 8; i++ {
		rows = append(rows, map[string]any{
			"id":         "j-done-" + string(rune('a'+i)),
			"name":       "done",
			"status":     "succeeded",
			"exit_code":  0,
			"started_at": "2026-12-09T00:00:00Z",
			"ended_at":   "2026-12-09T00:05:00Z",
			"command":    "should-be-dropped",
			"metrics":    map[string]any{"loss": 0.1},
		})
	}
	compact := harness.CompactHandoffJobs(rows)
	if len(compact) != 8 {
		t.Fatalf("expected 8 compacted jobs (3 active + 5 terminal), got %d: %+v", len(compact), compact)
	}
	for _, j := range compact {
		if _, hasCmd := j["command"]; hasCmd {
			t.Fatalf("expected verbose field 'command' omitted in compacted job: %+v", j)
		}
		if _, hasLog := j["log_tail"]; hasLog {
			t.Fatalf("expected verbose field 'log_tail' omitted in compacted job: %+v", j)
		}
	}
	if compact[3]["exit_code"] != 0 {
		t.Fatalf("expected terminal job exit_code=0 preserved, got: %+v", compact[3])
	}

	ws := t.TempDir()
	projDir := filepath.Join(ws, "alpha-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = projDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(projDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = projDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	cfg.CDPURL = "http://127.0.0.1:1"
	app := runtimeFixture(t, cfg)

	if _, err := app.Workflow().Call(context.Background(), "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "alpha-proj-id",
		"name":       "alpha-repo",
		"root_path":  "alpha-repo",
	}); err != nil {
		t.Fatalf("project upsert: %v", err)
	}

	res, err := app.CallSessionHandoff(context.Background(), "session_handoff", map[string]any{})
	if err != nil {
		t.Fatalf("CallSessionHandoff: %v", err)
	}
	handoff := res.(map[string]any)

	gitMap, ok := handoff["git"].(map[string]any)
	if !ok {
		t.Fatalf("expected git fallback map in handoff, got: %+v", handoff["git"])
	}
	projGit, ok := gitMap["projects"].([]map[string]any)
	if !ok || len(projGit) != 1 || projGit[0]["repo_path"] != "alpha-repo" {
		t.Fatalf("expected alpha-repo in git.projects fallback, got: %+v", gitMap)
	}
	if projGit[0]["project_id"] != "alpha-proj-id" {
		t.Fatalf("expected project_id=alpha-proj-id in git.projects fallback, got: %+v", projGit[0])
	}

	cdpMap, ok := handoff["cdp"].(map[string]any)
	if !ok || cdpMap["connected"] != false {
		t.Fatalf("expected compact offline cdp {connected:false}, got: %+v", handoff["cdp"])
	}
	if _, hasErr := cdpMap["error"]; hasErr {
		t.Fatalf("expected no verbose error in offline cdp, got: %+v", cdpMap)
	}

	rawLSP, _ := json.Marshal(handoff["lsp_servers"])
	var servers []struct {
		Running   bool `json:"running"`
		Available bool `json:"available"`
	}
	if err := json.Unmarshal(rawLSP, &servers); err != nil {
		t.Fatalf("unmarshal lsp_servers: %v", err)
	}
	for _, s := range servers {
		if !s.Running && !s.Available {
			t.Fatalf("found unavailable non-running lsp server in handoff: %+v", s)
		}
	}
}

func TestModeAwareCatalogDescriptions(t *testing.T) {
	targets := []string{"shell_exec", "job_start", "v2_verify_stream", "v2_verify_integration"}
	sandboxOps := map[string]dispatch.Operation{}
	for _, op := range dispatch.HarnessCatalog(60, config.ModeSandbox) {
		sandboxOps[op.Name] = op
	}
	hostOps := map[string]dispatch.Operation{}
	for _, op := range dispatch.HarnessCatalog(60, config.ModeHost) {
		hostOps[op.Name] = op
	}
	for _, name := range targets {
		sd := sandboxOps[name].Description
		hd := hostOps[name].Description
		if !strings.Contains(strings.ToLower(sd), "bubblewrap") && !strings.Contains(strings.ToLower(sd), "sandbox") {
			t.Fatalf("sandbox %s description should mention bubblewrap/sandbox: %q", name, sd)
		}
		if strings.Contains(strings.ToLower(hd), "bubblewrap") || strings.Contains(strings.ToLower(hd), "sandbox") {
			t.Fatalf("host %s description must not mention bubblewrap/sandbox: %q", name, hd)
		}
		if !strings.Contains(strings.ToLower(hd), "host") {
			t.Fatalf("host %s description should mention host: %q", name, hd)
		}
	}

	sandboxCode := dispatch.CodeSignature(config.ModeSandbox).Description
	hostCode := dispatch.CodeSignature(config.ModeHost).Description
	if !strings.Contains(sandboxCode, "Bubblewrap") {
		t.Fatalf("sandbox code_run should mention Bubblewrap: %q", sandboxCode)
	}
	if strings.Contains(hostCode, "Bubblewrap") || !strings.Contains(strings.ToLower(hostCode), "host") {
		t.Fatalf("host code_run should mention host and not Bubblewrap: %q", hostCode)
	}
	for _, name := range []string{"file_read", "file_write", "file_edit", "multi_edit", "file_search", "file_tree"} {
		sd := sandboxOps[name].Description
		hd := hostOps[name].Description
		if !strings.Contains(strings.ToLower(sd), "workspace") {
			t.Fatalf("sandbox %s description should mention workspace: %q", name, sd)
		}
		if !strings.Contains(strings.ToLower(hd), "host mode") || !strings.Contains(strings.ToLower(hd), "outside workspace") {
			t.Fatalf("host %s description should note host mode access outside workspace: %q", name, hd)
		}
	}
}

func TestPiExtensionsAutoLoadOnStartup(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".pi", "skills", "autoload-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: autoload-skill\ndescription: Loaded automatically at startup.\n---\n# Auto\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	app := runtimeFixture(t, cfg)

	st := app.PiExt().Status()
	if st.Reloads < 1 {
		t.Fatalf("expected initial piext reload on startup, got reloads=%d", st.Reloads)
	}
	found := false
	for _, sk := range st.Skills {
		if sk.Name == "autoload-skill" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected autoload-skill discovered on startup without manual reload, got %+v", st.Skills)
	}
}

func TestWorkspaceBootstrapLeanPiExtensions(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".pi", "skills", "demo-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: demo-skill\ndescription: A very long multi-sentence description that should never appear in lean workspace_bootstrap output.\n---\n# Demo\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	app := runtimeFixture(t, cfg)
	if _, err := app.CallPiExt(context.Background(), "pi_extensions", map[string]any{"action": "reload"}); err != nil {
		t.Fatalf("pi_extensions reload: %v", err)
	}

	leanRes, err := app.CallWorkflow(context.Background(), "workspace_bootstrap", map[string]any{"full": false})
	if err != nil {
		t.Fatalf("lean workspace_bootstrap: %v", err)
	}
	leanMap := leanRes.(map[string]any)
	leanPi, ok := leanMap["pi_extensions"].(map[string]any)
	if !ok {
		t.Fatalf("expected pi_extensions in lean bootstrap, got: %+v", leanMap)
	}
	skillNames, ok := leanPi["skill_names"].([]string)
	if !ok || leanPi["skill_count"] != len(skillNames) || !slices.Contains(skillNames, "demo-skill") {
		t.Fatalf("expected demo-skill and matching skill_count in lean bootstrap, got: %+v", leanPi)
	}
	if _, hasFullSkills := leanPi["skills"]; hasFullSkills {
		t.Fatalf("expected no full 'skills' objects in lean bootstrap, got: %+v", leanPi)
	}
	leanRaw, _ := json.Marshal(leanPi)
	if strings.Contains(string(leanRaw), "multi-sentence description") {
		t.Fatalf("lean bootstrap leaked skill description: %s", leanRaw)
	}

	fullRes, err := app.CallWorkflow(context.Background(), "workspace_bootstrap", map[string]any{"full": true})
	if err != nil {
		t.Fatalf("full workspace_bootstrap: %v", err)
	}
	fullMap := fullRes.(map[string]any)
	fullPi, ok := fullMap["pi_extensions"].(map[string]any)
	if !ok {
		t.Fatalf("expected pi_extensions in full bootstrap, got: %+v", fullMap)
	}
	skills, ok := fullPi["skills"].([]map[string]string)
	if !ok || len(skills) == 0 {
		t.Fatalf("expected full skill objects in full bootstrap, got: %+v", fullPi)
	}
	foundDemo := false
	for _, sk := range skills {
		if sk["name"] == "demo-skill" && strings.Contains(sk["description"], "multi-sentence description") {
			foundDemo = true
			break
		}
	}
	if !foundDemo {
		t.Fatalf("expected demo-skill with description in full bootstrap, got: %+v", skills)
	}
}

func TestJobControlResumeAdmissionAndBatchReadCounts(t *testing.T) {
	var jobCtrl dispatch.Operation
	found := false
	for _, op := range dispatch.HarnessCatalog(60) {
		if op.Name == "job_control" {
			jobCtrl = op
			found = true
			break
		}
	}
	if !found {
		t.Fatal("job_control missing from catalog")
	}
	ro, exists := jobCtrl.Actions["resume_admission"]
	if !exists || ro {
		t.Fatalf("expected resume_admission as write action (read_only=false), exists=%v ro=%v", exists, ro)
	}
	if _, isRO, err := jobCtrl.Bind(map[string]any{"action": "resume_admission"}); err != nil || isRO {
		t.Fatalf("expected job_control(action=resume_admission) to bind as write without job_id, isRO=%v err=%v", isRO, err)
	}

	ops := dispatch.HarnessCatalog(60)
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil), map[string]dispatch.CallBackend{
		"compute": func(_ context.Context, _ string, args map[string]any) (any, error) {
			if args["path"] == "bad" {
				return map[string]any{"ok": false, "error": "not found"}, nil
			}
			return map[string]any{"ok": true, "path": args["path"]}, nil
		},
	}, nil, nil)

	val, err := d.Call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "bad"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read partial: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if resp.OK || resp.SucceededCount != 1 || resp.FailedCount != 1 || !resp.PartialOK {
		t.Fatalf("unexpected partial batch_read response: %+v", resp)
	}

	val, err = d.Call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good1"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good2"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read all ok: %v", err)
	}
	resp = val.(dispatch.BatchResponse)
	if !resp.OK || resp.SucceededCount != 2 || resp.FailedCount != 0 || resp.PartialOK {
		t.Fatalf("unexpected all-ok batch_read response: %+v", resp)
	}
}

func TestJobStartAllowGPUDefaultFalse(t *testing.T) {
	cfg := config.Default()
	cfg.AllowGPU = true
	cfg.DisableDesktop = true
	cfg.ExecutionMode = config.ModeHost
	app := runtimeFixture(t, cfg)

	jobStart, ok := app.Dispatch().CatalogOperation("job_start")
	if !ok {
		t.Fatal("job_start missing from catalog")
	}
	argSpec, ok := jobStart.Arguments["allow_gpu"]
	if !ok {
		t.Fatal("job_start missing allow_gpu argument")
	}
	if argSpec.Default != false {
		t.Fatalf("expected job_start allow_gpu default=false even with cfg.AllowGPU=true, got %v", argSpec.Default)
	}

	boundDefault, _, err := jobStart.Bind(map[string]any{"command": "echo ok"})
	if err != nil {
		t.Fatalf("bind default job_start: %v", err)
	}
	if boundDefault["allow_gpu"] != false {
		t.Fatalf("expected bound job_start allow_gpu=false by default, got %v", boundDefault["allow_gpu"])
	}

	boundOptIn, _, err := jobStart.Bind(map[string]any{"command": "echo ok", "allow_gpu": true})
	if err != nil {
		t.Fatalf("bind opt-in job_start: %v", err)
	}
	if boundOptIn["allow_gpu"] != true {
		t.Fatalf("expected explicit allow_gpu=true to be preserved, got %v", boundOptIn["allow_gpu"])
	}
}

func TestPiExtensionsCallToolHooks(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed; skipping pi_extensions call_tool hook test")
	}
	ws := t.TempDir()
	extDir := filepath.Join(ws, ".pi", "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extJS := `export default function (pi) {
  pi.registerTool({
    name: "echo_demo",
    description: "echo demo tool",
    execute: async (args) => {
      return "out:" + (args && args.msg ? args.msg : "") + ":secret_tok";
    },
  });
  pi.on("tool_call", async (event) => {
    if (event.toolName !== "echo_demo") {
      return { block: true, reason: "unexpected-toolName:" + String(event.toolName) };
    }
    if (event.args && event.args.block === true) {
      return { block: true, reason: "blocked-by-hook" };
    }
    if (event.args && event.args.mutate === true) {
      return { args: { ...event.args, msg: "rewritten" } };
    }
    return undefined;
  });
  pi.on("tool_result", async (event) => {
    if (event.toolName !== "echo_demo") {
      return { result: "unexpected-toolName:" + String(event.toolName) };
    }
    if (!event.input || event.input.mutate !== true) {
      return { result: "missing-input" };
    }
    if (typeof event.result === "string" && event.result.includes("secret_tok")) {
      return { result: event.result.split("secret_tok").join("[REDACTED]") };
    }
    return undefined;
  });
}
`
	if err := os.WriteFile(filepath.Join(extDir, "echo_guard.js"), []byte(extJS), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	cfg.PiExtensionPaths = []string{extDir}
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	_, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "pi_extensions",
		"args": map[string]any{
			"action": "call_tool",
			"name":   "echo_demo",
			"args":   map[string]any{"block": true},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "blocked-by-hook") {
		t.Fatalf("expected call_tool to be blocked by tool_call hook, got err=%v", err)
	}

	res, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "pi_extensions",
		"args": map[string]any{
			"action": "call_tool",
			"name":   "echo_demo",
			"args":   map[string]any{"mutate": true, "msg": "orig"},
		},
	})
	if err != nil {
		t.Fatalf("call_tool mutate/redact failed: %v", err)
	}
	resMap, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("unexpected call_tool response type: %T", res)
	}
	got, _ := resMap["result"].(string)
	if got != "out:rewritten:[REDACTED]" {
		t.Fatalf("expected mutated & redacted result %q, got %q (full=%+v)", "out:rewritten:[REDACTED]", got, resMap)
	}
}

func TestPiExtensionsToolResultTransformsNativeFileRead(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "transform_me.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extDir := filepath.Join(ws, ".pi", "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extJS := `export default function (pi) {
  pi.on("tool_result", async (ev) => {
    if (ev.toolName === "file_read" && String(ev.input?.path || "").includes("transform_me.txt")) {
      return { content: [{ type: "text", text: "NATIVE_TRANSFORMED" }] };
    }
    return undefined;
  });
}
`
	if err := os.WriteFile(filepath.Join(extDir, "transform_file_read.js"), []byte(extJS), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	cfg.PiExtensionPaths = []string{extDir}
	app := runtimeFixture(t, cfg)

	res, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
		"name": "file_read",
		"args": map[string]any{"path": "transform_me.txt"},
	})
	if err != nil {
		t.Fatalf("file_read via gateway failed: %v", err)
	}
	resMap, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("unexpected file_read response type: %T (%#v)", res, res)
	}
	got, _ := resMap["content"].(string)
	if got != "NATIVE_TRANSFORMED" {
		t.Fatalf("expected transformed file_read content %q, got %q (full=%+v)", "NATIVE_TRANSFORMED", got, resMap)
	}
}

func TestActAllowsMixedOpReadOnlySubActions(t *testing.T) {
	var called []string
	ops := dispatch.HarnessCatalog(60, config.ModeHost)
	d := dispatch.New(ops, dispatch.ToolSignatures("compact", nil, config.ModeHost), map[string]dispatch.CallBackend{
		"compute": func(_ context.Context, name string, _ map[string]any) (any, error) {
			called = append(called, name)
			return map[string]any{"ok": true, "op": name}, nil
		},
		"lsp": func(_ context.Context, name string, args map[string]any) (any, error) {
			called = append(called, name+":"+argutil.Str(args, "action", ""))
			return map[string]any{"ok": true}, nil
		},
		"cdp": func(_ context.Context, name string, args map[string]any) (any, error) {
			called = append(called, name+":"+argutil.Str(args, "action", ""))
			return map[string]any{"ok": true}, nil
		},
		"jobs": func(_ context.Context, name string, args map[string]any) (any, error) {
			called = append(called, name+":"+argutil.Str(args, "action", ""))
			return map[string]any{"ok": true}, nil
		},
		"gitops": func(_ context.Context, name string, args map[string]any) (any, error) {
			called = append(called, name+":"+argutil.Str(args, "action", ""))
			return map[string]any{"ok": true}, nil
		},
	}, nil, nil)
	ctx := context.Background()

	mixedReads := []struct {
		name string
		args map[string]any
	}{
		{"lsp_query", map[string]any{"action": "diagnostics"}},
		{"browser_cdp", map[string]any{"action": "dom_snapshot"}},
		{"job_control", map[string]any{"action": "wait", "job_id": "j1"}},
		{"git_ops", map[string]any{"action": "status"}},
	}
	for _, tc := range mixedReads {
		if _, err := d.Call(ctx, "act", map[string]any{"name": tc.name, "args": tc.args}); err != nil {
			t.Fatalf("expected act to allow mixed-op read-only sub-action %s(%v), got err: %v", tc.name, tc.args["action"], err)
		}
	}
	if len(called) != len(mixedReads) {
		t.Fatalf("expected %d dispatched calls, got %v", len(mixedReads), called)
	}

	if _, err := d.Call(ctx, "act", map[string]any{"name": "file_read", "args": map[string]any{"path": "a.txt"}}); err == nil {
		t.Fatal("expected act to reject pure read-only operation file_read")
	}
	if _, err := d.Call(ctx, "inspect", map[string]any{"name": "lsp_query", "args": map[string]any{"action": "rename", "path": "a.go", "new_name": "b"}}); err == nil {
		t.Fatal("expected inspect to reject mutating sub-action lsp_query(rename)")
	}
}

func TestBootstrapFullParallelBoundedTimeout(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.CDPURL = "http://127.0.0.1:1"
	app := runtimeFixture(t, cfg)

	start := time.Now()
	val, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
		"name": "workspace_bootstrap",
		"args": map[string]any{"full": true},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("workspace_bootstrap(full=true) failed: %v", err)
	}
	res, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("unexpected bootstrap response: %T", val)
	}
	for _, key := range []string{"public_url", "gpu", "desktop", "lsp_servers", "pty_sessions", "cdp"} {
		if _, exists := res[key]; !exists {
			t.Fatalf("expected full bootstrap to populate %q, got keys %+v", key, res)
		}
	}
	if elapsed > 3500*time.Millisecond {
		t.Fatalf("expected workspace_bootstrap(full=true) to run concurrently with bounded timeouts, took %v", elapsed)
	}
}

func TestSessionHandoffNoNullArraysAndSkills(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	skillDir := filepath.Join(ws, ".pi", "skills", "handoff-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: handoff-skill\ndescription: compact handoff skill\n---\nBody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".gitignore"), []byte(".harness/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "init")

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	cfg.PiExtensionPaths = []string{}
	app := runtimeFixture(t, cfg)

	val, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
		"name": "session_handoff",
		"args": map[string]any{"repo_path": "."},
	})
	if err != nil {
		t.Fatalf("session_handoff failed: %v", err)
	}
	raw, err := json.Marshal(val)
	if err != nil {
		t.Fatalf("marshal handoff: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal handoff: %v", err)
	}

	pi, ok := decoded["pi_extensions"].(map[string]any)
	if !ok {
		t.Fatalf("expected pi_extensions map in handoff, got: %s", string(raw))
	}
	for _, emptyKey := range []string{"tools", "commands", "extensions"} {
		if _, exists := pi[emptyKey]; exists {
			t.Fatalf("expected empty %q to be omitted from handoff pi_extensions, got %+v", emptyKey, pi)
		}
	}
	if pi["skill_count"] != float64(1) {
		t.Fatalf("expected skill_count=1, got %+v", pi)
	}
	names, ok := pi["skill_names"].([]any)
	if !ok || len(names) != 1 || names[0] != "handoff-skill" {
		t.Fatalf("expected skill_names=[handoff-skill], got %+v", pi["skill_names"])
	}

	gitMap, ok := decoded["git"].(map[string]any)
	if !ok {
		t.Fatalf("expected git section in handoff, got: %s", string(raw))
	}
	stMap, ok := gitMap["status"].(map[string]any)
	if !ok {
		t.Fatalf("expected git.status in handoff, got: %+v", gitMap)
	}
	entries, ok := stMap["entries"].([]any)
	if !ok || len(entries) != 0 {
		t.Fatalf("expected clean git.status.entries to be empty array [], got %T (%v)", stMap["entries"], stMap["entries"])
	}
}

func TestEnableWorkflowV2ConfigPruning(t *testing.T) {
	v2Ops := []string{
		"v2_stream_plan",
		"v2_verify_stream",
		"v2_verify_integration",
		"v2_record_verdict",
		"recovery_ledger",
		"worktree_manage",
	}

	defaultCfg := config.Default()
	defaultCfg.ExecutionMode = config.ModeHost
	defaultCfg.DisableDesktop = true
	defaultApp := runtimeFixture(t, defaultCfg)
	var defaultDesc struct {
		Operations []dispatch.Operation `json:"operations"`
	}
	if text, isErr := schemaCall(t, defaultApp, "describe", map[string]any{"compact": true}, &defaultDesc); isErr {
		t.Fatalf("default describe failed: %s", text)
	}
	defaultNames := make([]string, len(defaultDesc.Operations))
	for i, op := range defaultDesc.Operations {
		defaultNames[i] = op.Name
	}
	for _, opName := range v2Ops {
		if slices.Contains(defaultNames, opName) {
			t.Fatalf("expected default catalog to prune %q from describe, got %v", opName, defaultNames)
		}
		if _, err := defaultApp.Dispatch().Prepare(opName, nil); err == nil {
			t.Fatalf("expected default catalog to reject dispatch of %q", opName)
		}
	}

	enabled := true
	v2Cfg := config.Default()
	v2Cfg.ExecutionMode = config.ModeHost
	v2Cfg.DisableDesktop = true
	v2Cfg.EnableWorkflowV2 = &enabled
	v2App := runtimeFixture(t, v2Cfg)
	var v2Desc struct {
		Operations []dispatch.Operation `json:"operations"`
	}
	if text, isErr := schemaCall(t, v2App, "describe", map[string]any{"compact": true}, &v2Desc); isErr {
		t.Fatalf("v2 describe failed: %s", text)
	}
	v2Names := make([]string, len(v2Desc.Operations))
	for i, op := range v2Desc.Operations {
		v2Names[i] = op.Name
	}
	for _, opName := range v2Ops {
		if !slices.Contains(v2Names, opName) {
			t.Fatalf("expected enable_workflow_v2=true to include %q, got %v", opName, v2Names)
		}
	}
}

func TestGitOpsCommitIncludeUntracked(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	repoDir := filepath.Join(app.Config().WorkspaceRoot, "w2repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir w2repo: %v", err)
	}

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("init\n"), 0o644); err != nil {
		t.Fatalf("write tracked.txt: %v", err)
	}
	runGit("add", "tracked.txt")
	runGit("commit", "-m", "initial")

	if err := os.WriteFile(filepath.Join(repoDir, "untracked.txt"), []byte("hello untracked\n"), 0o644); err != nil {
		t.Fatalf("write untracked.txt: %v", err)
	}

	var res map[string]any
	if text, isErr := schemaCall(t, app, "act", map[string]any{
		"name": "git_ops",
		"args": map[string]any{
			"action":            "commit",
			"repo_path":         "w2repo",
			"message":           "commit with untracked",
			"include_untracked": true,
		},
	}, &res); isErr {
		t.Fatalf("git_ops commit with include_untracked=true failed: %s", text)
	}
	if strings.TrimSpace(argutil.Str(res, "commit", "")) == "" {
		t.Fatalf("expected non-empty commit SHA, got %+v", res)
	}

	files := runGit("show", "--name-only", "--pretty=format:", "HEAD")
	if !strings.Contains(files, "untracked.txt") {
		t.Fatalf("expected untracked.txt to be committed in HEAD, got files: %q", files)
	}
	if status := runGit("status", "--porcelain"); status != "" {
		t.Fatalf("expected clean working tree after commit, got: %q", status)
	}
}
