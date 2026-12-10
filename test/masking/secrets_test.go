package masking_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestSecretVaultMaskAndUnmaskRoundTrip(t *testing.T) {
	v := masking.NewSecretVault()
	raw := strings.Join([]string{
		"OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz1234567890",
		"GITHUB_TOKEN=ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD",
		"DATABASE_URL=postgres://admin:SuperSecretPass99@db.internal:5432/app",
		"Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"SAFE_DUMMY=your_api_key_here",
	}, "\n")

	masked, count := v.MaskString(raw)
	if count == 0 {
		t.Fatalf("expected secrets to be masked")
	}
	for _, secret := range []string{
		"sk-proj-abcdefghijklmnopqrstuvwxyz1234567890",
		"ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD",
		"SuperSecretPass99",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
	} {
		if strings.Contains(masked, secret) {
			t.Fatalf("masked output still leaks secret %q:\n%s", secret, masked)
		}
	}
	if !strings.Contains(masked, "your_api_key_here") {
		t.Fatalf("expected dummy placeholder to remain unmasked:\n%s", masked)
	}
	if !strings.Contains(masked, "{{") || !strings.Contains(masked, "}}") {
		t.Fatalf("expected {{KIND_hash}} placeholders in masked output:\n%s", masked)
	}

	restored := v.UnmaskString(masked)
	if restored != raw {
		t.Fatalf("round-trip mismatch:\ngot:\n%s\nwant:\n%s", restored, raw)
	}

	// Structured value masking/unmasking
	payload := map[string]any{
		"env": map[string]any{
			"token": "ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD",
		},
		"list": []any{"sk-proj-abcdefghijklmnopqrstuvwxyz1234567890", "plain"},
	}
	maskedVal, n := v.MaskValue(payload)
	if n == 0 {
		t.Fatalf("expected MaskValue to mask secrets")
	}
	unmaskedVal := v.UnmaskValue(maskedVal)
	envMap := unmaskedVal.(map[string]any)["env"].(map[string]any)
	if envMap["token"] != "ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD" {
		t.Fatalf("structured round-trip failed: %#v", envMap["token"])
	}
	if stats := v.Stats(); stats.VaultedSecrets < 4 {
		t.Fatalf("expected >=4 unique secrets tracked, got %+v", stats)
	}
}

func TestSecretVaultUnquotedAPISecretAndRepeatedDummySkip(t *testing.T) {
	v := masking.NewSecretVault()
	raw := "api_secret=ProdLiveSecretValue98765\nFAKE_KEY=sk-xxxxxxxxxxxxxxxxxxxxxxxxxxxx\n"
	masked, n := v.MaskString(raw)
	if n == 0 {
		t.Fatalf("expected api_secret to be masked")
	}
	if strings.Contains(masked, "ProdLiveSecretValue98765") {
		t.Fatalf("unquoted api_secret leaked:\n%s", masked)
	}
	if !strings.Contains(masked, "sk-xxxxxxxxxxxxxxxxxxxxxxxxxxxx") {
		t.Fatalf("repeated-character dummy sk-xxxx... should not be masked:\n%s", masked)
	}
	if got := v.UnmaskString(masked); got != raw {
		t.Fatalf("round-trip mismatch:\ngot:  %q\nwant: %q", got, raw)
	}
}
