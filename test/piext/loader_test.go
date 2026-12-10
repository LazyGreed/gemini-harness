package piext_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestAutoDiscoverAgentSettingsAndNPMPackages(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	nodeModules := filepath.Join(home, ".pi", "agent", "npm", "node_modules")

	// 1. Settings.json listing scoped (with @version) and unscoped npm Pi packages.
	testutil.WriteFile(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{
  "packages": [
    "npm:@acme/pi-ts-tool@1.2.3",
    { "source": "npm:pi-shim-tool" }
  ]
}`)

	// Scoped TypeScript package inside node_modules/ importing @earendil-works/pi-coding-agent and typebox.
	tsPkgDir := filepath.Join(nodeModules, "@acme", "pi-ts-tool")
	testutil.WriteFile(t, filepath.Join(tsPkgDir, "package.json"), `{
  "name": "@acme/pi-ts-tool",
  "type": "module",
  "pi": { "extensions": ["./dist/index.ts"] }
}`)
	testutil.WriteFile(t, filepath.Join(tsPkgDir, "dist", "index.ts"), `
import { CONFIG_DIR_NAME, defineTool, getAgentDir } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

interface Args { value: string }

export default function (pi: any) {
  pi.registerTool(defineTool({
    name: "acme_ts_echo",
    description: "TypeScript tool from node_modules",
    parameters: Type.Object({ value: Type.String(), opt: Type.Optional(Type.Number()) }),
    async execute(_id: string, params: Args) {
      return CONFIG_DIR_NAME + ":" + params.value + ":" + (getAgentDir().endsWith(".pi/agent") ? "agent" : "custom");
    },
  }));
}
`)

	// Unscoped package importing @earendil-works/pi-tui, pi-ai, pi-agent-core, and a relative helper.
	shimPkgDir := filepath.Join(nodeModules, "pi-shim-tool")
	testutil.WriteFile(t, filepath.Join(shimPkgDir, "package.json"), `{
  "name": "pi-shim-tool",
  "type": "module",
  "pi": { "extensions": ["./dist"] }
}`)
	testutil.WriteFile(t, filepath.Join(shimPkgDir, "dist", "helper.js"), `
export function formatLabel(text) { return "helper:" + text; }
`)
	testutil.WriteFile(t, filepath.Join(shimPkgDir, "dist", "index.js"), `
import { buildSessionContext, getAgentDir } from "@earendil-works/pi-coding-agent";
import { Box, Text, truncateToWidth } from "@earendil-works/pi-tui";
import { createAssistantMessageEventStream, isContextOverflow } from "@earendil-works/pi-ai";
import { streamSimple } from "@earendil-works/pi-ai/compat";
import { agentLoop } from "@earendil-works/pi-agent-core";
import { formatLabel } from "./helper.js";

export default function (pi) {
  const ctx = buildSessionContext([], null);
  const box = new Box();
  box.addChild(new Text("ok"));
  const stream = createAssistantMessageEventStream();
  pi.registerTool({
    name: "shim_check",
    description: "Verify Pi 1.8.0 shims and relative imports",
    async execute(_id, params) {
      return {
        label: formatLabel(truncateToWidth(params.text || "hello-world", 8)),
        hasAgentDir: Boolean(getAgentDir()),
        msgCount: ctx.messages.length,
        overflow: isContextOverflow(),
        hasStreamSimple: typeof streamSimple === "function",
        hasAgentLoop: typeof agentLoop === "function",
        hasStream: Boolean(stream),
      };
    },
  });
}
`)

	// Unlisted Pi package in node_modules (still discovered via pi.extensions fallback).
	unlistedDir := filepath.Join(nodeModules, "pi-unlisted")
	testutil.WriteFile(t, filepath.Join(unlistedDir, "package.json"), `{
  "name": "pi-unlisted",
  "type": "module",
  "pi": { "extensions": ["./index.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(unlistedDir, "index.js"), `
export default function (pi) {
  pi.registerTool({
    name: "unlisted_ping",
    async execute() { return "pong"; },
  });
}
`)

	// Non-Pi transitive npm dependency (must be ignored without warnings).
	depDir := filepath.Join(nodeModules, "plain-npm-dep")
	testutil.WriteFile(t, filepath.Join(depDir, "package.json"), `{
  "name": "plain-npm-dep",
  "main": "./index.js"
}`)
	testutil.WriteFile(t, filepath.Join(depDir, "index.js"), `module.exports = { helper: true };`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	status := m.Status()
	if len(status.Extensions) != 3 {
		t.Fatalf("expected 3 Pi extensions (ignoring plain-npm-dep), got %d: %+v", len(status.Extensions), status.Extensions)
	}
	for _, ext := range status.Extensions {
		if ext.Status != piext.StatusLoaded {
			t.Fatalf("extension %s failed to load: %s", ext.Name, ext.Error)
		}
	}

	out, err := m.CallTool(context.Background(), "acme_ts_echo", map[string]any{"value": "ok"})
	if err != nil {
		t.Fatalf("CallTool acme_ts_echo failed: %v", err)
	}
	if out != ".pi:ok:agent" {
		t.Fatalf("unexpected acme_ts_echo output: %#v", out)
	}

	shimOut, err := m.CallTool(context.Background(), "shim_check", map[string]any{"text": "abcdefghij"})
	if err != nil {
		t.Fatalf("CallTool shim_check failed: %v", err)
	}
	shimMap, ok := shimOut.(map[string]any)
	if !ok || shimMap["label"] != "helper:abcde..." || shimMap["hasAgentDir"] != true || shimMap["hasStreamSimple"] != true || shimMap["hasAgentLoop"] != true {
		t.Fatalf("unexpected shim_check output: %#v", shimOut)
	}

	pingOut, err := m.CallTool(context.Background(), "unlisted_ping", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool unlisted_ping failed: %v", err)
	}
	if pingOut != "pong" {
		t.Fatalf("unexpected unlisted_ping output: %#v", pingOut)
	}

	pkgs, err := m.ListPackages()
	if err != nil {
		t.Fatalf("ListPackages failed: %v", err)
	}
	if len(pkgs) != 3 {
		t.Fatalf("expected 3 global npm packages in ListPackages, got %d: %+v", len(pkgs), pkgs)
	}
	for _, pkg := range pkgs {
		if pkg.Scope != piext.PackageScopeGlobal || !pkg.ReadOnly || pkg.Kind != piext.PackageKindNPM {
			t.Fatalf("unexpected package metadata: %+v", pkg)
		}
	}
}

func TestExtensionPathsPackageJSONManifest(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()

	// Package using pi.extensions referenced directly via package.json path.
	pkgExtDir := filepath.Join(workspace, "ext-a")
	testutil.WriteFile(t, filepath.Join(pkgExtDir, "package.json"), `{
  "name": "pkg-a",
  "type": "module",
  "pi": { "extensions": ["./dist/entry.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(pkgExtDir, "dist", "entry.js"), `
export default function (pi) {
  pi.registerTool({ name: "pkg_a_tool", async execute() { return "from-pkg-a"; } });
}
`)

	// Package using "main" fallback referenced directly via package.json path.
	pkgMainDir := filepath.Join(workspace, "ext-b")
	testutil.WriteFile(t, filepath.Join(pkgMainDir, "package.json"), `{
  "name": "pkg-b",
  "type": "module",
  "main": "./index.js"
}`)
	testutil.WriteFile(t, filepath.Join(pkgMainDir, "index.js"), `
export default function (pi) {
  pi.registerTool({ name: "pkg_b_tool", async execute() { return "from-pkg-b"; } });
}
`)

	m, err := piext.New(piext.Config{
		WorkspaceRoot: workspace,
		HomeDir:       home,
		ExtensionPaths: []string{
			filepath.Join(pkgExtDir, "package.json"),
			filepath.Join(pkgMainDir, "package.json"),
		},
		StartTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	status := m.Status()
	if len(status.Extensions) != 2 {
		t.Fatalf("expected 2 extensions from package.json paths, got %+v", status.Extensions)
	}
	for _, ext := range status.Extensions {
		if ext.Status != piext.StatusLoaded {
			t.Fatalf("extension %s failed to load: %s", ext.Name, ext.Error)
		}
	}

	outA, err := m.CallTool(context.Background(), "pkg_a_tool", map[string]any{})
	if err != nil || outA != "from-pkg-a" {
		t.Fatalf("unexpected pkg_a_tool result: %#v, err=%v", outA, err)
	}
	outB, err := m.CallTool(context.Background(), "pkg_b_tool", map[string]any{})
	if err != nil || outB != "from-pkg-b" {
		t.Fatalf("unexpected pkg_b_tool result: %#v, err=%v", outB, err)
	}
}

func TestRuntimePrefersBunAndNodeFallbackHandlesNodeModulesTS(t *testing.T) {
	bunPath, bunErr := exec.LookPath("bun")
	nodePath, nodeErr := exec.LookPath("node")
	if bunErr != nil && nodeErr != nil {
		t.Skip("bun or node required")
	}

	workspace := t.TempDir()
	home := t.TempDir()
	tsEntry := filepath.Join(workspace, "node_modules", "@scope", "ts-ext", "index.ts")
	testutil.WriteFile(t, filepath.Join(workspace, "node_modules", "@scope", "ts-ext", "package.json"), `{
  "name": "@scope/ts-ext",
  "type": "module",
  "pi": { "extensions": ["./index.ts"] }
}`)
	testutil.WriteFile(t, tsEntry, `
import { defineTool } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

export default function (pi: any) {
  pi.registerTool(defineTool({
    name: "nm_ts_tool",
    parameters: Type.Object({ msg: Type.String() }),
    async execute(_id: string, params: { msg: string }): Promise<string> {
      return "nm-ts:" + params.msg;
    },
  }));
}
`)

	if bunErr == nil {
		m, err := piext.New(piext.Config{
			WorkspaceRoot:  workspace,
			HomeDir:        home,
			ExtensionPaths: []string{filepath.Join(workspace, "node_modules", "@scope", "ts-ext", "package.json")},
			StartTimeout:   20 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		if err := m.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
		st := m.Status()
		if !strings.HasPrefix(st.Runtime, "bun:") || !strings.Contains(st.Runtime, bunPath) {
			t.Fatalf("expected bun runtime to be preferred, got %q", st.Runtime)
		}
		out, err := m.CallTool(context.Background(), "nm_ts_tool", map[string]any{"msg": "bun"})
		if err != nil || out != "nm-ts:bun" {
			t.Fatalf("bun execution failed: out=%#v err=%v", out, err)
		}
	}

	if nodeErr == nil {
		m, err := piext.New(piext.Config{
			WorkspaceRoot:  workspace,
			HomeDir:        home,
			NodePath:       nodePath,
			ExtensionPaths: []string{filepath.Join(workspace, "node_modules", "@scope", "ts-ext", "package.json")},
			StartTimeout:   20 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		if err := m.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
		st := m.Status()
		if !strings.HasPrefix(st.Runtime, "node:") {
			t.Fatalf("expected explicit node runtime, got %q", st.Runtime)
		}
		if len(st.Extensions) != 1 || st.Extensions[0].Status != piext.StatusLoaded {
			t.Fatalf("expected node fallback to load node_modules .ts extension cleanly, got %+v", st.Extensions)
		}
		out, err := m.CallTool(context.Background(), "nm_ts_tool", map[string]any{"msg": "node"})
		if err != nil || out != "nm-ts:node" {
			t.Fatalf("node execution failed: out=%#v err=%v", out, err)
		}
	}
}

func TestHostInstalledPiPackagesLoadCleanly(t *testing.T) {
	requireRuntime(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no user home directory")
	}
	npmRoot := filepath.Join(home, ".pi", "agent", "npm", "node_modules")
	targets := []string{
		"@narumitw/pi-lsp",
		"pi-blackhole",
		"pi-web-access",
	}
	var manifestPaths []string
	for _, pkg := range targets {
		mp := filepath.Join(npmRoot, filepath.FromSlash(pkg), "package.json")
		if _, err := os.Stat(mp); err != nil {
			t.Skipf("host Pi package %s not installed at %s", pkg, mp)
		}
		manifestPaths = append(manifestPaths, mp)
	}

	workspace := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, "sample.py"), "x = 1\n")
	isolatedHome := t.TempDir()
	m, err := piext.New(piext.Config{
		WorkspaceRoot:  workspace,
		HomeDir:        isolatedHome,
		ExtensionPaths: manifestPaths,
		StartTimeout:   20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	st := m.Status()
	if len(st.Extensions) != len(targets) {
		t.Fatalf("expected %d loaded host packages, got %d: %+v", len(targets), len(st.Extensions), st.Extensions)
	}
	for _, ext := range st.Extensions {
		if ext.Status == piext.StatusSkipped {
			t.Logf("SKIPPED %s (%s): %s", ext.Name, ext.Category, ext.SkipReason)
			continue
		}
		if ext.Status != piext.StatusLoaded {
			t.Fatalf("real Pi package %s failed to load: %s", ext.Name, ext.Error)
		}
		var toolNames []string
		for _, tl := range ext.Tools {
			toolNames = append(toolNames, tl.Name)
		}
		t.Logf("LOADED %s: tools=%v commands=%d hooks=%v", ext.Name, toolNames, len(ext.Commands), ext.Hooks)
	}
	if len(st.Tools) == 0 {
		t.Fatalf("expected real Pi packages to register tools, got none")
	}

	// Verify functional tool invocation on the real loaded Pi packages.
	// Passing sample.py exercises pi-lsp's runner path that calls ctx.ui.setStatus().
	if _, err := m.CallTool(context.Background(), "lsp_diagnostics", map[string]any{"paths": []string{"sample.py"}}); err != nil {
		if strings.Contains(err.Error(), "setStatus") || strings.Contains(err.Error(), "is not a function") {
			t.Fatalf("CallTool lsp_diagnostics crashed on missing UI shim: %v", err)
		}
		if _, ruffErr := exec.LookPath("ruff"); ruffErr == nil {
			t.Fatalf("CallTool lsp_diagnostics failed with ruff available: %v", err)
		}
		t.Logf("lsp_diagnostics non-UI error without ruff: %v", err)
	}
	hasTool := func(name string) bool {
		for _, tl := range st.Tools {
			if tl.Name == name {
				return true
			}
		}
		return false
	}
	if hasTool("recall") {
		if _, err := m.CallTool(context.Background(), "recall", map[string]any{"query": "test"}); err != nil {
			t.Fatalf("CallTool recall failed: %v", err)
		}
	}
	if hasTool("get_search_content") {
		if _, err := m.CallTool(context.Background(), "get_search_content", map[string]any{"responseId": "nonexistent"}); err != nil {
			t.Fatalf("CallTool get_search_content failed: %v", err)
		}
	}

	// Also verify Node 26 fallback loads all 3 real Pi packages cleanly.
	if nodePath, err := exec.LookPath("node"); err == nil {
		mNode, err := piext.New(piext.Config{
			WorkspaceRoot:  workspace,
			HomeDir:        isolatedHome,
			NodePath:       nodePath,
			ExtensionPaths: manifestPaths,
			StartTimeout:   20 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mNode.Close() })
		if err := mNode.Reload(context.Background()); err != nil {
			t.Fatalf("Node Reload failed: %v", err)
		}
		nodeSt := mNode.Status()
		for _, ext := range nodeSt.Extensions {
			if ext.Status == piext.StatusSkipped {
				continue
			}
			if ext.Status != piext.StatusLoaded {
				t.Fatalf("real Pi package %s failed under Node fallback: %s", ext.Name, ext.Error)
			}
		}
	}
}

func TestHeadlessExtensionUIContextNoOps(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()

	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "ui-shim-check.mjs"), `
import { getSettingsListTheme, parseFrontmatter } from "@earendil-works/pi-coding-agent";

export default function (pi) {
  pi.registerTool({
    name: "ui_shim_probe",
    description: "Exercise Pi 1.8.0 ExtensionUIContext headless no-ops",
    async execute(_id, _params, _signal, _onUpdate, ctx) {
      ctx.ui.setStatus("lsp", "ruff diagnostics");
      ctx.ui.setWidget("w1", ["line1"]);
      ctx.ui.setWorkingMessage("working...");
      ctx.ui.setTitle("title");
      ctx.ui.setFooter(undefined);
      ctx.ui.setHeader(undefined);
      ctx.ui.setEditorText("draft");
      ctx.ui.pasteToEditor("more");
      ctx.ui.addAutocompleteProvider(() => ({}));
      ctx.ui.setEditorComponent(undefined);
      ctx.ui.setToolsExpanded(true);
      ctx.ui.rerenderMessage(123);
      ctx.ui.refreshTranscript(["blk-1"]);
      const unsub = ctx.ui.onTerminalInput(() => {});
      if (typeof unsub === "function") unsub();
      await ctx.ui.notify("hello", "info");

      const confirmRes = await ctx.ui.confirm("Confirm", "Proceed?");
      const selectRes = await ctx.ui.select("Select", ["a", "b"]);
      const inputRes = await ctx.ui.input("Input", "placeholder");
      const editorRes = await ctx.ui.editor("Editor", "prefill");
      const customRes = await ctx.ui.custom(() => ({}));
      const allThemes = await ctx.ui.getAllThemes();
      const gotTheme = await ctx.ui.getTheme("dark");
      const setThemeRes = await ctx.ui.setTheme("dark");
      ctx.ui.setStatus("lsp", undefined);

      const parsed = parseFrontmatter("---\nname: demo\ndescription: >-\n  Hello\n  world\n---\nBody");

      return {
        hasUI: ctx.hasUI,
        editorText: ctx.ui.getEditorText(),
        editorComponent: ctx.ui.getEditorComponent() === undefined,
        toolsExpanded: ctx.ui.getToolsExpanded(),
        linkClicks: ctx.ui.getLinkClicksAvailable(),
        unsubCallable: typeof unsub === "function",
        confirmRes,
        selectUndefined: selectRes === undefined,
        inputUndefined: inputRes === undefined,
        editorUndefined: editorRes === undefined,
        customUndefined: customRes === undefined,
        themeFg: ctx.ui.theme.fg("accent", "ok"),
        themeBold: ctx.ui.theme.bold("ok"),
        themeFallback: ctx.ui.theme.customStyle("ok"),
        allThemesEmpty: Array.isArray(allThemes) && allThemes.length === 0,
        gotThemeUndefined: gotTheme === undefined,
        setThemeSuccess: setThemeRes && setThemeRes.success === false,
        settingsThemeObj: typeof getSettingsListTheme() === "object",
        parsedDesc: parsed.frontmatter.description,
      };
    },
  });
}
`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	out, err := m.CallTool(context.Background(), "ui_shim_probe", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool ui_shim_probe failed: %v", err)
	}
	res, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %#v", out)
	}
	expected := map[string]any{
		"hasUI":             false,
		"editorText":        "",
		"editorComponent":   true,
		"toolsExpanded":     false,
		"linkClicks":        false,
		"unsubCallable":     true,
		"confirmRes":        false,
		"selectUndefined":   true,
		"inputUndefined":    true,
		"editorUndefined":   true,
		"customUndefined":   true,
		"themeFg":           "ok",
		"themeBold":         "ok",
		"themeFallback":     "ok",
		"allThemesEmpty":    true,
		"gotThemeUndefined": true,
		"setThemeSuccess":   true,
		"settingsThemeObj":  true,
		"parsedDesc":        "Hello world",
	}
	for k, want := range expected {
		if res[k] != want {
			t.Fatalf("ui_shim_probe[%s] = %#v, want %#v (full: %#v)", k, res[k], want, res)
		}
	}
}
