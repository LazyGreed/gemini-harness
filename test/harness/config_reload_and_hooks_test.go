package harness_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestConfigReloadAndDeclarativeHooks(t *testing.T) {
	t.Run("config_reload op hot reloads policy", func(t *testing.T) {
		root := t.TempDir()
		cfgDir := filepath.Join(root, ".harness")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(cfgDir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("allow_git = false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.WorkspaceRoot = root
		cfg.AllowGit = false
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)
		app.SetConfigPath(cfgPath)

		if err := os.WriteFile(cfgPath, []byte("allow_git = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := v020Call(t, app, "act", "config_reload", map[string]any{})
		if res["ok"] != true || res["runtime"] != "native" || res["allow_git"] != true {
			t.Fatalf("unexpected config_reload response: %+v", res)
		}
	})

	t.Run("native pi:<tool> direct dispatch and describe", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node not installed")
		}
		root := t.TempDir()
		extDir := filepath.Join(root, ".pi", "extensions")
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		extCode := `module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "hello_direct",
      description: "Direct pi:<tool> test",
      parameters: { type: "object", properties: { who: { type: "string" } } },
      async execute(_id, params) { return "hi:" + (params.who || "world"); },
    });
  },
};
`
		if err := os.WriteFile(filepath.Join(extDir, "direct.js"), []byte(extCode), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.WorkspaceRoot = root
		cfg.DisableDesktop = true
		cfg.EnablePiExtensions = true
		app := runtimeFixture(t, cfg)

		_ = v020Call(t, app, "act", "pi_extensions", map[string]any{"action": "reload"})

		desc, err := app.Dispatch().Call(context.Background(), "describe", map[string]any{"name": "pi:hello_direct"})
		if err != nil {
			t.Fatalf("describe pi:hello_direct failed: %v", err)
		}
		if desc == nil {
			t.Fatal("expected non-nil description")
		}

		res := v020Call(t, app, "act", "pi:hello_direct", map[string]any{"who": "gemini"})
		if res["ok"] != true || res["result"] != "hi:gemini" {
			t.Fatalf("unexpected pi:hello_direct response: %+v", res)
		}
		if res["carrier"] != "pi_extension" || res["untrusted_source"] != true {
			t.Fatalf("expected pi_extension untrusted provenance envelope, got: %+v", res)
		}

		// Invalid typed argument must fail pre-execution validation.
		if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
			"name": "pi:hello_direct",
			"args": map[string]any{"who": 42},
		}); err == nil {
			t.Fatal("expected pi:hello_direct to validate parameter types")
		}
	})

	t.Run("lean describe query+compact and declarative hooks.toml", func(t *testing.T) {
		root := t.TempDir()
		hdir := filepath.Join(root, ".harness")
		if err := os.MkdirAll(hdir, 0o700); err != nil {
			t.Fatal(err)
		}
		hooksTOML := `[[on_edit]]
name = "marker"
glob = "*.txt"
command = "echo hook-ran:{{path}}"

[[on_commit]]
name = "deny-commit"
command = "echo lint-failed && exit 1"
block_on_fail = true
`
		if err := os.WriteFile(filepath.Join(hdir, "hooks.toml"), []byte(hooksTOML), 0o600); err != nil {
			t.Fatal(err)
		}

		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("config", "user.name", "t")
		runGit("config", "user.email", "t@e")

		cfg := config.Default()
		cfg.WorkspaceRoot = root
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)

		descRaw, err := app.Dispatch().Call(context.Background(), "describe", map[string]any{"query": "git", "compact": true})
		if err != nil {
			t.Fatalf("describe query failed: %v", err)
		}
		descMap := descRaw.(map[string]any)
		ops := descMap["operations"].([]dispatch.Operation)
		if len(ops) == 0 || len(ops) >= 15 {
			t.Fatalf("expected lean filtered ops for query=git, got %d", len(ops))
		}
		for _, op := range ops {
			if op.Arguments != nil || len(op.InputSchema) != 0 {
				t.Fatalf("compact describe must omit arguments/schema: %+v", op)
			}
		}

		boot := v020Call(t, app, "inspect", "workspace_bootstrap", map[string]any{})
		if _, ok := boot["runtime"]; !ok {
			t.Fatalf("workspace_bootstrap missing lean runtime summary: %+v", boot)
		}

		wres := v020Call(t, app, "act", "file_write", map[string]any{"path": "note.txt", "content": "hi\n"})
		hooksOut, ok := wres["hooks"].([]any)
		if !ok || len(hooksOut) != 1 {
			t.Fatalf("expected 1 on_edit hook outcome, got %+v", wres)
		}

		runGit("add", "note.txt")
		_, commitErr := app.Dispatch().Call(context.Background(), "act", map[string]any{
			"name": "git_ops",
			"args": map[string]any{"action": "commit", "message": "should block"},
		})
		if commitErr == nil {
			t.Fatal("expected on_commit hook to block git_ops commit")
		}
	})
}
