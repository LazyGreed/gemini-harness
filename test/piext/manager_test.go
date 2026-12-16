package piext_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func requireRuntime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		if _, err := exec.LookPath("bun"); err != nil {
			t.Skip("node or bun is required for Pi extension host tests")
		}
	}
}

func newTestManager(t *testing.T, workspace, home string, perms piext.Permissions) *piext.Manager {
	t.Helper()
	m, err := piext.New(piext.Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      piext.ExecutionHost,
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestTier1ToolCommandAndExec(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(home, ".pi", "agent", "extensions", "echo.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "echo",
      description: "Echo a message",
      parameters: { type: "object", properties: { msg: { type: "string" } } },
      async execute(toolCallId, params) { return "echo:" + params.msg; },
    });
    pi.registerTool({
      name: "run",
      description: "Run a command through pi.exec",
      parameters: { type: "object", properties: {} },
      async execute() {
        const result = await pi.exec("printf", ["exec-ok"]);
        return result.stdout;
      },
    });
    pi.registerCommand({
      name: "greet",
      description: "Greet a caller",
      handler(args) { return { hello: args.name || "world" }; },
    });
  },
};
`)
	perms := piext.Permissions{FS: true, Network: false, Exec: true, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 || status.Extensions[0].Status != piext.StatusLoaded {
		t.Fatalf("unexpected extension status: %+v", status.Extensions)
	}
	if len(status.Tools) != 2 || len(status.Commands) != 1 {
		t.Fatalf("unexpected Tier 1 surface: %+v", status)
	}

	output, err := m.CallTool(context.Background(), "echo", map[string]any{"msg": "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if output != "echo:hi" {
		t.Fatalf("unexpected tool output: %#v", output)
	}

	execOutput, err := m.CallTool(context.Background(), "run", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if execOutput != "exec-ok" {
		t.Fatalf("unexpected pi.exec output: %#v", execOutput)
	}

	commandOutput, err := m.CallCommand(context.Background(), "greet", map[string]any{"name": "felix"})
	if err != nil {
		t.Fatal(err)
	}
	commandMap, ok := commandOutput.(map[string]any)
	if !ok || commandMap["hello"] != "felix" {
		t.Fatalf("unexpected command output: %#v", commandOutput)
	}
}

func TestTier1PackageManifestDiscoveryAndTypeScript(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	packageDir := filepath.Join(home, ".pi", "agent", "packages", "manifest-pkg")
	testutil.WriteFile(t, filepath.Join(packageDir, "package.json"), `{
  "name": "manifest-ext",
  "pi": {
    "extensions": ["dist/index.ts"],
    "permissions": {"fs": true, "exec": true, "network": false, "tool_override": false}
  }
}`)
	testutil.WriteFile(t, filepath.Join(packageDir, "dist", "index.ts"), `
interface Payload { msg: string }
export default function (pi: any) {
  const suffix: string = "ts";
  pi.registerTool({
    name: "ts_echo",
    async execute(_id: string, params: Payload): Promise<string> {
      return params.msg + ":" + suffix;
    },
  });
}
`)
	perms := piext.Permissions{FS: true, ToolOverride: true}
	m, err := piext.New(piext.Config{
		WorkspaceRoot:            workspace,
		HomeDir:                  home,
		DefaultPermissions:       &perms,
		AllowUnsupportedPackages: true,
		Logf:                     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 {
		t.Fatalf("expected one manifest extension, got %+v", status.Extensions)
	}
	ext := status.Extensions[0]
	if ext.Name != "manifest-ext" || ext.Source != "package" || ext.Permissions.Exec || ext.Permissions.ToolOverride {
		t.Fatalf("manifest metadata not applied safely (expected exec=false, tool_override=false): %+v", ext)
	}
	output, err := m.CallTool(context.Background(), "ts_echo", map[string]any{"msg": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if output != "hello:ts" {
		t.Fatalf("unexpected TypeScript tool output: %#v", output)
	}
}

func TestTier2ToolCallBlockMutateAndResultRedact(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "guard.js"), `
export default function (pi) {
  pi.on("tool_call", async (event) => {
    if (event.args && event.args.block === true) {
      return { block: true, reason: "blocked-by-test" };
    }
    if (event.args && event.args.mutate === true) {
      return { args: { ...event.args, msg: "mutated" } };
    }
    return undefined;
  });
  pi.on("tool_result", async (event) => {
    if (typeof event.result === "string" && event.result.includes("secret")) {
      return { result: event.result.split("secret").join("***") };
    }
    return undefined;
  });
  pi.on("tool_execution_start", async () => undefined);
  pi.on("tool_execution_end", async () => undefined);
}
`)
	perms := piext.Permissions{FS: true, Network: false, Exec: false, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 || status.Extensions[0].Status != piext.StatusLoaded {
		t.Fatalf("unexpected extension status: %+v", status.Extensions)
	}
	hooks := strings.Join(status.Extensions[0].Hooks, ",")
	if !strings.Contains(hooks, "tool_call") || !strings.Contains(hooks, "tool_result") {
		t.Fatalf("expected Tier 2 hooks, got %q", hooks)
	}

	blocked, err := m.InterceptToolCall(context.Background(), "shell_exec", map[string]any{"block": true})
	if err != nil {
		t.Fatal(err)
	}
	if !blocked.Block || blocked.Reason != "blocked-by-test" {
		t.Fatalf("expected block decision, got %+v", blocked)
	}

	original := map[string]any{"mutate": true, "msg": "original"}
	mutated, err := m.InterceptToolCall(context.Background(), "shell_exec", original)
	if err != nil {
		t.Fatal(err)
	}
	if mutated.Block || mutated.Args["msg"] != "mutated" {
		t.Fatalf("expected mutated args, got %+v", mutated)
	}
	if original["msg"] != "original" {
		t.Fatalf("interceptor mutated caller args: %+v", original)
	}

	result, err := m.ProcessToolResult(context.Background(), "file_read", "token=secret")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Modified || result.Result != "token=***" {
		t.Fatalf("expected redacted result, got %+v", result)
	}
}

func TestHotReloadReplacesExtension(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	entry := filepath.Join(home, ".pi", "agent", "extensions", "version.js")
	writeVersion := func(version string) {
		testutil.WriteFile(t, entry, `
