package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestV022Features(t *testing.T) {
	t.Run("piext describe surface and live tier2 hooks", func(t *testing.T) {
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
      name: "v022_probe",
      description: "v0.2.2 probe tool",
      parameters: { type: "object", properties: {} },
      async execute() { return "probe-ok"; },
    });
    pi.on("tool_call", (payload) => {
      if (payload.tool === "file_read" && payload.args && payload.args.path === "blocked.txt") {
        return { block: true, reason: "policy-denied" };
      }
      return {};
    });
    pi.on("tool_result", (payload) => {
      if (payload.tool === "file_read" && payload.result && typeof payload.result.content === "string" && payload.result.content.includes("SECRET_TOKEN")) {
        return { redact: true };
      }
      return {};
    });
  },
};
`
		if err := os.WriteFile(filepath.Join(extDir, "guard.js"), []byte(extCode), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "blocked.txt"), []byte("nope\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("SECRET_TOKEN=123\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := defaultConfig()
		cfg.WorkspaceRoot = root
		cfg.ExecutionMode = "host"
		cfg.DisableDesktop = true
		cfg.EnablePiExtensions = true
		app := runtimeFixture(t, cfg)

		_ = v020Call(t, app, "act", "pi_extensions", map[string]any{"action": "reload"})

		// describe should surface loaded pi_extensions tools
		descRaw, err := app.dispatch.call(context.Background(), "describe", map[string]any{})
		if err != nil {
			t.Fatalf("describe failed: %v", err)
		}
		descMap, ok := descRaw.(map[string]any)
		if !ok {
			t.Fatalf("unexpected describe type: %T", descRaw)
		}
		if _, hasPi := descMap["pi_extensions"]; !hasPi {
			t.Fatalf("expected pi_extensions in describe response: %+v", descMap)
		}

		// Tier 2 tool_call block
		_, err = app.dispatch.call(context.Background(), "inspect", map[string]any{
			"name": "file_read",
			"args": map[string]any{"path": "blocked.txt"},
		})
		if err == nil || !strings.Contains(err.Error(), "policy-denied") {
			t.Fatalf("expected Tier 2 tool_call block, got err=%v", err)
		}

		// Tier 2 tool_result redaction
		val, err := app.dispatch.call(context.Background(), "inspect", map[string]any{
			"name": "file_read",
			"args": map[string]any{"path": "secret.txt"},
		})
		if err != nil {
			t.Fatalf("file_read secret.txt failed: %v", err)
		}
		str, ok := val.(string)
		if !ok || !strings.Contains(str, "redacted by guard") {
			t.Fatalf("expected redacted result from Tier 2 tool_result hook, got %#v", val)
		}
	})

	t.Run("inline post-edit diagnostics", func(t *testing.T) {
		root := t.TempDir()
		cfg := defaultConfig()
		cfg.WorkspaceRoot = root
		cfg.ExecutionMode = "host"
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)

		res := v020Call(t, app, "act", "file_write", map[string]any{
			"path":        "hello.txt",
			"content":     "hello\n",
			"diagnostics": true,
		})
		if _, hasDiag := res["diagnostics"]; !hasDiag {
			t.Fatalf("expected diagnostics field on file_write with diagnostics=true: %+v", res)
		}
	})

	t.Run("git_ops tag and stash plus session_handoff and cdp close", func(t *testing.T) {
		root := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v: %s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("config", "user.name", "test")
		runGit("config", "user.email", "test@example.com")
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "a.txt")
		runGit("commit", "-m", "init")

		cfg := defaultConfig()
		cfg.WorkspaceRoot = root
		cfg.ExecutionMode = "host"
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)

		// tag create -> list -> delete
		_ = v020Call(t, app, "act", "git_ops", map[string]any{"action": "tag", "tag_action": "create", "name": "v0.2.2-rc1", "message": "rc1"})
		tagList := v020Call(t, app, "act", "git_ops", map[string]any{"action": "tag", "tag_action": "list"})
		tags, _ := tagList["tags"].([]any)
		if len(tags) != 1 || tags[0] != "v0.2.2-rc1" {
			t.Fatalf("unexpected tags: %+v", tagList)
		}
		_ = v020Call(t, app, "act", "git_ops", map[string]any{"action": "tag", "tag_action": "delete", "name": "v0.2.2-rc1"})

		// stash push -> list -> pop
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = v020Call(t, app, "act", "git_ops", map[string]any{"action": "stash", "stash_action": "push", "message": "wip"})
		stashList := v020Call(t, app, "act", "git_ops", map[string]any{"action": "stash", "stash_action": "list"})
		entries, _ := stashList["entries"].([]any)
		if len(entries) != 1 {
			t.Fatalf("expected 1 stash entry, got %+v", stashList)
		}
		_ = v020Call(t, app, "act", "git_ops", map[string]any{"action": "stash", "stash_action": "pop"})

		// session_handoff
		handoff := v020Call(t, app, "inspect", "session_handoff", map[string]any{"repo_path": "."})
		if handoff["ok"] != true {
			t.Fatalf("unexpected handoff: %+v", handoff)
		}
		if _, hasGit := handoff["git"]; !hasGit {
			t.Fatalf("expected git summary in session_handoff: %+v", handoff)
		}

		// browser_cdp close (no managed browser running)
		cdpClose := v020Call(t, app, "act", "browser_cdp", map[string]any{"action": "close"})
		if cdpClose["closed"] != true {
			t.Fatalf("unexpected cdp close: %+v", cdpClose)
		}
	})
}
