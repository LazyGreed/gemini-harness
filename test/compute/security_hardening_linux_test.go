//go:build linux

package compute_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func TestLoadProfileRejectsPermissivePermissionsAndHidesSecretsFromArgv(t *testing.T) {
	e := engine(t, nil)
	profilePath := filepath.Join(e.Root(), ".harness", "private", "scoped_env.json")
	secretVal := "super-secret-profile-value-xyz"
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, []byte(`{"sec":{"MY_SECRET":"`+secretVal+`"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profilePath, 0o644); err != nil {
		t.Fatal(err)
	}

	// Mode 0644 must be rejected.
	if _, err := e.Call(context.Background(), "shell_exec", map[string]any{
		"command":     `printf '%s' "$MY_SECRET"`,
		"env_profile": "sec",
	}); err == nil {
		t.Fatal("expected mode 0644 scoped_env.json to be rejected")
	}

	// Tightening to 0600 must allow execution.
	if err := os.Chmod(profilePath, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, err := e.Command(context.Background(), compute.Request{
		Command:    `printf '%s' "$MY_SECRET"`,
		EnvProfile: "sec",
	})
	if err != nil {
		t.Fatalf("Command with 0600 scoped_env.json failed: %v", err)
	}
	compute.ReleaseCommandFiles(cmd)
	for _, arg := range cmd.Args {
		if strings.Contains(arg, secretVal) {
			t.Fatalf("EnvProfile secret leaked into command argv: %q", arg)
		}
	}

	r := call(t, e, "shell_exec", map[string]any{
		"command":     `printf '%s' "$MY_SECRET"`,
		"env_profile": "sec",
	})
	if r["stdout"] != secretVal {
		t.Fatalf("expected stdout=%q, got %+v", secretVal, r)
	}
}

func TestSpillFileMasksSecretsBeforeWritingToDisk(t *testing.T) {
	e := engine(t, nil)
	secret := "sk-live-ComputeSpillMaskingSecret9876543210"
	r := call(t, e, "shell_exec", map[string]any{
		"command": `printf 'token=` + secret + `\n'; head -c 20000 /dev/zero | tr '\000' A`,
	})
	spillPath, _ := r["spill_path"].(string)
	if spillPath == "" {
		t.Fatalf("expected spill_path to be populated, got %+v", r)
	}
	defer os.Remove(spillPath)

	raw, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("read spill file: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("raw secret leaked into spill file %s", spillPath)
	}
	if !strings.Contains(string(raw), "{{API_KEY_") {
		t.Fatalf("expected masked placeholder in spill file, got prefix: %q", string(raw[:min(len(raw), 120)]))
	}
}