export default function (pi) {
  pi.registerTool({
    name: "version",
    async execute() { return "`+version+`"; },
  });
}
`)
	}
	writeVersion("v1")
	perms := piext.Permissions{FS: true, ToolOverride: true}
	m, err := piext.New(piext.Config{
		WorkspaceRoot:            workspace,
		HomeDir:                  home,
		DefaultPermissions:       &perms,
		AllowUnsupportedPackages: true,
		Logf:                     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	output, err := m.CallTool(context.Background(), "version", nil)
	if err != nil || output != "v1" {
		t.Fatalf("unexpected first version: %#v, %v", output, err)
	}

	writeVersion("v2")
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	output, err = m.CallTool(context.Background(), "version", nil)
	if err != nil || output != "v2" {
		t.Fatalf("unexpected reloaded version: %#v, %v", output, err)
	}
	if got := m.Status().Reloads; got != 2 {
		t.Fatalf("expected 2 reloads, got %d", got)
	}
}

func TestTier3HooksAndUiRejectedCleanly(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "tier3.js"), `
export default function (pi) {
  pi.on("context", () => { throw new Error("context hook must never run"); });
  pi.on("model_select", () => { throw new Error("model_select hook must never run"); });
  pi.on("compaction", () => { throw new Error("compaction hook must never run"); });
  pi.registerTuiComponent({});
  pi.registerEntryRenderer({});
}
`)
	perms := piext.Permissions{FS: true, ToolOverride: true}
	m, err := piext.New(piext.Config{
		WorkspaceRoot:            workspace,
		HomeDir:                  home,
		DefaultPermissions:       &perms,
		AllowUnsupportedPackages: true,
		Logf:                     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 || status.Extensions[0].Status != piext.StatusLoaded {
		t.Fatalf("Tier 3 extension should stay loaded: %+v", status.Extensions)
	}
	tier3 := 0
	for _, warning := range status.Extensions[0].Warnings {
		if warning.Tier == 3 {
			tier3++
		}
	}
	if tier3 < 3 {
		t.Fatalf("expected Tier 3 warnings, got %+v", status.Extensions[0].Warnings)
	}

	_, err = m.RunHook(context.Background(), "context", nil)
	if !errors.Is(err, piext.ErrTier3) {
		t.Fatalf("expected ErrTier3 from RunHook, got %v", err)
	}
	_, err = m.EmitLifecycle(context.Background(), "model_select", nil)
	if !errors.Is(err, piext.ErrTier3) {
		t.Fatalf("expected ErrTier3 from EmitLifecycle, got %v", err)
	}
}

func TestPermissionsGateToolOverrideAndExec(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(home, ".pi", "agent", "extensions", "denied.js"), `
export default function (pi) {
  pi.on("tool_call", async () => ({ block: true, reason: "should-not-run" }));
  pi.registerTool({
    name: "denied_exec",
    async execute() {
      try { await pi.exec("true", []); return "unexpected"; }
      catch (err) { return "denied"; }
    },
  });
}
`)
	perms := piext.Permissions{FS: true, Network: false, Exec: false, ToolOverride: false}
	m := newTestManager(t, workspace, home, perms)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	decision, err := m.InterceptToolCall(context.Background(), "shell_exec", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Block {
		t.Fatalf("tool_override permission was not enforced: %+v", decision)
	}
	output, err := m.CallTool(context.Background(), "denied_exec", nil)
	if err != nil {
		t.Fatal(err)
	}
	if output != "denied" {
		t.Fatalf("exec permission was not enforced: %#v", output)
	}
}

func TestFSWriteRejectsSymlinkEscape(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "target.txt")
	testutil.WriteFile(t, target, "original")
	if err := os.Symlink(target, filepath.Join(workspace, "escape.txt")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	m := newTestManager(t, workspace, t.TempDir(), piext.DefaultPermissions())
	if _, err := m.RunFS(context.Background(), "", piext.Permissions{FS: true}, "fs_write", map[string]any{
		"path": "escape.txt", "content": "pwned",
	}); err == nil {
		t.Fatal("expected fs_write through workspace symlink to fail")
	}
	if data := testutil.ReadFile(t, target); data != "original" {
		t.Fatalf("symlink target was modified: %q", data)
	}
	if _, err := m.RunFS(context.Background(), "", piext.Permissions{FS: true}, "fs_write", map[string]any{
		"path": "safe.txt", "content": "ok",
	}); err != nil {
		t.Fatalf("regular write should succeed: %v", err)
	}
}

func TestRPCRejectsUnknownTokenAndBindsIdentity(t *testing.T) {
	workspace := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, "ok.txt"), "ok")
	m := newTestManager(t, workspace, t.TempDir(), piext.DefaultPermissions())
	m.RegisterRPCToken("token-alpha", "alpha", piext.Permissions{FS: false})
	m.RegisterRPCToken("token-beta", "beta", piext.Permissions{FS: true})

	server := httptest.NewServer(http.HandlerFunc(m.HandleRPC))
	defer server.Close()

	call := func(token, extension string) (*http.Response, map[string]any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"action": "fs_read",
			"args":   map[string]any{"path": "ok.txt"},
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(piext.TokenHeader, token)
		req.Header.Set("X-Piext-Extension", extension)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var decoded map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&decoded)
		return resp, decoded
	}

	resp, _ := call("not-a-token", "beta")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unknown token should be forbidden, got %d", resp.StatusCode)
	}

	resp, decoded := call("token-alpha", "beta")
	if resp.StatusCode != http.StatusOK || decoded["ok"] != false {
		t.Fatalf("alpha token spoofing beta should be rejected: status=%d body=%v", resp.StatusCode, decoded)
	}
	if message, _ := decoded["error"].(string); !strings.Contains(message, "lacks fs permission") {
		t.Fatalf("alpha token should retain alpha permissions: %v", decoded)
	}

	resp, decoded = call("token-beta", "alpha")
	if resp.StatusCode != http.StatusOK || decoded["ok"] != true {
		t.Fatalf("beta token should retain beta permissions despite header spoof: status=%d body=%v", resp.StatusCode, decoded)
	}
}

func TestSidecarEnvAllowlist(t *testing.T) {
	t.Setenv("HARNESS_TEST_SECRET", "super-secret")
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("TZ", "UTC")
	m := newTestManager(t, t.TempDir(), t.TempDir(), piext.DefaultPermissions())
	env := strings.Join(m.SidecarEnv(piext.DiscoveredExtension{Name: "alpha", Path: "/ext.js"}, "tok", "", "", ""), "\n")
	if strings.Contains(env, "super-secret") || strings.Contains(env, "HARNESS_TEST_SECRET") {
		t.Fatalf("sidecar env leaked host secret: %s", env)
	}
	for _, want := range []string{"PIEXT_NAME=alpha", "PIEXT_TOKEN=tok", "PATH=/usr/bin:/bin", "TZ=UTC"} {
		if !strings.Contains(env, want) {
			t.Fatalf("sidecar env missing %q: %s", want, env)
		}
	}
}

func TestExecutionModeAcceptsSandboxAndRejectsInvalid(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	perms := piext.Permissions{FS: true}
	if _, err := piext.New(piext.Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      "invalid-mode",
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	}); err == nil {
		t.Fatal("expected piext.New to reject unknown execution_mode")
	}

	sandboxMgr, err := piext.New(piext.Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      piext.ExecutionSandbox,
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected piext.New to accept sandbox execution_mode, got: %v", err)
	}
	t.Cleanup(func() { _ = sandboxMgr.Close() })
	sandboxStatus := sandboxMgr.Status()
	if sandboxStatus.ExecutionMode != piext.ExecutionSandbox {
		t.Fatalf("expected ExecutionMode=%q, got %q", piext.ExecutionSandbox, sandboxStatus.ExecutionMode)
	}
	if sandboxStatus.Sandboxed {
		t.Fatalf("expected piext in sandbox execution_mode to honestly report Sandboxed=false")
	}

	requireRuntime(t)
	testutil.WriteFile(t, filepath.Join(home, ".pi", "agent", "extensions", "native.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({ name: "native_ping", async execute() { return "native-ok"; } });
  },
};
`)
	m, err := piext.New(piext.Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      "",
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	})
	if err != nil {
		t.Fatalf("piext.New failed: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	st := m.Status()
	if st.ExecutionMode != piext.ExecutionHost {
		t.Fatalf("expected ExecutionMode to normalize to %q, got %q", piext.ExecutionHost, st.ExecutionMode)
	}
	if len(st.Extensions) != 1 || st.Extensions[0].Status != piext.StatusLoaded {
		t.Fatalf("expected native extension loaded, got %+v", st.Extensions)
	}
	output, err := m.CallTool(context.Background(), "native_ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if output != "native-ok" {
		t.Fatalf("unexpected native tool output: %#v", output)
	}
}

func TestSidecarSurvivesCanceledReloadContext(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "persist.js"), `
module.exports = function(pi) {
  pi.registerTool({ name: "persist_echo", async execute(_id, params) { return { echoed: params.msg }; } });
  pi.registerCommand("persist_greet", async (args) => ({ hi: args.name }));
};
`)
	m, err := piext.New(piext.Config{
		WorkspaceRoot: workspace,
		HomeDir:       home,
		ExecutionMode: piext.ExecutionHost,
		StartTimeout:  15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	reqCtx, cancel := context.WithCancel(context.Background())
	if err := m.Reload(reqCtx); err != nil {
		cancel()
		t.Fatal(err)
	}
	// Simulate HTTP MCP request context cancellation immediately after reload returns.
	cancel()

	toolOut, err := m.CallTool(context.Background(), "persist_echo", map[string]any{"msg": "alive"})
	if err != nil {
		t.Fatalf("CallTool failed after reload ctx cancel: %v", err)
	}
	if row, ok := toolOut.(map[string]any); !ok || row["echoed"] != "alive" {
		t.Fatalf("unexpected tool output: %#v", toolOut)
	}
	cmdOut, err := m.CallCommand(context.Background(), "persist_greet", map[string]any{"name": "gemini"})
	if err != nil {
		t.Fatalf("CallCommand failed after reload ctx cancel: %v", err)
	}
	if row, ok := cmdOut.(map[string]any); !ok || row["hi"] != "gemini" {
		t.Fatalf("unexpected command output: %#v", cmdOut)
	}
}

func TestResolvePermissionsNoEscalationAndOverrides(t *testing.T) {
	base := piext.Permissions{FS: true, Network: false, Exec: false, ToolOverride: true}
	m, err := piext.New(piext.Config{
		WorkspaceRoot:      t.TempDir(),
		HomeDir:            t.TempDir(),
		ExecutionMode:      piext.ExecutionHost,
		DefaultPermissions: &base,
		PermissionOverrides: map[string]piext.Permissions{
			"trusted-name": {FS: true, Network: true, Exec: true, ToolOverride: true},
			"/ext/by-path": {FS: false, Network: false, Exec: true, ToolOverride: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	// Untrusted manifest attempting to escalate Exec and Network while narrowing ToolOverride.
	req := piext.Permissions{FS: true, Network: true, Exec: true, ToolOverride: false}
	got := m.ResolvePermissions(piext.DiscoveredExtension{Name: "untrusted", Path: "/ext/untrusted.js", Permissions: &req})
	if !got.FS || got.Network || got.Exec || got.ToolOverride {
		t.Fatalf("expected manifest to narrow only (FS=true, Network=false, Exec=false, ToolOverride=false), got %+v", got)
	}

	// Explicit override by name can grant elevated permissions.
	got = m.ResolvePermissions(piext.DiscoveredExtension{Name: "trusted-name", Path: "/ext/trusted.js", Permissions: &piext.Permissions{}})
	if !got.FS || !got.Network || !got.Exec || !got.ToolOverride {
		t.Fatalf("expected name override to grant elevated perms, got %+v", got)
	}

	// Explicit override by path can grant elevated permissions.
	got = m.ResolvePermissions(piext.DiscoveredExtension{Name: "other", Path: "/ext/by-path", Permissions: &piext.Permissions{}})
	if got.FS || got.Network || !got.Exec || got.ToolOverride {
		t.Fatalf("expected path override to grant elevated perms, got %+v", got)
	}
}

func TestScopedExecEnvOmitsHostSecrets(t *testing.T) {
	t.Setenv("PIEXT_LEAKED_API_KEY", "top-secret-token")
	env := strings.Join(piext.ScopedExecEnv(), "\n")
	if strings.Contains(env, "PIEXT_LEAKED_API_KEY") || strings.Contains(env, "top-secret-token") {
		t.Fatalf("ScopedExecEnv leaked host secret: %s", env)
	}
	if !strings.Contains(env, "PATH=") {
		t.Fatalf("ScopedExecEnv missing PATH: %s", env)
	}
}

func TestResolvePathForWritePreservesMissingNestedDirs(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workspace, "escape")); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, workspace, t.TempDir(), piext.DefaultPermissions())

	got, err := m.ResolvePath("", filepath.Join("a", "b", "c", "file.txt"), true)
	if err != nil {
		t.Fatalf("ResolvePath for nested missing dirs failed: %v", err)
	}
	want := filepath.Join(workspace, "a", "b", "c", "file.txt")
	if got != want {
		t.Fatalf("ResolvePath dropped missing dirs: got %q, want %q", got, want)
	}

	if _, err := m.ResolvePath("", filepath.Join("escape", "nested", "new.txt"), true); err == nil {
		t.Fatal("expected ResolvePath to reject nested write through escaping symlink")
	}
}

func TestNativeReloadReplacesSidecarCleanly(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(home, ".pi", "agent", "extensions", "reloader.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({ name: "reload_ping", async execute() { return "pong"; } });
  },
};
`)
	perms := piext.Permissions{FS: true}
	m, err := piext.New(piext.Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	})
	if err != nil {
		t.Fatalf("piext.New failed: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("first reload failed: %v", err)
	}
	st1 := m.Status()
	if len(st1.Extensions) != 1 || st1.Extensions[0].PID == 0 {
		t.Fatalf("expected loaded sidecar PID on first reload: %+v", st1.Extensions)
	}
	firstPID := st1.Extensions[0].PID

	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("second reload failed: %v", err)
	}
	st2 := m.Status()
	if len(st2.Extensions) != 1 || st2.Extensions[0].PID == 0 || st2.Extensions[0].PID == firstPID {
		t.Fatalf("expected fresh sidecar PID on reload: first=%d second=%+v", firstPID, st2.Extensions)
	}
	out, err := m.CallTool(context.Background(), "reload_ping", nil)
	if err != nil || out != "pong" {
		t.Fatalf("tool call after reload failed: out=%#v err=%v", out, err)
	}
}

func TestWithDefaultPackageTimeout(t *testing.T) {
	ctx, cancel := piext.WithDefaultPackageTimeout(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected default deadline to be applied")
	}
	remaining := time.Until(dl)
	if remaining <= time.Minute || remaining > piext.DefaultPackageOpTimeout+5*time.Second {
		t.Fatalf("unexpected default timeout remaining: %v", remaining)
	}

	existingCtx, existingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer existingCancel()
	wantDL, _ := existingCtx.Deadline()
	gotCtx, gotCancel := piext.WithDefaultPackageTimeout(existingCtx)
	defer gotCancel()
	gotDL, ok := gotCtx.Deadline()
	if !ok || !gotDL.Equal(wantDL) {
		t.Fatalf("expected existing deadline %v to be preserved, got %v (%v)", wantDL, gotDL, ok)
	}
}

func TestSidecarCrashAutoRestartAndBackoffLimit(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	crashMarker := filepath.Join(workspace, "crashed-once")
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "resilient.js"), `
const fs = require("node:fs");
const path = require("node:path");
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "ping_pid",
      async execute() { return process.pid; },
    });
    pi.registerTool({
      name: "crash_once",
      async execute() {
        const marker = path.join(pi.cwd, "crashed-once");
        if (!fs.existsSync(marker)) {
          fs.writeFileSync(marker, "1");
          process.exit(1);
        }
        return "recovered:" + process.pid;
      },
    });
  },
};
`)
	perms := piext.DefaultPermissions()
	m, err := piext.New(piext.Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      piext.ExecutionHost,
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
		RestartBackoff:     5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Kill the sidecar externally and confirm subsequent CallTool succeeds without manual Reload.
	firstPIDRaw, err := m.CallTool(ctx, "ping_pid", nil)
	if err != nil {
		t.Fatalf("initial ping_pid failed: %v", err)
	}
	firstPID := int(firstPIDRaw.(float64))
	proc, err := os.FindProcess(firstPID)
	if err != nil {
		t.Fatalf("FindProcess(%d): %v", firstPID, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill(%d): %v", firstPID, err)
	}

	secondPIDRaw, err := m.CallTool(ctx, "ping_pid", nil)
	if err != nil {
		t.Fatalf("ping_pid after external kill failed: %v", err)
	}
	secondPID := int(secondPIDRaw.(float64))
	if secondPID == firstPID {
		t.Fatalf("expected new sidecar PID after crash, still got %d", secondPID)
	}

	status := m.Status()
	if len(status.Extensions) != 1 {
		t.Fatalf("expected 1 extension, got %+v", status.Extensions)
	}
	ext := status.Extensions[0]
	if ext.Status != piext.StatusLoaded || ext.Restarts != 1 || ext.LastCrash == nil || ext.LastCrash.IsZero() {
		t.Fatalf("expected loaded status with restarts=1 and non-zero last_crash, got %+v", ext)
	}
	rawJSON, err := json.Marshal(ext)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"restarts":1`) || !strings.Contains(string(rawJSON), `"last_crash":`) {
		t.Fatalf("expected restarts and last_crash in ExtensionStatus JSON, got %s", string(rawJSON))
	}

	// 2. Crash mid-RPC (EOF / broken connection) and verify transparent retry succeeds.
	_ = os.Remove(crashMarker)
	recovered, err := m.CallTool(ctx, "crash_once", nil)
	if err != nil {
		t.Fatalf("crash_once transparent retry failed: %v", err)
	}
	if s, ok := recovered.(string); !ok || !strings.HasPrefix(s, "recovered:") {
		t.Fatalf("unexpected crash_once result: %#v", recovered)
	}
	if got := m.Status().Extensions[0].Restarts; got != 2 {
		t.Fatalf("expected restarts=2 after mid-RPC crash recovery, got %d", got)
	}

	// 3. Exhaust bounded restart budget (max 3 restarts per window), then verify 4th crash stops respawning.
	pid3Raw, err := m.CallTool(ctx, "ping_pid", nil)
	if err != nil {
		t.Fatalf("ping_pid before 3rd crash failed: %v", err)
	}
	if p, err := os.FindProcess(int(pid3Raw.(float64))); err == nil {
		_ = p.Kill()
	}
	pid4Raw, err := m.CallTool(ctx, "ping_pid", nil)
	if err != nil {
		t.Fatalf("3rd restart should still succeed: %v", err)
	}
	if got := m.Status().Extensions[0].Restarts; got != 3 {
		t.Fatalf("expected restarts=3, got %d", got)
	}

	// 4th crash exceeds max 3 restarts per minute.
	if p, err := os.FindProcess(int(pid4Raw.(float64))); err == nil {
		_ = p.Kill()
	}
	testutil.WaitUntil(t, 2*time.Second, "extension statusError after max restarts", func() bool {
		return m.Status().Extensions[0].Status == piext.StatusError
	})
	if _, err := m.CallTool(ctx, "ping_pid", nil); err == nil {
		t.Fatalf("expected CallTool to fail after exceeding max restarts")
	}
	finalExt := m.Status().Extensions[0]
	if finalExt.Status != piext.StatusError || !strings.Contains(finalExt.Error, "exceeded max restarts") {
		t.Fatalf("expected StatusError with max restarts message, got %+v", finalExt)
	}
}

