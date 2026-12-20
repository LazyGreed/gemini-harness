package masking_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestSecretVaultIgnoresCodeSyntaxAndMasksRealAssignments(t *testing.T) {
	v := masking.NewSecretVault()

	noMask := []struct {
		name  string
		input string
	}{
		{"rust worker_secret Option", "pub worker_secret: Option<String>"},
		{"rust api_key Option", "pub api_key: Option<String>"},
		{"rust secret_key Vec", "secret_key: Vec<u8>"},
		{"rust auth_token Result", "auth_token: Result<String, Error>"},
		{"rust client_secret HashMap", "client_secret: HashMap<String, String>"},
		{"rust password ref str", "password: &'static str"},
		{"ts union spaced", "api_key: string | null"},
		{"ts union unspaced", "api_key: string|undefined"},
		{"pascal case type identifier", "client_secret: SecretValueIdentifier"},
		{"snake case identifier", "auth_token: default_auth_token"},
	}
	for _, tc := range noMask {
		t.Run("no_mask/"+tc.name, func(t *testing.T) {
			masked, n := v.MaskString(tc.input)
			if n != 0 || masked != tc.input {
				t.Fatalf("expected no masking for %q, got count=%d masked=%q", tc.input, n, masked)
			}
		})
	}

	mustMask := []struct {
		name   string
		input  string
		secret string
	}{
		{"mixed alphanumeric env", "api_key=ProdLiveSecretValue98765", "ProdLiveSecretValue98765"},
		{"hex token assignment", "auth_token=9f86d081884c7d659a2feaa0c55ad015", "9f86d081884c7d659a2feaa0c55ad015"},
		{"quoted passphrase assignment", `password="correct-horse-battery-staple"`, "correct-horse-battery-staple"},
		{"quoted secret with angle brackets and pipe", `password="my|pass<word>"`, "my|pass<word>"},
		{"single-quoted secret with leading ampersand", `api_secret='&lead_secret_val'`, "&lead_secret_val"},
		{"unquoted lowercase hyphen passphrase", "password=correct-horse-battery-staple", "correct-horse-battery-staple"},
		{"unquoted lowercase hyphen webhook secret", "WEBHOOK_SECRET=whsec-prod-secret-value", "whsec-prod-secret-value"},
		{"unquoted lowercase non-underscore symbol secret", "password=alpha!beta@gamma", "alpha!beta@gamma"},
		{"webhook secret assignment", "WEBHOOK_SECRET=whsec_1234567890abcdef12345678", "whsec_1234567890abcdef12345678"},
	}
	for _, tc := range mustMask {
		t.Run("mask/"+tc.name, func(t *testing.T) {
			masked, n := v.MaskString(tc.input)
			if n != 1 {
				t.Fatalf("expected 1 masked secret for %q, got count=%d masked=%q", tc.input, n, masked)
			}
			if strings.Contains(masked, tc.secret) {
				t.Fatalf("secret %q leaked in %q", tc.secret, masked)
			}
			if got := v.UnmaskString(masked); got != tc.input {
				t.Fatalf("round-trip failed: got %q want %q", got, tc.input)
			}
		})
	}
}
