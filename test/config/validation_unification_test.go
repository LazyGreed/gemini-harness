package config_test

import (
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestValidateMatchesValidateDetailed(t *testing.T) {
	validBase := func(t *testing.T) config.Config {
		t.Helper()
		cfg := config.Default()
		cfg.WorkspaceRoot = t.TempDir()
		return cfg
	}

	cases := []struct {
		name   string
		mutate func(*config.Config)
		field  string
	}{
		{"invalid tool_profile", func(c *config.Config) { c.ToolProfile = "bogus" }, "tool_profile"},
		{"default_timeout_sec exceeds max", func(c *config.Config) { c.DefaultTimeoutSec = 86401; c.MaxTimeoutSec = 90000 }, "default_timeout_sec"},
		{"max_timeout_sec exceeds max", func(c *config.Config) { c.MaxTimeoutSec = 604801 }, "max_timeout_sec"},
		{"max_running_jobs exceeds max", func(c *config.Config) { c.MaxRunningJobs = 257 }, "max_running_jobs"},
		{"max_queued_jobs exceeds max", func(c *config.Config) { c.MaxQueuedJobs = 4097 }, "max_queued_jobs"},
		{"cua_max_image_width exceeds max", func(c *config.Config) { c.CuaMaxImageWidth = 7681 }, "cua_max_image_width"},
		{"invalid static_redirect_uris", func(c *config.Config) { c.StaticRedirectURIs = []string{"://bad"} }, "static_redirect_uris"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validBase(t)
			tc.mutate(&cfg)
			res := cfg.ValidateDetailed()
			if res.Valid {
				t.Fatalf("expected ValidateDetailed to reject %s", tc.name)
			}
			if _, ok := res.FieldErrors[tc.field]; !ok {
				t.Fatalf("expected FieldErrors[%q], got %+v", tc.field, res.FieldErrors)
			}
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected Validate() to reject %s", tc.name)
			}
		})
	}

	// Cross-field check: trust_cloudflare with non-loopback host rejected by both.
	t.Run("trust_cloudflare requires loopback host", func(t *testing.T) {
		cfg := validBase(t)
		cfg.Host = "0.0.0.0"
		cfg.TrustCloudflare = true
		if cfg.ValidateDetailed().Valid {
			t.Fatal("expected ValidateDetailed to reject non-loopback host with trust_cloudflare=true")
		}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected Validate() to reject non-loopback host with trust_cloudflare=true")
		}
	})

	// ApplyPatch must reject invalid tool_profile instead of saving broken config.toml.
	t.Run("ApplyPatch rejects invalid tool_profile", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := filepath.Join(root, ".harness", "config.toml")
		res, err := config.ApplyPatch(root, cfgPath, "", map[string]any{"tool_profile": "invalid"}, nil, nil, false)
		if err != nil {
			t.Fatalf("ApplyPatch unexpected error: %v", err)
		}
		if res.Valid {
			t.Fatal("expected ApplyPatch to reject invalid tool_profile")
		}
		if _, ok := res.Validation.FieldErrors["tool_profile"]; !ok {
			t.Fatalf("expected tool_profile field error, got %+v", res.Validation.FieldErrors)
		}
	})
}