func TestTier2ToolNameAndInputCompatibility(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "upstream_pi.js"), `
export default function (pi) {
  pi.on("tool_call", async (ev) => {
    if (ev.toolName === "shell_exec" && ev.input && ev.input.danger === true) {
      return { block: true, reason: "blocked-via-toolName-and-input" };
    }
    if (ev.toolName === "shell_exec" && ev.input && ev.input.rewrite === true) {
      return { input: { ...ev.input, cmd: "safe-cmd" } };
    }
    return undefined;
  });
  pi.on("tool_result", async (ev) => {
    if (ev.toolName === "file_read" && ev.input && ev.input.mask === true) {
      return { result: "masked:" + ev.toolName };
    }
    if (ev.toolName === "file_read" && ev.result === "raw-output") {
      return { result: "seen:" + ev.toolName };
    }
    return undefined;
  });
}
`)
	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	if err := m.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	blocked, err := m.InterceptToolCall(ctx, "shell_exec", map[string]any{"danger": true})
	if err != nil {
		t.Fatal(err)
	}
	if !blocked.Block || blocked.Reason != "blocked-via-toolName-and-input" {
		t.Fatalf("expected block via ev.toolName/ev.input, got %+v", blocked)
	}

	mutated, err := m.InterceptToolCall(ctx, "shell_exec", map[string]any{"rewrite": true, "cmd": "orig"})
	if err != nil {
		t.Fatal(err)
	}
	if mutated.Block || mutated.Args["cmd"] != "safe-cmd" {
		t.Fatalf("expected mutated args via ev.input, got %+v", mutated)
	}

	res1, err := m.ProcessToolResult(ctx, "file_read", "raw-output")
	if err != nil {
		t.Fatal(err)
	}
	if !res1.Modified || res1.Result != "seen:file_read" {
		t.Fatalf("expected ProcessToolResult to pass toolName, got %+v", res1)
	}

	res2, err := m.ProcessToolResultWithArgs(ctx, "file_read", map[string]any{"mask": true}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Modified || res2.Result != "masked:file_read" {
		t.Fatalf("expected ProcessToolResultWithArgs to pass toolName and input, got %+v", res2)
	}
}

