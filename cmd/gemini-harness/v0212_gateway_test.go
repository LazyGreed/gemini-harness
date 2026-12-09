package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestV0212StructuredOutputDefaultAndOptIn(t *testing.T) {
	// Default config: structured_output=false
	cfgDefault := defaultConfig()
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

	// Opt-in config: structured_output=true
	cfgOn := defaultConfig()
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

	// Env var binding check
	envCfg, _, err := loadConfig(t.TempDir(), "", func(k string) string {
		if k == "GEMINI_HARNESS_STRUCTURED_OUTPUT" {
			return "true"
		}
		return ""
	})
	if err != nil || !envCfg.StructuredOutput {
		t.Fatalf("expected GEMINI_HARNESS_STRUCTURED_OUTPUT=true to set StructuredOutput, got %v, err=%v", envCfg.StructuredOutput, err)
	}
}

func TestV0212SessionHandoffCompactAndFallbacks(t *testing.T) {
	// 1. compactHandoffJobs caps terminal jobs at 5 while keeping all active jobs and compact fields only.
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
	compact := compactHandoffJobs(rows)
	if len(compact) != 8 { // 3 active + 5 terminal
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

	// 2. session_handoff git fallback across registered projects + clean LSP + compact offline CDP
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

	cfg := defaultConfig()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	cfg.CDPURL = "http://127.0.0.1:1" // guaranteed offline
	app := runtimeFixture(t, cfg)

	// Register alpha-repo project
	if _, err := app.workflow.Call(context.Background(), "project_manage", map[string]any{
		"action":    "upsert",
		"name":      "alpha-repo",
		"root_path": "alpha-repo",
	}); err != nil {
		t.Fatalf("project upsert: %v", err)
	}

	res, err := app.callSessionHandoff(context.Background(), "session_handoff", map[string]any{})
	if err != nil {
		t.Fatalf("callSessionHandoff: %v", err)
	}
	handoff := res.(map[string]any)

	// Git fallback should have discovered alpha-repo
	gitMap, ok := handoff["git"].(map[string]any)
	if !ok {
		t.Fatalf("expected git fallback map in handoff, got: %+v", handoff["git"])
	}
	projGit, ok := gitMap["projects"].([]map[string]any)
	if !ok || len(projGit) != 1 || projGit[0]["repo_path"] != "alpha-repo" {
		t.Fatalf("expected alpha-repo in git.projects fallback, got: %+v", gitMap)
	}

	// CDP offline should be compact {"connected": false} without verbose error
	cdpMap, ok := handoff["cdp"].(map[string]any)
	if !ok || cdpMap["connected"] != false {
		t.Fatalf("expected compact offline cdp {connected:false}, got: %+v", handoff["cdp"])
	}
	if _, hasErr := cdpMap["error"]; hasErr {
		t.Fatalf("expected no verbose error in offline cdp, got: %+v", cdpMap)
	}

	// LSP servers must omit unavailable & non-running entries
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

func TestV0212ModeAwareCatalogDescriptions(t *testing.T) {
	targets := []string{"shell_exec", "job_start", "v2_verify_stream", "v2_verify_integration"}
	sandboxOps := map[string]operation{}
	for _, op := range harnessCatalog(60, "sandbox") {
		sandboxOps[op.Name] = op
	}
	hostOps := map[string]operation{}
	for _, op := range harnessCatalog(60, "host") {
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

	sandboxCode := codeSignature("sandbox").Description
	hostCode := codeSignature("host").Description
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

func TestV0212PiExtensionsAutoLoadOnStartup(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".pi", "skills", "autoload-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: autoload-skill\ndescription: Loaded automatically at startup.\n---\n# Auto\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = "host"
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	app := runtimeFixture(t, cfg)

	st := app.piext.Status()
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

func TestV0212WorkspaceBootstrapLeanPiExtensions(t *testing.T) {
	ws := t.TempDir()
	skillDir := filepath.Join(ws, ".pi", "skills", "demo-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: demo-skill\ndescription: A very long multi-sentence description that should never appear in lean workspace_bootstrap output.\n---\n# Demo\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.WorkspaceRoot = ws
	cfg.ExecutionMode = "host"
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = true
	app := runtimeFixture(t, cfg)
	if _, err := app.callPiExt(context.Background(), "pi_extensions", map[string]any{"action": "reload"}); err != nil {
		t.Fatalf("pi_extensions reload: %v", err)
	}

	leanRes, err := app.callWorkflow(context.Background(), "workspace_bootstrap", map[string]any{"full": false})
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

	fullRes, err := app.callWorkflow(context.Background(), "workspace_bootstrap", map[string]any{"full": true})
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

func TestV0212JobControlResumeAdmissionAndBatchReadCounts(t *testing.T) {
	// 1. job_control has resume_admission write action and binds without job_id
	var jobCtrl operation
	found := false
	for _, op := range harnessCatalog(60) {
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
	if _, isRO, err := jobCtrl.bind(map[string]any{"action": "resume_admission"}); err != nil || isRO {
		t.Fatalf("expected job_control(action=resume_admission) to bind as write without job_id, isRO=%v err=%v", isRO, err)
	}

	// 2. batch_read returns succeeded_count, failed_count, and partial_ok
	ops := harnessCatalog(60)
	d := newDispatcher(ops, toolSignatures("compact", nil), map[string]callBackend{
		"compute": func(_ context.Context, _ string, args map[string]any) (any, error) {
			if args["path"] == "bad" {
				return map[string]any{"ok": false, "error": "not found"}, nil
			}
			return map[string]any{"ok": true, "path": args["path"]}, nil
		},
	}, nil, nil)

	// Partial success: 1 ok, 1 fail
	val, err := d.call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "bad"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read partial: %v", err)
	}
	resp := val.(batchResponse)
	if resp.OK || resp.SucceededCount != 1 || resp.FailedCount != 1 || !resp.PartialOK {
		t.Fatalf("unexpected partial batch_read response: %+v", resp)
	}

	// All success: 2 ok, 0 fail -> partial_ok=false
	val, err = d.call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good1"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good2"}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read all ok: %v", err)
	}
	resp = val.(batchResponse)
	if !resp.OK || resp.SucceededCount != 2 || resp.FailedCount != 0 || resp.PartialOK {
		t.Fatalf("unexpected all-ok batch_read response: %+v", resp)
	}
}
