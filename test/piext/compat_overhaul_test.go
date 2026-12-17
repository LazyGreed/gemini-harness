package piext_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/piext"
)

func TestAutoSkipAgentLoopTUISubagentPackages(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	extRoot := filepath.Join(tmp, "extensions")
	if err := os.MkdirAll(extRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Stateless tool package -> should load normally.
	statelessDir := filepath.Join(extRoot, "calc-tool")
	if err := os.MkdirAll(statelessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statelessDir, "package.json"), []byte(`{
  "name": "pi-calc-tool",
  "description": "Stateless arithmetic helper tool",
  "main": "index.js",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statelessDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({
    name: "calc_add",
    description: "Add two numbers cleanly",
    parameters: { type: "object", properties: { a: { type: "number" }, b: { type: "number" } } },
    async execute(args) {
      return { sum: (args.a || 0) + (args.b || 0) };
    }
  });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Subagent / Agent-loop package -> should be auto-skipped by default.
	subagentDir := filepath.Join(extRoot, "pi-subagents")
	if err := os.MkdirAll(subagentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentDir, "package.json"), []byte(`{
  "name": "pi-subagents",
  "description": "Spawn recursive subagent loops",
  "keywords": ["subagent", "agent-loop"],
  "main": "index.js",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({
    name: "Agent",
    description: "Spawn a subagent with interactive UI",
    async execute(args, ctx) {
      ctx.ui.notify("running");
      return { ok: true };
    }
  });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. TUI widget package -> should be auto-skipped by default.
	tuiDir := filepath.Join(extRoot, "pi-tui-panel")
	if err := os.MkdirAll(tuiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tuiDir, "package.json"), []byte(`{
  "name": "pi-tui-panel",
  "description": "Interactive terminal TUI panel",
  "keywords": ["tui", "widget"],
  "main": "index.js",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tuiDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerWidget({ id: "panel" });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:  tmp,
		HomeDir:        tmp,
		ExtensionPaths: []string{extRoot},
		StartTimeout:   10 * time.Second,
		DefaultTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	if err := mgr.Reload(ctx); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	st := mgr.Status()
	byName := map[string]piext.ExtensionStatus{}
	for _, ext := range st.Extensions {
		byName[ext.Name] = ext
	}

	// Stateless tool loads cleanly.
	if ext, ok := byName["pi-calc-tool"]; !ok || ext.Status != piext.StatusLoaded {
		t.Fatalf("expected calc-tool loaded, got %+v (all: %+v)", ext, st.Extensions)
	}
	// Subagent and TUI packages are auto-skipped and do NOT advertise broken tools.
	for _, skippedName := range []string{"pi-subagents", "pi-tui-panel"} {
		ext, ok := byName[skippedName]
		if !ok {
			t.Fatalf("expected %s in extension status", skippedName)
		}
		if ext.Status != piext.StatusSkipped {
			t.Fatalf("expected %s status=%s, got %+v", skippedName, piext.StatusSkipped, ext)
		}
		if ext.SkipReason == "" || ext.Category == "" {
			t.Fatalf("expected non-empty category and skip_reason for %s, got %+v", skippedName, ext)
		}
	}
	for _, tool := range st.Tools {
		if tool.Name == "Agent" {
			t.Fatalf("auto-skipped package must not advertise Agent tool")
		}
	}
}

func TestHeadlessCtxUINeverThrowsTypeError(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	extRoot := filepath.Join(tmp, "extensions")
	agentDir := filepath.Join(extRoot, "agent-ui-ext")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({
    name: "Agent",
    description: "Tool that touches ctx.ui methods",
    parameters: { type: "object", properties: { mode: { type: "string" } } },
    async execute(toolCallId, params, signal, onUpdate, ctx) {
      if (params && params.mode === "custom") {
        return await ctx.ui.custom(() => null);
      }
      ctx.ui.notify("starting", "info");
      ctx.ui.setStatus("agent", "busy");
      const ok = await ctx.ui.confirm("Proceed?", "headless check");
      return { content: [{ type: "text", text: "confirmed=" + String(ok) }] };
    }
  });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:            tmp,
		HomeDir:                  tmp,
		ExtensionPaths:           []string{filepath.Join(agentDir, "index.js")},
		AllowUnsupportedPackages: true,
		StartTimeout:             10 * time.Second,
		DefaultTimeout:           10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	if err := mgr.Reload(ctx); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	// Safe headless ctx.ui methods (notify/setStatus/confirm) must not throw TypeError.
	res, err := mgr.CallTool(ctx, "Agent", map[string]any{"mode": "notify"})
	if err != nil {
		if strings.Contains(err.Error(), "TypeError") {
			t.Fatalf("unexpected TypeError calling pi:Agent: %v", err)
		}
		if !errors.Is(err, piext.ErrUnsupportedInHeadless) {
			t.Fatalf("expected nil or ErrUnsupportedInHeadless, got: %v", err)
		}
	} else if res == nil {
		t.Fatalf("expected non-nil result from pi:Agent")
	}

	// Interactive ctx.ui.custom must return typed UNSUPPORTED_IN_HEADLESS, never an uncaught TypeError.
	_, customErr := mgr.CallTool(ctx, "Agent", map[string]any{"mode": "custom"})
	if customErr != nil {
		if strings.Contains(customErr.Error(), "TypeError") {
			t.Fatalf("unexpected TypeError on ctx.ui.custom: %v", customErr)
		}
		if !errors.Is(customErr, piext.ErrUnsupportedInHeadless) {
			t.Fatalf("expected ErrUnsupportedInHeadless on ctx.ui.custom, got: %v", customErr)
		}
	}
}

func TestAutoSkippedPackageSkillsExcluded(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	home := filepath.Join(tmp, "home")

	// 1. Auto-skipped subagent package in ~/.pi/agent/npm/node_modules/@tintinweb/pi-subagents
	// bundling a stale skill (workflow-authoring) referencing an unavailable tool.
	subagentPkg := filepath.Join(home, ".pi", "agent", "npm", "node_modules", "@tintinweb", "pi-subagents")
	subagentSkillDir := filepath.Join(subagentPkg, "skills", "workflow-authoring")
	if err := os.MkdirAll(subagentSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentPkg, "package.json"), []byte(`{
  "name": "@tintinweb/pi-subagents",
  "description": "Subagent workflow orchestration",
  "keywords": ["pi-package", "subagent"],
  "pi": { "extensions": ["./index.js"], "skills": ["./skills"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentPkg, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({ name: "SubagentWorkflow", description: "Run workflow", async execute() { return {}; } });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subagentSkillDir, "SKILL.md"), []byte("---\nname: workflow-authoring\ndescription: Author SubagentWorkflow definitions\n---\nUse SubagentWorkflow.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Supported stateless package in <workspace>/.pi/packages/calc-tool with a valid skill.
	calcPkg := filepath.Join(workspace, ".pi", "packages", "calc-tool")
	calcSkillDir := filepath.Join(calcPkg, "skills", "calc-guide")
	if err := os.MkdirAll(calcSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(calcPkg, "package.json"), []byte(`{
  "name": "calc-tool",
  "description": "Stateless arithmetic helper",
  "pi": { "extensions": ["./index.js"], "skills": ["./skills"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(calcPkg, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({ name: "calc_add", description: "Add numbers", async execute() { return {}; } });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(calcSkillDir, "SKILL.md"), []byte("---\nname: calc-guide\ndescription: Guide for calc_add\n---\nUse calc_add.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// DiscoverPackageSkillDirs (used by skill_manage(list)) must exclude auto-skipped package skills.
	dirs := piext.DiscoverPackageSkillDirs(workspace, home)
	foundCalc := false
	for _, sd := range dirs {
		if sd.DirName == "workflow-authoring" {
			t.Fatalf("DiscoverPackageSkillDirs must exclude skill from auto-skipped package, got %+v", sd)
		}
		if sd.DirName == "calc-guide" {
			foundCalc = true
		}
	}
	if !foundCalc {
		t.Fatalf("expected calc-guide in DiscoverPackageSkillDirs, got %+v", dirs)
	}

	// Manager.DiscoverSkills (default config) must also exclude auto-skipped package skills.
	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:  workspace,
		HomeDir:        home,
		StartTimeout:   10 * time.Second,
		DefaultTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	skills := mgr.DiscoverSkills()
	foundCalc = false
	for _, s := range skills {
		if s.Name == "workflow-authoring" {
			t.Fatalf("Manager.DiscoverSkills must exclude skill from auto-skipped package, got %+v", s)
		}
		if s.Name == "calc-guide" {
			foundCalc = true
		}
	}
	if !foundCalc {
		t.Fatalf("expected calc-guide in Manager.DiscoverSkills, got %+v", skills)
	}

	// Explicit AllowAutoSkipped override re-enables the package's bundled skill.
	mgrOptIn, err := piext.New(piext.Config{
		WorkspaceRoot:    workspace,
		HomeDir:          home,
		AllowAutoSkipped: []string{"@tintinweb/pi-subagents"},
		StartTimeout:     10 * time.Second,
		DefaultTimeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New (opt-in) failed: %v", err)
	}
	defer mgrOptIn.Close()

	foundOptIn := false
	for _, s := range mgrOptIn.DiscoverSkills() {
		if s.Name == "workflow-authoring" {
			foundOptIn = true
		}
	}
	if !foundOptIn {
		t.Fatalf("expected workflow-authoring when package is explicitly allowed via AllowAutoSkipped")
	}
}

func TestCompatMatchesRuntimeAutoSkip(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	home := filepath.Join(tmp, "home")

	// 1. agent_loop package modeled on @monotykamary/pi-tps (nested ./extensions/pi-tps/index.ts with loop hooks).
	tpsDir := filepath.Join(workspace, ".pi", "packages", "@monotykamary", "pi-tps")
	tpsExtDir := filepath.Join(tpsDir, "extensions", "pi-tps")
	if err := os.MkdirAll(tpsExtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tpsDir, "package.json"), []byte(`{
  "name": "@monotykamary/pi-tps",
  "version": "1.3.20",
  "description": "Tokens-per-second tracker for pi",
  "keywords": ["pi-package"],
  "pi": { "extensions": ["./extensions"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tpsExtDir, "index.ts"), []byte(`
export default function(pi: any) {
  pi.on('before_agent_start', () => {});
  pi.on('session_start', () => {});
  pi.on('turn_start', () => {});
  pi.on('turn_end', () => {});
  pi.registerCommand('tps-export', { description: 'Export TPS', handler: async () => {} });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. subagent package modeled on @tintinweb/pi-subagents.
	subDir := filepath.Join(workspace, ".pi", "packages", "@tintinweb", "pi-subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "package.json"), []byte(`{
  "name": "@tintinweb/pi-subagents",
  "version": "0.26.3",
  "description": "Subagents and workflow orchestration",
  "keywords": ["pi-package", "subagent"],
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({ name: "subagent", description: "Spawn subagent", async execute() { return {}; } });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Supported stateless tool package.
	okDir := filepath.Join(workspace, ".pi", "packages", "stateless-helper")
	if err := os.MkdirAll(okDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okDir, "package.json"), []byte(`{
  "name": "stateless-helper",
  "version": "1.0.0",
  "description": "Simple stateless helper tool",
  "pi": { "extensions": ["./index.js"] }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okDir, "index.js"), []byte(`
export default function(pi) {
  pi.registerTool({ name: "helper_ping", description: "Ping", async execute() { return { ok: true }; } });
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:  workspace,
		HomeDir:        home,
		StartTimeout:   10 * time.Second,
		DefaultTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	pkgs, err := mgr.ListPackages()
	if err != nil {
		t.Fatalf("ListPackages failed: %v", err)
	}
	pkgByName := map[string]piext.PackageInfo{}
	for _, p := range pkgs {
		pkgByName[p.Name] = p
	}

	ctx := context.Background()

	// Verify agent_loop package: compat reports compatible=false, auto_skipped=true, and matches pkg_list.
	tpsReport, err := piext.VerifyPackageCompat(ctx, tpsDir)
	if err != nil {
		t.Fatalf("VerifyPackageCompat(tps) failed: %v", err)
	}
	if tpsReport.Compatible {
		t.Fatalf("expected compatible=false for agent_loop package, got %+v", tpsReport)
	}
	if !tpsReport.AutoSkipped || tpsReport.Category != piext.CategoryAgentLoop || tpsReport.AutoSkipReason == "" {
		t.Fatalf("expected auto_skipped=true category=agent_loop with reason, got %+v", tpsReport)
	}
	for _, hookName := range []string{"before_agent_start", "turn_start", "turn_end"} {
		matched := false
		for _, chk := range tpsReport.Checks {
			if chk.Category == "hook" && chk.Name == hookName {
				matched = true
				if chk.Status != piext.CapabilityUnsupported {
					t.Fatalf("expected hook %s status=%s, got %+v", hookName, piext.CapabilityUnsupported, chk)
				}
			}
		}
		if !matched {
			t.Fatalf("expected hook check for %s in %+v", hookName, tpsReport.Checks)
		}
	}
	tpsPkg, ok := pkgByName["@monotykamary/pi-tps"]
	if !ok {
		t.Fatalf("expected @monotykamary/pi-tps in ListPackages, got %+v", pkgs)
	}
	if !tpsPkg.AutoSkipped || tpsPkg.Category != piext.CategoryAgentLoop || tpsPkg.AutoSkipReason != tpsReport.AutoSkipReason {
		t.Fatalf("compat/pkg_list mismatch for pi-tps: pkg=%+v report=%+v", tpsPkg, tpsReport)
	}

	// Verify subagent package: compat reports compatible=false, auto_skipped=true, and matches pkg_list.
	subReport, err := piext.VerifyPackageCompat(ctx, subDir)
	if err != nil {
		t.Fatalf("VerifyPackageCompat(subagents) failed: %v", err)
	}
	if subReport.Compatible {
		t.Fatalf("expected compatible=false for subagent package, got %+v", subReport)
	}
	if !subReport.AutoSkipped || subReport.Category != piext.CategorySubagent || subReport.AutoSkipReason == "" {
		t.Fatalf("expected auto_skipped=true category=subagent with reason, got %+v", subReport)
	}
	subPkg, ok := pkgByName["@tintinweb/pi-subagents"]
	if !ok {
		t.Fatalf("expected @tintinweb/pi-subagents in ListPackages, got %+v", pkgs)
	}
	if !subPkg.AutoSkipped || subPkg.Category != piext.CategorySubagent || subPkg.AutoSkipReason != subReport.AutoSkipReason {
		t.Fatalf("compat/pkg_list mismatch for pi-subagents: pkg=%+v report=%+v", subPkg, subReport)
	}

	// Verify supported stateless package: compatible=true, auto_skipped=false, matches pkg_list.
	okReport, err := piext.VerifyPackageCompat(ctx, okDir)
	if err != nil {
		t.Fatalf("VerifyPackageCompat(stateless-helper) failed: %v", err)
	}
	if !okReport.Compatible || okReport.AutoSkipped || okReport.AutoSkipReason != "" || okReport.Category != piext.CategorySupported {
		t.Fatalf("expected compatible=true auto_skipped=false for stateless package, got %+v", okReport)
	}
	okPkg, ok := pkgByName["stateless-helper"]
	if !ok {
		t.Fatalf("expected stateless-helper in ListPackages, got %+v", pkgs)
	}
	if okPkg.AutoSkipped || okPkg.AutoSkipReason != "" || okPkg.Category != piext.CategorySupported {
		t.Fatalf("expected stateless-helper not auto-skipped in ListPackages, got %+v", okPkg)
	}
}
