package config_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestTrustedProxyTokenEnvHandling(t *testing.T) {
	t.Run("unset leaves token empty", func(t *testing.T) {
		cfg, _, err := config.Load(t.TempDir(), "", nil)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.TrustedProxyToken != "" {
			t.Fatalf("TrustedProxyToken = %q, want empty", cfg.TrustedProxyToken)
		}
	})

	t.Run("empty string disables token mode", func(t *testing.T) {
		env := map[string]string{config.EnvPrefix + "TRUSTED_PROXY_TOKEN": ""}
		cfg, _, err := config.Load(t.TempDir(), "", func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.TrustedProxyToken != "" {
			t.Fatalf("TrustedProxyToken = %q, want empty", cfg.TrustedProxyToken)
		}
	})

	t.Run("padded token is trimmed", func(t *testing.T) {
		env := map[string]string{config.EnvPrefix + "TRUSTED_PROXY_TOKEN": "  proxy-shared-secret \t\n"}
		cfg, _, err := config.Load(t.TempDir(), "", func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.TrustedProxyToken != "proxy-shared-secret" {
			t.Fatalf("TrustedProxyToken = %q, want %q", cfg.TrustedProxyToken, "proxy-shared-secret")
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "spaces", raw: "   "},
		{name: "tabs and newline", raw: "\t\n "},
	} {
		t.Run("whitespace-only rejected: "+tc.name, func(t *testing.T) {
			env := map[string]string{config.EnvPrefix + "TRUSTED_PROXY_TOKEN": tc.raw}
			_, _, err := config.Load(t.TempDir(), "", func(k string) string { return env[k] })
			if err == nil {
				t.Fatalf("expected error for whitespace-only %sTRUSTED_PROXY_TOKEN", config.EnvPrefix)
			}
			if !strings.Contains(err.Error(), config.EnvPrefix+"TRUSTED_PROXY_TOKEN") {
				t.Fatalf("error %q must mention %sTRUSTED_PROXY_TOKEN", err.Error(), config.EnvPrefix)
			}
		})
	}
}
