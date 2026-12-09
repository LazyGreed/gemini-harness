package piext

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
)

func requireRuntime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		if _, err := exec.LookPath("bun"); err != nil {
			t.Skip("node or bun is required for Pi extension host tests")
		}
	}
}

func writeExtension(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T, workspace, home string, perms Permissions) *Manager {
	t.Helper()
	m, err := New(Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      ExecutionHost,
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
	writeExtension(t, filepath.Join(home, ".pi", "agent", "extensions", "echo.js"), `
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
	perms := Permissions{FS: true, Network: false, Exec: true, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 || status.Extensions[0].Status != statusLoaded {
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
	writeExtension(t, filepath.Join(packageDir, "package.json"), `{
  "name": "manifest-ext",
  "pi": {
    "extensions": ["dist/index.ts"],
    "permissions": {"fs": true, "exec": true, "network": false, "tool_override": false}
  }
}`)
	writeExtension(t, filepath.Join(packageDir, "dist", "index.ts"), `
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
	perms := Permissions{FS: true, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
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
	writeExtension(t, filepath.Join(workspace, ".pi", "extensions", "guard.js"), `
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
	perms := Permissions{FS: true, Network: false, Exec: false, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 || status.Extensions[0].Status != statusLoaded {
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
		writeExtension(t, entry, `
export default function (pi) {
  pi.registerTool({
    name: "version",
    async execute() { return "`+version+`"; },
  });
}
`)
	}
	writeVersion("v1")
	perms := Permissions{FS: true, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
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
	writeExtension(t, filepath.Join(workspace, ".pi", "extensions", "tier3.js"), `
export default function (pi) {
  pi.on("context", () => { throw new Error("context hook must never run"); });
  pi.on("model_select", () => { throw new Error("model_select hook must never run"); });
  pi.on("compaction", () => { throw new Error("compaction hook must never run"); });
  pi.registerTuiComponent({});
  pi.registerEntryRenderer({});
}
`)
	perms := Permissions{FS: true, ToolOverride: true}
	m := newTestManager(t, workspace, home, perms)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := m.Status()
	if len(status.Extensions) != 1 || status.Extensions[0].Status != statusLoaded {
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

	_, err := m.RunHook(context.Background(), "context", nil)
	if !errors.Is(err, ErrTier3) {
		t.Fatalf("expected ErrTier3 from RunHook, got %v", err)
	}
	_, err = m.EmitLifecycle(context.Background(), "model_select", nil)
	if !errors.Is(err, ErrTier3) {
		t.Fatalf("expected ErrTier3 from EmitLifecycle, got %v", err)
	}
}

func TestPermissionsGateToolOverrideAndExec(t *testing.T) {
	requireRuntime(t)
	workspace := t.TempDir()
	home := t.TempDir()
	writeExtension(t, filepath.Join(home, ".pi", "agent", "extensions", "denied.js"), `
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
	perms := Permissions{FS: true, Network: false, Exec: false, ToolOverride: false}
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
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(workspace, "escape.txt")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	m := &Manager{cfg: Config{WorkspaceRoot: workspace}}
	if _, err := m.runFS(context.Background(), "", Permissions{FS: true}, "fs_write", map[string]any{
		"path": "escape.txt", "content": "pwned",
	}); err == nil {
		t.Fatal("expected fs_write through workspace symlink to fail")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "original" {
		t.Fatalf("symlink target was modified: %q", data)
	}
	if _, err := m.runFS(context.Background(), "", Permissions{FS: true}, "fs_write", map[string]any{
		"path": "safe.txt", "content": "ok",
	}); err != nil {
		t.Fatalf("regular write should succeed: %v", err)
	}
}

func TestRPCRejectsUnknownTokenAndBindsIdentity(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{
		cfg: Config{WorkspaceRoot: workspace},
		tokens: map[string]string{
			"token-alpha": "alpha",
			"token-beta":  "beta",
		},
		livePerm: map[string]Permissions{
			"alpha": {FS: false},
			"beta":  {FS: true},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(m.handleRPC))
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
		req.Header.Set(tokenHeader, token)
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
	m := &Manager{cfg: Config{WorkspaceRoot: "/workspace"}, runtimeDir: "/runtime"}
	env := strings.Join(m.sidecarEnv(discoveredExtension{Name: "alpha", Path: "/ext.js"}, "tok", "", "", ""), "\n")
	if strings.Contains(env, "super-secret") || strings.Contains(env, "HARNESS_TEST_SECRET") {
		t.Fatalf("sidecar env leaked host secret: %s", env)
	}
	for _, want := range []string{"PIEXT_NAME=alpha", "PIEXT_TOKEN=tok", "PATH=/usr/bin:/bin", "TZ=UTC"} {
		if !strings.Contains(env, want) {
			t.Fatalf("sidecar env missing %q: %s", want, env)
		}
	}
}

func TestBwrapArgsMasksHarnessState(t *testing.T) {
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, ".harness", "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: Config{ExecutionMode: ExecutionSandbox}}
	args := m.bwrapArgs(workspace, "", "", false)
	joined := strings.Join(args, " ")
	for _, hidden := range []string{".harness", ".git"} {
		masked := filepath.Join(workspace, hidden)
		if !strings.Contains(joined, "--tmpfs "+masked) {
			t.Fatalf("missing tmpfs mask for %s in %s", masked, joined)
		}
	}
	bindAt := strings.Index(joined, "--bind "+workspace+" "+workspace)
	maskAt := strings.Index(joined, "--tmpfs "+filepath.Join(workspace, ".harness"))
	if bindAt == -1 || maskAt == -1 || maskAt < bindAt {
		t.Fatalf("harness mask must follow the workspace bind: %s", joined)
	}
}

func TestBubblewrapArgsConfineWorkspaceAndNetwork(t *testing.T) {
	m := &Manager{cfg: Config{ExecutionMode: ExecutionSandbox}}
	args := m.bwrapArgs("/workspace", "/workspace/ext.js", "/runtime", false)
	joined := strings.Join(args, " ")
	for _, required := range []string{"--die-with-parent", "--unshare-pid", "--unshare-net", "--ro-bind / /", "--bind /workspace /workspace"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("missing %q in %s", required, joined)
		}
	}
	networked := strings.Join(m.bwrapArgs("/workspace", "/workspace/ext.js", "/runtime", true), " ")
	if strings.Contains(networked, "--unshare-net") {
		t.Fatalf("network-enabled sandbox should not unshare net: %s", networked)
	}
}

func TestSandboxExtensionHost(t *testing.T) {
	requireRuntime(t)
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bubblewrap is not installed")
	}
	workspace := t.TempDir()
	home := t.TempDir()
	writeExtension(t, filepath.Join(home, ".pi", "agent", "extensions", "sandbox.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({ name: "sandbox_ping", async execute() { return "sandbox-ok"; } });
  },
};
`)
	perms := Permissions{FS: true}
	m, err := New(Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      ExecutionSandbox,
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	})
	if err != nil {
		t.Skipf("sandbox unavailable: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Reload(context.Background()); err != nil {
		t.Skipf("bubblewrap sandbox unavailable in this environment: %v", err)
	}
	if status := m.Status(); len(status.Extensions) != 1 || status.Extensions[0].Status != statusLoaded {
		t.Skipf("bubblewrap sandbox unavailable in this environment: %+v", status.Extensions)
	}
	output, err := m.CallTool(context.Background(), "sandbox_ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if output != "sandbox-ok" {
		t.Fatalf("unexpected sandbox tool output: %#v", output)
	}
}

func TestSidecarSurvivesCanceledReloadContext(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	writeExtension(t, filepath.Join(workspace, ".pi", "extensions", "persist.js"), `
module.exports = function(pi) {
  pi.registerTool({ name: "persist_echo", async execute(_id, params) { return { echoed: params.msg }; } });
  pi.registerCommand("persist_greet", async (args) => ({ hi: args.name }));
};
`)
	m, err := New(Config{
		WorkspaceRoot: workspace,
		HomeDir:       home,
		ExecutionMode: ExecutionHost,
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
	time.Sleep(100 * time.Millisecond)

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
	base := Permissions{FS: true, Network: false, Exec: false, ToolOverride: true}
	m := &Manager{
		cfg: Config{
			DefaultPermissions: &base,
			PermissionOverrides: map[string]Permissions{
				"trusted-name": {FS: true, Network: true, Exec: true, ToolOverride: true},
				"/ext/by-path": {FS: false, Network: false, Exec: true, ToolOverride: false},
			},
		},
	}

	// Untrusted manifest attempting to escalate Exec and Network while narrowing ToolOverride.
	req := Permissions{FS: true, Network: true, Exec: true, ToolOverride: false}
	got := m.resolvePermissions(discoveredExtension{Name: "untrusted", Path: "/ext/untrusted.js", Permissions: &req})
	if !got.FS || got.Network || got.Exec || got.ToolOverride {
		t.Fatalf("expected manifest to narrow only (FS=true, Network=false, Exec=false, ToolOverride=false), got %+v", got)
	}

	// Explicit override by name can grant elevated permissions.
	got = m.resolvePermissions(discoveredExtension{Name: "trusted-name", Path: "/ext/trusted.js", Permissions: &Permissions{}})
	if !got.FS || !got.Network || !got.Exec || !got.ToolOverride {
		t.Fatalf("expected name override to grant elevated perms, got %+v", got)
	}

	// Explicit override by path can grant elevated permissions.
	got = m.resolvePermissions(discoveredExtension{Name: "other", Path: "/ext/by-path", Permissions: &Permissions{}})
	if got.FS || got.Network || !got.Exec || got.ToolOverride {
		t.Fatalf("expected path override to grant elevated perms, got %+v", got)
	}
}

func TestBwrapArgsSubdirCWDMasksWorkspaceRootAndClearsEnv(t *testing.T) {
	workspace := t.TempDir()
	subdir := filepath.Join(workspace, "sub", "dir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".harness", "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: Config{WorkspaceRoot: workspace, ExecutionMode: ExecutionSandbox}}
	args := m.bwrapArgsForCWD(workspace, subdir, "", "", false)
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--bind " + workspace + " " + workspace,
		"--tmpfs " + filepath.Join(workspace, ".harness"),
		"--tmpfs " + filepath.Join(workspace, ".git"),
		"--chdir " + subdir,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in bwrap args: %s", want, joined)
		}
	}

	t.Setenv("PIEXT_LEAKED_API_KEY", "top-secret-token")
	env := strings.Join(execSandboxEnv(), "\n")
	if strings.Contains(env, "PIEXT_LEAKED_API_KEY") || strings.Contains(env, "top-secret-token") {
		t.Fatalf("execSandboxEnv leaked host secret: %s", env)
	}
	if !strings.Contains(env, "PATH=") {
		t.Fatalf("execSandboxEnv missing PATH: %s", env)
	}
}

func TestResolvePathForWritePreservesMissingNestedDirs(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workspace, "escape")); err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: Config{WorkspaceRoot: workspace}}

	got, err := m.resolvePath("", filepath.Join("a", "b", "c", "file.txt"), true)
	if err != nil {
		t.Fatalf("resolvePath for nested missing dirs failed: %v", err)
	}
	want := filepath.Join(workspace, "a", "b", "c", "file.txt")
	if got != want {
		t.Fatalf("resolvePath dropped missing dirs: got %q, want %q", got, want)
	}

	if _, err := m.resolvePath("", filepath.Join("escape", "nested", "new.txt"), true); err == nil {
		t.Fatal("expected resolvePath to reject nested write through escaping symlink")
	}
}

func TestSandboxReloadUsesUniqueSidecarSockets(t *testing.T) {
	requireRuntime(t)
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bubblewrap is not installed")
	}
	workspace := t.TempDir()
	home := t.TempDir()
	writeExtension(t, filepath.Join(home, ".pi", "agent", "extensions", "sock.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({ name: "sock_ping", async execute() { return "pong"; } });
  },
};
`)
	perms := Permissions{FS: true}
	m, err := New(Config{
		WorkspaceRoot:      workspace,
		HomeDir:            home,
		ExecutionMode:      ExecutionSandbox,
		DefaultPermissions: &perms,
		StartTimeout:       20 * time.Second,
	})
	if err != nil {
		t.Skipf("sandbox unavailable: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	if err := m.Reload(context.Background()); err != nil {
		t.Skipf("bubblewrap sandbox unavailable: %v", err)
	}
	m.mu.RLock()
	var firstSock string
	for _, s := range m.sides {
		firstSock = s.socketPath
	}
	m.mu.RUnlock()
	if firstSock == "" {
		t.Skip("bubblewrap sandbox unavailable in this environment")
	}

	if err := m.Reload(context.Background()); err != nil {
		t.Fatalf("second sandbox reload failed: %v", err)
	}
	m.mu.RLock()
	var secondSock string
	for _, s := range m.sides {
		secondSock = s.socketPath
	}
	m.mu.RUnlock()
	if secondSock == "" || secondSock == firstSock {
		t.Fatalf("expected unique socket path on reload: first=%q second=%q", firstSock, secondSock)
	}
	out, err := m.CallTool(context.Background(), "sock_ping", nil)
	if err != nil || out != "pong" {
		t.Fatalf("tool call after sandbox reload failed: out=%#v err=%v", out, err)
	}
}

func TestWithDefaultPackageTimeout(t *testing.T) {
	ctx, cancel := withDefaultPackageTimeout(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected default deadline to be applied")
	}
	remaining := time.Until(dl)
	if remaining <= time.Minute || remaining > defaultPackageOpTimeout+5*time.Second {
		t.Fatalf("unexpected default timeout remaining: %v", remaining)
	}

	existingCtx, existingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer existingCancel()
	wantDL, _ := existingCtx.Deadline()
	gotCtx, gotCancel := withDefaultPackageTimeout(existingCtx)
	defer gotCancel()
	gotDL, ok := gotCtx.Deadline()
	if !ok || !gotDL.Equal(wantDL) {
		t.Fatalf("expected existing deadline %v to be preserved, got %v (%v)", wantDL, gotDL, ok)
	}
}
