package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestCanonicalSchemaCoversAll35TOMLKeys(t *testing.T) {
	rt := reflect.TypeOf(config.Config{})
	tomlKeys := make(map[string]bool)
	for i := 0; i < rt.NumField(); i++ {
		key, _, _ := strings.Cut(rt.Field(i).Tag.Get("toml"), ",")
		if key == "" || key == "-" {
			continue
		}
		tomlKeys[key] = true
	}
	if len(tomlKeys) != 35 {
		t.Fatalf("expected 35 TOML keys on config.Config, got %d", len(tomlKeys))
	}

	schema := config.Schema()
	if len(schema) != len(tomlKeys) {
		t.Fatalf("schema has %d keys, config.Config has %d", len(schema), len(tomlKeys))
	}
	seen := make(map[string]bool, len(schema))
	for _, spec := range schema {
		if !tomlKeys[spec.Key] {
			t.Errorf("schema key %q not present on config.Config", spec.Key)
		}
		if seen[spec.Key] {
			t.Errorf("duplicate schema key %q", spec.Key)
		}
		seen[spec.Key] = true
		if spec.Label == "" || spec.Description == "" || spec.Group == "" || spec.Type == "" {
			t.Errorf("incomplete metadata for key %q: %+v", spec.Key, spec)
		}
		if spec.Key == "tunnel_name" && (!spec.ReadOnly || !spec.Deprecated) {
			t.Errorf("tunnel_name must be deprecated and read-only")
		}
	}
	for k := range tomlKeys {
		if !seen[k] {
			t.Errorf("config.Config TOML key %q missing from Schema()", k)
		}
	}

	byKey := config.SchemaByKey()
	tbEnable := byKey["enable_team_board"]
	if tbEnable.Group != "teamboard" || tbEnable.EnvVar != "GEMINI_HARNESS_ENABLE_TEAM_BOARD" || tbEnable.Default != false {
		t.Errorf("unexpected enable_team_board spec: %+v", tbEnable)
	}
	tbMax := byKey["team_board_max_messages"]
	if tbMax.Group != "teamboard" || tbMax.EnvVar != "GEMINI_HARNESS_TEAM_BOARD_MAX_MESSAGES" || tbMax.Default != 500 ||
		tbMax.Min == nil || *tbMax.Min != 50 || tbMax.Max == nil || *tbMax.Max != 5000 {
		t.Errorf("unexpected team_board_max_messages spec: %+v", tbMax)
	}
	tbLease := byKey["team_board_default_lease_sec"]
	if tbLease.Group != "teamboard" || tbLease.EnvVar != "GEMINI_HARNESS_TEAM_BOARD_DEFAULT_LEASE_SEC" || tbLease.Default != 900 ||
		tbLease.Min == nil || *tbLease.Min != 30 || tbLease.Max == nil || *tbLease.Max != 86400 {
		t.Errorf("unexpected team_board_default_lease_sec spec: %+v", tbLease)
	}
}

