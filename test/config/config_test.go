package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestConfigPrecedenceAndEnvHandling(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".harness", "config.toml")
	if err := os.WriteFile(path, []byte("port=9876\ntool_mode='legacy'\npi_extension_paths=['ext/a']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		config.EnvPrefix + "WORKSPACE_ROOT":     other,
		config.EnvPrefix + "ALLOW_GPU":          "off",
		config.EnvPrefix + "PORT":               "9877",
		config.EnvPrefix + "-":                  "ignored-dash-field",
		config.EnvPrefix + "PI_EXTENSION_PATHS": "   ,   ",
	}
	cfg, gotPath, err := config.Load(root, "", func(key string) string { return env[key] })
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if gotPath != path || cfg.WorkspaceRoot != root || cfg.Port != 9877 || cfg.ToolMode != "legacy" || cfg.AllowGPU {
		t.Fatalf("incorrect precedence: %+v %s", cfg, gotPath)
	}
	if cfg.UnixSocket != "" || cfg.TrustedProxy {
		t.Fatalf("toml:\"-\" fields must not be populated from env: %+v", cfg)
	}
	if !slices.Equal(cfg.PiExtensionPaths, []string{"ext/a"}) {
		t.Fatalf("whitespace slice env var overwrote configured slice: %v", cfg.PiExtensionPaths)
	}
}

func TestConfigRejectsUndecodedKeysAndNonLoopbackCDP(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".harness", "config.toml")
	if err := os.WriteFile(path, []byte("typo_key = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.Load(root, path, nil); err == nil || !strings.Contains(err.Error(), "typo_key") {
		t.Fatalf("expected error for undecoded TOML key, got %v", err)
	}

	cfg := config.Default()
	cfg.CDPURL = "http://example.com:9222"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected Validate to reject non-loopback CDP URL")
	}
}

func TestExecutionModeHelpers(t *testing.T) {
	if config.ExecutionMode("").Normalize() != config.ModeHost {
		t.Fatal("empty mode must normalize to native host mode")
	}
	if !config.ModeHost.IsHost() || !config.ExecutionMode("").IsHost() {
		t.Fatal("unexpected IsHost result")
	}
	if config.ExecutionMode("sandbox").Valid() {
		t.Fatal("removed sandbox execution mode must not be valid")
	}
	if !config.Default().IsHostMode() {
		t.Fatal("Default config must run in native host mode")
	}
}