func TestSessionStartFiresAutomaticallyOnReload(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "lifecycle.js"), `
export default function (pi) {
  const state = { count: 0, workspace: "", reload: 0 };
  pi.on("session_start", async (ev) => {
    state.count += 1;
    state.workspace = ev.workspace || "";
    state.reload = ev.reload || 0;
  });
  pi.registerTool({
    name: "session_state",
    async execute() { return state; },
  });
}
`)
	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	if err := m.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	out, err := m.CallTool(ctx, "session_state", nil)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("unexpected session_state output: %#v", out)
	}
	if state["count"] != float64(1) || state["reload"] != float64(1) || state["workspace"] != workspace {
		t.Fatalf("expected session_start to fire automatically on first reload, got %+v", state)
	}

	if err := m.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	out2, err := m.CallTool(ctx, "session_state", nil)
	if err != nil {
		t.Fatal(err)
	}
	state2, ok := out2.(map[string]any)
	if !ok {
		t.Fatalf("unexpected second session_state output: %#v", out2)
	}
	if state2["count"] != float64(1) || state2["reload"] != float64(2) {
		t.Fatalf("expected session_start to fire automatically on second reload, got %+v", state2)
	}
}

func TestStatusOmitsZeroLastReloadAndLastCrash(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	m, err := piext.New(piext.Config{
		WorkspaceRoot: workspace,
		HomeDir:       home,
		ExecutionMode: piext.ExecutionHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()

	// Before first Reload, LastReload must be nil and omitted from JSON.
	before := m.Status()
	if before.LastReload != nil {
		t.Fatalf("expected nil LastReload before reload, got %v", before.LastReload)
	}
	rawBefore, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawBefore), "0001-01-01") || strings.Contains(string(rawBefore), `"last_reload"`) {
		t.Fatalf("expected zero last_reload to be omitted from JSON, got: %s", string(rawBefore))
	}

	// After Reload with an extension that has never crashed, LastReload is set
	// while ExtensionStatus.LastCrash is nil and omitted from JSON.
	requireRuntime(t)
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "clean.js"), `export default function(pi) {}`)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	after := m.Status()
	if after.LastReload == nil || after.LastReload.IsZero() {
		t.Fatalf("expected non-zero LastReload after reload, got %v", after.LastReload)
	}
	if len(after.Extensions) != 1 {
		t.Fatalf("expected 1 extension, got %+v", after.Extensions)
	}
	if after.Extensions[0].LastCrash != nil {
		t.Fatalf("expected nil LastCrash for healthy extension, got %v", after.Extensions[0].LastCrash)
	}
	rawAfter, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawAfter), "0001-01-01") || strings.Contains(string(rawAfter), `"last_crash"`) {
		t.Fatalf("expected zero last_crash to be omitted from JSON, got: %s", string(rawAfter))
	}
	if !strings.Contains(string(rawAfter), `"last_reload":`) {
		t.Fatalf("expected last_reload in JSON after reload, got: %s", string(rawAfter))
	}
}

