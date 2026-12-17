package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestListenDashboardDisabledInHubMode(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
	}{
		{
			name: "unix_socket_only",
			cfg:  config.Config{UnixSocket: filepath.Join(t.TempDir(), "worker.sock"), DashboardPort: 0},
		},
		{
			name: "trusted_proxy_only",
			cfg:  config.Config{TrustedProxy: true, DashboardPort: 0},
		},
		{
			name: "unix_socket_and_trusted_proxy",
			cfg:  config.Config{UnixSocket: filepath.Join(t.TempDir(), "worker.sock"), TrustedProxy: true, DashboardPort: 0},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, cleanup, err := harness.ListenDashboard(tc.cfg)
			if err != nil {
				t.Fatalf("ListenDashboard(%s) returned error: %v", tc.name, err)
			}
			if ln != nil {
				_ = ln.Close()
				if cleanup != nil {
					cleanup()
				}
				t.Fatalf("ListenDashboard(%s) bound %v in Hub mode; want nil listener", tc.name, ln.Addr())
			}
			if cleanup != nil {
				t.Fatalf("ListenDashboard(%s) returned non-nil cleanup for nil listener", tc.name)
			}
		})
	}

	// Local standalone mode still binds loopback dashboard.
	ln, cleanup, err := harness.ListenDashboard(config.Config{DashboardPort: 0})
	if err != nil {
		t.Fatalf("standalone ListenDashboard failed: %v", err)
	}
	if ln == nil {
		t.Fatalf("standalone ListenDashboard returned nil listener")
	}
	defer func() {
		_ = ln.Close()
		if cleanup != nil {
			cleanup()
		}
	}()
}

func TestReadResourceAndGetPromptMaskSecrets(t *testing.T) {
	ws := t.TempDir()
	secret := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"

	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("Use token "+secret+" carefully\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(ws, "skills", "leak-check")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: leak-check\ndescription: Skill using " + secret + "\n---\nBody with " + secret + "\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	cfg.EnableSecretMasking = true

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer app.Close()

	ctx := context.Background()

	agentsText, err := app.ReadResource(ctx, "harness://workspace/agents")
	if err != nil {
		t.Fatalf("ReadResource(workspace/agents): %v", err)
	}
	if strings.Contains(agentsText, secret) {
		t.Fatalf("ReadResource(workspace/agents) leaked plaintext secret: %q", agentsText)
	}
	if !strings.Contains(agentsText, "{{API_KEY_") {
		t.Fatalf("ReadResource(workspace/agents) missing masked placeholder: %q", agentsText)
	}

	skillText, err := app.ReadResource(ctx, "harness://skill/leak-check")
	if err != nil {
		t.Fatalf("ReadResource(skill/leak-check): %v", err)
	}
	if strings.Contains(skillText, secret) {
		t.Fatalf("ReadResource(skill/leak-check) leaked plaintext secret: %q", skillText)
	}
	if !strings.Contains(skillText, "{{API_KEY_") {
		t.Fatalf("ReadResource(skill/leak-check) missing masked placeholder: %q", skillText)
	}

	promptRes, err := app.GetPrompt(ctx, "leak-check", nil)
	if err != nil {
		t.Fatalf("GetPrompt(leak-check): %v", err)
	}
	if strings.Contains(promptRes.Description, secret) {
		t.Fatalf("GetPrompt description leaked plaintext secret: %q", promptRes.Description)
	}
	if len(promptRes.Messages) == 0 || strings.Contains(promptRes.Messages[0].Content.Text, secret) {
		t.Fatalf("GetPrompt message leaked plaintext secret: %+v", promptRes.Messages)
	}

	prompts, err := app.ListPrompts(ctx)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	for _, p := range prompts {
		if strings.Contains(p.Description, secret) {
			t.Fatalf("ListPrompts(%q) description leaked plaintext secret: %q", p.Name, p.Description)
		}
	}
}

func TestCapabilitiesContextModeIndexMasksSecrets(t *testing.T) {
	ws := t.TempDir()
	secret := "ghp_z9Y8x7W6v5U4t3S2r1Q0p9O8n7M6l5K4j3I2"

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	cfg.EnableSecretMasking = true

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer app.Close()

	ctx := context.Background()
	res, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "context_mode",
		"args": map[string]any{
			"action":  "index",
			"source":  "audit-note",
			"content": "secret=" + secret + "\n",
		},
	})
	if err != nil {
		t.Fatalf("context_mode(index): %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok || m["ok"] != true {
		t.Fatalf("unexpected context_mode index result: %#v", res)
	}

	// Verify no file under .harness contains the plaintext secret on disk.
	harnessDir := filepath.Join(ws, ".harness")
	err = filepath.WalkDir(harnessDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(data), secret) {
			t.Errorf("plaintext secret persisted on disk at %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk .harness: %v", err)
	}
}

func TestCapabilitiesMachineRouteEnforcesAllowNetworkAndWorkDir(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".harness", "private"), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	cfg.AllowNetwork = false
	cfg.AllowMachineRoute = true

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer app.Close()

	ctx := context.Background()

	// Register SSH target and confirm exec is blocked when AllowNetwork=false.
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "machine_route",
		"args": map[string]any{
			"action":     "register",
			"machine_id": "remote-ssh",
			"transport":  "ssh",
			"host":       "10.0.0.10",
			"user":       "ops",
		},
	}); err != nil {
		t.Fatalf("register ssh machine: %v", err)
	}
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "machine_route",
		"args": map[string]any{
			"action":     "exec",
			"machine_id": "remote-ssh",
			"command":    "uname",
		},
	}); err == nil || !strings.Contains(err.Error(), "allow_network=false") {
		t.Fatalf("expected allow_network=false error for ssh exec, got %v", err)
	}

	// Register local target (defaulting WorkspaceRoot to app workspace) and confirm .harness work_dir is blocked.
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "machine_route",
		"args": map[string]any{
			"action":     "register",
			"machine_id": "local-box",
			"transport":  "local",
		},
	}); err != nil {
		t.Fatalf("register local machine: %v", err)
	}
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "machine_route",
		"args": map[string]any{
			"action":     "exec",
			"machine_id": "local-box",
			"command":    "/bin/sh",
			"args":       []any{"-c", "pwd"},
			"work_dir":   ".harness/private",
		},
	}); err == nil || !strings.Contains(err.Error(), ".harness") {
		t.Fatalf("expected .harness confinement error for local exec, got %v", err)
	}
}