func TestSettingsProvenanceEnvCLINeverPersistedAndTriState(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, ".harness", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	initial := "allow_git = false\nallow_network = false\nmax_output_chars = 15000\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o640); err != nil {
		t.Fatal(err)
	}

	envMap := map[string]string{
		"GEMINI_HARNESS_ALLOW_NETWORK": "true",
		"GEMINI_HARNESS_PORT":          "9999",
	}
	envFn := func(k string) string { return envMap[k] }
	cliOv := map[string]config.CLIOverride{
		"host": {Flag: "--host", Value: "127.0.0.2"},
	}

	prov, err := config.LoadWithProvenance(root, cfgPath, envFn, cliOv)
	if err != nil {
		t.Fatalf("LoadWithProvenance: %v", err)
	}
	snap := config.BuildSnapshot(prov, prov.Effective, nil)
	if snap.KeyCount != 29 {
		t.Fatalf("expected 29 active host-mode fields in snapshot (6 legacy desktop keys hidden), got %d", snap.KeyCount)
	}
	// Enabling desktop mode should reveal all 35 keys.
	provDesktop := prov
	provDesktop.Persisted.DisableDesktop = false
	provDesktop.Effective.DisableDesktop = false
	desktopSnap := config.BuildSnapshot(provDesktop, provDesktop.Effective, nil)
	if desktopSnap.KeyCount != 35 {
		t.Fatalf("expected 35 fields when desktop mode is enabled, got %d", desktopSnap.KeyCount)
	}

	byKey := map[string]config.FieldView{}
	for _, f := range snap.Fields {
		byKey[f.Key] = f
	}
	if !byKey["allow_network"].OverriddenByEnv || byKey["allow_network"].Source != config.SourceEnv {
		t.Fatalf("expected allow_network to be env-overridden, got %+v", byKey["allow_network"])
	}
	if !byKey["host"].OverriddenByCLI || byKey["host"].Source != config.SourceCLI {
		t.Fatalf("expected host to be CLI-overridden, got %+v", byKey["host"])
	}
	if byKey["max_output_chars"].Source != config.SourceFile {
		t.Fatalf("expected max_output_chars source=file, got %s", byKey["max_output_chars"].Source)
	}
	if byKey["enable_workflow_v2"].PersistedValue != nil {
		t.Fatalf("expected unset tri-state enable_workflow_v2=nil, got %v", byKey["enable_workflow_v2"].PersistedValue)
	}

	// Patch allow_git (live) and enable_workflow_v2=true (tri-state), and save.
	res, err := config.ApplyPatch(root, cfgPath, prov.Revision, map[string]any{
		"allow_git":          true,
		"enable_workflow_v2": true,
	}, envFn, cliOv, false)
	if err != nil || !res.Valid {
		t.Fatalf("ApplyPatch failed: err=%v val=%+v", err, res.Validation)
	}

	// Verify file permissions preserved (0640).
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("expected file mode 0640 preserved, got %o", info.Mode().Perm())
	}

	// Reload without env/CLI to verify env (port=9999, allow_network=true) and CLI (host=127.0.0.2) were NOT persisted!
	persistedOnly, err := config.LoadWithProvenance(root, cfgPath, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if persistedOnly.Persisted.Port == 9999 || persistedOnly.Persisted.AllowNetwork {
		t.Fatalf("env overrides leaked into config.toml: port=%d allow_network=%v", persistedOnly.Persisted.Port, persistedOnly.Persisted.AllowNetwork)
	}
	if persistedOnly.Persisted.Host == "127.0.0.2" {
		t.Fatalf("CLI override leaked into config.toml: host=%s", persistedOnly.Persisted.Host)
	}
	if !persistedOnly.Persisted.AllowGit {
		t.Fatalf("expected allow_git=true persisted")
	}
	if persistedOnly.Persisted.EnableWorkflowV2 == nil || !*persistedOnly.Persisted.EnableWorkflowV2 {
		t.Fatalf("expected enable_workflow_v2=true persisted")
	}

	// Stale revision must fail with ErrRevisionConflict.
	_, err = config.ApplyPatch(root, cfgPath, prov.Revision, map[string]any{"allow_git": false}, envFn, cliOv, false)
	if !errors.Is(err, config.ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}
}

func TestInvalidPatchRejectedWithoutPartialWrites(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, ".harness", "config.toml")
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	if err := config.WritePreservingMode(cfg, cfgPath); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rev, _, _ := config.FileRevision(cfgPath)

	// Invalid cross-field (max_timeout_sec < default_timeout_sec) + read-only tunnel_name + bad cdp_url + out-of-range teamboard bounds.
	res, err := config.ApplyPatch(root, cfgPath, rev, map[string]any{
		"allow_git":                    true,
		"default_timeout_sec":          500,
		"max_timeout_sec":              100,
		"cdp_url":                      "https://example.com:9222",
		"tunnel_name":                  "forbidden-edit",
		"team_board_max_messages":      10,
		"team_board_default_lease_sec": 5,
	}, nil, nil, false)
	if err != nil {
		t.Fatalf("unexpected hard error: %v", err)
	}
	if res.Valid {
		t.Fatalf("expected invalid patch to be rejected")
	}
	if res.Validation.FieldErrors["cdp_url"] == "" || res.Validation.FieldErrors["tunnel_name"] == "" ||
		res.Validation.FieldErrors["team_board_max_messages"] == "" || res.Validation.FieldErrors["team_board_default_lease_sec"] == "" {
		t.Fatalf("expected field errors for cdp_url, tunnel_name, and teamboard bounds, got %+v", res.Validation.FieldErrors)
	}
	afterBytes, _ := os.ReadFile(cfgPath)
	if string(beforeBytes) != string(afterBytes) {
		t.Fatalf("config.toml was mutated despite invalid patch")
	}
}