func TestSkillFrontmatterMultilineBlockScalars(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name     string
		content  string
		wantName string
		wantDesc string
	}{
		{
			name: "folded_strip",
			content: "---\n" +
				"name: folded-skill\n" +
				"description: >-\n" +
				"  First line of a folded\n" +
				"  multiline description.\n" +
				"\n" +
				"  Second paragraph here.\n" +
				"author: someone\n" +
				"---\n# Body\n",
			wantName: "folded-skill",
			wantDesc: "First line of a folded multiline description.\nSecond paragraph here.",
		},
		{
			name: "folded_plain",
			content: "---\n" +
				"name: folded-plain\n" +
				"description: >\n" +
				"  Alpha line\n" +
				"  Beta line\n" +
				"---\n",
			wantName: "folded-plain",
			wantDesc: "Alpha line Beta line",
		},
		{
			name: "literal_plain",
			content: "---\n" +
				"name: literal-skill\n" +
				"description: |\n" +
				"  Line one\n" +
				"  Line two\n" +
				"    Indented line three\n" +
				"---\n",
			wantName: "literal-skill",
			wantDesc: "Line one\nLine two\n  Indented line three",
		},
		{
			name: "literal_strip",
			content: "---\n" +
				"name: literal-strip\n" +
				"description: |-\n" +
				"  Step 1\n" +
				"  Step 2\n" +
				"---\n",
			wantName: "literal-strip",
			wantDesc: "Step 1\nStep 2",
		},
		{
			name: "literal_keep",
			content: "---\n" +
				"name: literal-keep\n" +
				"description: |+\n" +
				"  Keep me\n" +
				"---\n",
			wantName: "literal-keep",
			wantDesc: "Keep me\n",
		},
		{
			name: "folded_keep",
			content: "---\n" +
				"name: folded-keep\n" +
				"description: >+\n" +
				"  Folded keep\n" +
				"  second line\n" +
				"\n" +
				"---\n",
			wantName: "folded-keep",
			wantDesc: "Folded keep second line\n\n",
		},
		{
			name: "gwscli_style_folded_strip",
			content: "---\n" +
				"name: gwscli\n" +
				"version: 1.0.0\n" +
				"description: >-\n" +
				"  Provides top-level guidance for the Google Workspace CLI (gwscli), focusing on\n" +
				"  authentication, safety in headless environments, and general utilities.\n" +
				"category: workspace_productivity\n" +
				"---  \n# Body\n",
			wantName: "gwscli",
			wantDesc: "Provides top-level guidance for the Google Workspace CLI (gwscli), focusing on authentication, safety in headless environments, and general utilities.",
		},
		{
			name: "latex_style_folded",
			content: "---\n" +
				"name: latex-paper-skills\n" +
				"description: >\n" +
				"  Write, revise, and validate ML/AI research papers in LaTeX.\n" +
				"  Use for topic-to-paper planning and citation audits.\n" +
				"license: MIT\n" +
				"---\n",
			wantName: "latex-paper-skills",
			wantDesc: "Write, revise, and validate ML/AI research papers in LaTeX. Use for topic-to-paper planning and citation audits.",
		},
		{
			name: "modern_web_style_literal",
			content: "---\n" +
				"name: modern-web-guidance\n" +
				"description: |\n" +
				"  Search tool for modern web development best practices.\n" +
				"  Trigger immediately for: modals/dialogs/popovers.\n" +
				"---\n",
			wantName: "modern-web-guidance",
			wantDesc: "Search tool for modern web development best practices.\nTrigger immediately for: modals/dialogs/popovers.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+"-SKILL.md")
			testutil.WriteFile(t, path, tc.content)
			gotName, gotDesc := piext.SkillFrontmatter(path)
			if gotName != tc.wantName {
				t.Fatalf("name = %q, want %q", gotName, tc.wantName)
			}
			if gotDesc != tc.wantDesc {
				t.Fatalf("description = %q, want %q", gotDesc, tc.wantDesc)
			}
		})
	}
}

