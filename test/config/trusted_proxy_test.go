package config_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestTrustedProxyTokenEnvHandling(t *testing.T) {
	tokenEnv := config.EnvPrefix + "TRUSTED_PROXY_TOKEN"
	valid32 := "abcdefghijklmnopqrstuvwxyz012345"
	short31 := valid32[:31]

	t.Run("unset leaves token empty", func(t *testing.T) {
		ws := t.TempDir()
		cfg, _, err := config.Load(ws, "", nil)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.TrustedProxyToken != "" {
			t.Fatalf("TrustedProxyToken = %q, want empty", cfg.TrustedProxyToken)
		}
		prov, err := config.LoadWithProvenance(ws, "", nil, nil)
		if err != nil {
			t.Fatalf("LoadWithProvenance failed: %v", err)
		}
		if prov.Effective.TrustedProxyToken != "" {
			t.Fatalf("LoadWithProvenance TrustedProxyToken = %q, want empty", prov.Effective.TrustedProxyToken)
		}
	})

	t.Run("empty string disables token mode", func(t *testing.T) {
		ws := t.TempDir()
		env := map[string]string{tokenEnv: ""}
		envFn := func(k string) string { return env[k] }
		cfg, _, err := config.Load(ws, "", envFn)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.TrustedProxyToken != "" {
			t.Fatalf("TrustedProxyToken = %q, want empty", cfg.TrustedProxyToken)
		}
		prov, err := config.LoadWithProvenance(ws, "", envFn, nil)
		if err != nil {
			t.Fatalf("LoadWithProvenance failed: %v", err)
		}
		if prov.Effective.TrustedProxyToken != "" {
			t.Fatalf("LoadWithProvenance TrustedProxyToken = %q, want empty", prov.Effective.TrustedProxyToken)
		}
	})

	t.Run("padded valid token is trimmed in Load and LoadWithProvenance", func(t *testing.T) {
		ws := t.TempDir()
		env := map[string]string{tokenEnv: "  " + valid32 + " \t\n"}
		envFn := func(k string) string { return env[k] }
		cfg, _, err := config.Load(ws, "", envFn)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.TrustedProxyToken != valid32 {
			t.Fatalf("TrustedProxyToken = %q, want %q", cfg.TrustedProxyToken, valid32)
		}
		prov, err := config.LoadWithProvenance(ws, "", envFn, nil)
		if err != nil {
			t.Fatalf("LoadWithProvenance failed: %v", err)
		}
		if prov.Effective.TrustedProxyToken != valid32 {
			t.Fatalf("LoadWithProvenance TrustedProxyToken = %q, want %q", prov.Effective.TrustedProxyToken, valid32)
		}
		if _, leaked := prov.EnvOverrides["trusted_proxy_token"]; leaked {
			t.Fatalf("trusted_proxy_token must not appear in Provenance.EnvOverrides")
		}
		for _, spec := range config.Schema() {
			if spec.Key == "trusted_proxy_token" {
				t.Fatalf("trusted_proxy_token must stay excluded from config.Schema()")
			}
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "spaces", raw: "   "},
		{name: "tabs and newline", raw: "\t\n "},
		{name: "31 bytes", raw: short31},
		{name: "dot", raw: valid32[:15] + "." + valid32[16:]},
		{name: "comma", raw: valid32[:15] + "," + valid32[16:]},
		{name: "semicolon", raw: valid32[:15] + ";" + valid32[16:]},
		{name: "internal space", raw: valid32[:15] + " " + valid32[16:]},
		{name: "slash", raw: valid32[:15] + "/" + valid32[16:]},
	} {
		t.Run("invalid rejected in Load and LoadWithProvenance: "+tc.name, func(t *testing.T) {
			ws := t.TempDir()
			env := map[string]string{tokenEnv: tc.raw}
			envFn := func(k string) string { return env[k] }
			if _, _, err := config.Load(ws, "", envFn); err == nil {
				t.Fatalf("Load accepted invalid %s (%q)", tokenEnv, tc.raw)
			} else if !strings.Contains(err.Error(), tokenEnv) {
				t.Fatalf("Load error %q must mention %s", err.Error(), tokenEnv)
			}
			if _, err := config.LoadWithProvenance(ws, "", envFn, nil); err == nil {
				t.Fatalf("LoadWithProvenance accepted invalid %s (%q)", tokenEnv, tc.raw)
			} else if !strings.Contains(err.Error(), tokenEnv) {
				t.Fatalf("LoadWithProvenance error %q must mention %s", err.Error(), tokenEnv)
			}
		})
	}
}