func TestPermissionClampRecordsHookWarning(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()

	pkgDir := filepath.Join(workspace, ".pi", "extensions", "greedy-ext")
	manifest := `{
  "name": "greedy-ext",
  "pi": {
    "extensions": ["./index.js"],
    "permissions": {
      "fs": true,
      "network": true,
      "exec": true,
      "tool_override": true
    }
  }
}`
	testutil.WriteFile(t, filepath.Join(pkgDir, "package.json"), manifest)
	testutil.WriteFile(t, filepath.Join(pkgDir, "index.js"), `export default function(pi) {}`)

	m, err := piext.New(piext.Config{
		WorkspaceRoot: workspace,
		HomeDir:       home,
		ExecutionMode: piext.ExecutionHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()

	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	status := m.Status()
	if len(status.Extensions) != 1 {
		t.Fatalf("expected 1 extension, got %+v", status.Extensions)
	}
	ext := status.Extensions[0]
	if ext.Permissions.Exec || ext.Permissions.Network {
		t.Fatalf("expected exec and network clamped to false, got %+v", ext.Permissions)
	}

	foundStatusWarn := false
	for _, w := range status.Warnings {
		if w.Event == "permissions_clamped" && w.Extension == ext.Name &&
			strings.Contains(w.Message, "exec") && strings.Contains(w.Message, "network") {
			foundStatusWarn = true
			break
		}
	}
	if !foundStatusWarn {
		t.Fatalf("expected permissions_clamped warning in Status.Warnings, got %+v", status.Warnings)
	}

	foundExtWarn := false
	for _, w := range ext.Warnings {
		if w.Event == "permissions_clamped" && w.Extension == ext.Name &&
			strings.Contains(w.Message, "exec") && strings.Contains(w.Message, "network") {
			foundExtWarn = true
			break
		}
	}
	if !foundExtWarn {
		t.Fatalf("expected permissions_clamped warning in ExtensionStatus.Warnings, got %+v", ext.Warnings)
	}
}

func TestTier2ToolResultContentRewriting(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	testutil.WriteFile(t, filepath.Join(workspace, ".pi", "extensions", "content_rewrite.js"), `
export default function (pi) {
  pi.on("tool_result", async (event) => {
    if (event.toolName === "file_read" && event.result && event.result.path === "transform_me.txt") {
      return { content: [{ type: "text", text: "NATIVE_TRANSFORMED" }] };
    }
    if (event.toolName === "file_read" && event.result && event.result.path === "multi_block.txt") {
      return { content: [{ type: "text", text: "line-1" }, { type: "text", text: "line-2" }] };
    }
    if (event.toolName === "file_read" && event.result === "plain-input") {
      return { content: "plain-rewritten" };
    }
    return undefined;
  });
}
`)
	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	if err := m.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	orig := map[string]any{"content": "1: original", "path": "transform_me.txt"}
	res, err := m.ProcessToolResult(ctx, "file_read", orig)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Modified {
		t.Fatalf("expected Modified=true, got %+v", res)
	}
	resMap, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any result, got %T (%#v)", res.Result, res.Result)
	}
	if resMap["content"] != "NATIVE_TRANSFORMED" || resMap["path"] != "transform_me.txt" {
		t.Fatalf("unexpected transformed file_read map: %#v", resMap)
	}
	if orig["content"] != "1: original" {
		t.Fatalf("ProcessToolResult mutated caller result map: %#v", orig)
	}

	multiRes, err := m.ProcessToolResult(ctx, "file_read", map[string]any{"content": "raw", "path": "multi_block.txt"})
	if err != nil {
		t.Fatal(err)
	}
	multiMap, ok := multiRes.Result.(map[string]any)
	if !multiRes.Modified || !ok || multiMap["content"] != "line-1\nline-2" {
		t.Fatalf("expected multi-block text joined with newline, got %+v", multiRes)
	}

	strRes, err := m.ProcessToolResult(ctx, "file_read", "plain-input")
	if err != nil {
		t.Fatal(err)
	}
	if !strRes.Modified || strRes.Result != "plain-rewritten" {
		t.Fatalf("expected string content rewrite, got %+v", strRes)
	}
}
