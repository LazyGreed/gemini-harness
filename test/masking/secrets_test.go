package masking_test

import (
	"encoding/json"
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

func TestSecretVaultMaskValueStructsPointersAndTypedSlices(t *testing.T) {
	v := masking.NewSecretVault()

	type nestedHit struct {
		Excerpt string `json:"excerpt"`
		Source  string `json:"source"`
	}
	type diffResult struct {
		Text     string            `json:"text"`
		SHA256   string            `json:"sha256"`
		Hits     []nestedHit       `json:"hits"`
		Metadata map[string]string `json:"metadata"`
		unexp    string
	}

	secretKey := "sk-live-AbCdEfGhIjKlMnOpQrStUvWx"
	skipSecret := "sk-proj-skipmaskfield9876543210abcdef"
	secretTok := "ghp_1234567890abcdefABCDEF1234567890"
	orig := &diffResult{
		Text:   "diff line: OPENAI_API_KEY=" + secretKey,
		SHA256: skipSecret, // skipMaskKeys protects sha256 from regex matching
		Hits: []nestedHit{
			{Excerpt: "token=" + secretTok, Source: "git:diff"},
		},
		Metadata: map[string]string{
			"note": "key=" + secretKey,
		},
		unexp: "internal",
	}

	maskedAny, count := v.MaskValue(orig)
	if count < 3 {
		t.Fatalf("expected >=3 masked secrets across struct/slice/map, got %d", count)
	}
	maskedPtr, ok := maskedAny.(*diffResult)
	if !ok {
		t.Fatalf("expected *diffResult preserved, got %T", maskedAny)
	}
	// Original struct must not be mutated.
	if !strings.Contains(orig.Text, secretKey) || !strings.Contains(orig.Hits[0].Excerpt, secretTok) {
		t.Fatalf("original struct was mutated")
	}
	if strings.Contains(maskedPtr.Text, secretKey) {
		t.Fatalf("struct Text leaked secret: %q", maskedPtr.Text)
	}
	if strings.Contains(maskedPtr.Hits[0].Excerpt, secretTok) {
		t.Fatalf("typed slice element leaked secret: %q", maskedPtr.Hits[0].Excerpt)
	}
	if strings.Contains(maskedPtr.Metadata["note"], secretKey) {
		t.Fatalf("typed map leaked secret: %q", maskedPtr.Metadata["note"])
	}
	if maskedPtr.SHA256 != skipSecret {
		t.Fatalf("skipMaskKeys field SHA256 should remain untouched, got %q", maskedPtr.SHA256)
	}
	rawJSON, err := json.Marshal(maskedPtr)
	if err != nil {
		t.Fatalf("json.Marshal(maskedPtr): %v", err)
	}
	// Verify JSON marshaling works cleanly and does not leak secrets outside skipped fields.
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if strings.Contains(decoded["text"].(string), secretKey) {
		t.Fatalf("marshaled JSON text leaked secret: %s", string(rawJSON))
	}

	// Non-pointer struct value also masks cleanly.
	valMasked, n := v.MaskValue(*orig)
	if n < 3 {
		t.Fatalf("expected >=3 masked secrets on value struct, got %d", n)
	}
	if _, ok := valMasked.(diffResult); !ok {
		t.Fatalf("expected diffResult preserved, got %T", valMasked)
	}
}

func TestSecretVaultFalsePositiveTightening(t *testing.T) {
	v := masking.NewSecretVault()

	noMaskCases := []struct {
		name  string
		input string
	}{
		{"unix ms timestamp", "ts=1733900000123"},
		{"bare luhn visa without context", "snowflake_id=4532015112830366"},
		{"bare 18-digit snowflake", "discord_id=123456789012345678"},
		{"non-card IIN with dashes", "order=1234-5678-9012-3452"},
		{"code expression method call", "api_key = config.GetAPIKey()"},
		{"code expression index access", "api_secret = cfg.Secrets[0]"},
		{"code expression scope resolution", "client_secret = auth::get_secret"},
		{"code expression arrow function", "webhook_secret = () => loadSecret"},
	}
	for _, tc := range noMaskCases {
		t.Run("no_mask/"+tc.name, func(t *testing.T) {
			masked, n := v.MaskString(tc.input)
			if n != 0 || masked != tc.input {
				t.Fatalf("expected no masking for %q, got count=%d masked=%q", tc.input, n, masked)
			}
		})
	}

	maskCases := []struct {
		name   string
		input  string
		secret string
	}{
		{"visa with dashes", "4532-0151-1283-0366", "4532-0151-1283-0366"},
		{"visa bare with card keyword", "payment_card=4532015112830366", "4532015112830366"},
		{"mastercard 2-series with context", "billing mastercard 2221000000000009", "2221000000000009"},
		{"amex with dashes", "3782-822463-10005", "3782-822463-10005"},
		{"discover with pan keyword", `{"pan":"6011111111111117"}`, "6011111111111117"},
		{"sendgrid key with dots", "SG.abcdefghijklmnopqrstuv.1234567890abcdefghijkl", "SG.abcdefghijklmnopqrstuv.1234567890abcdefghijkl"},
		{"real generic secret assignment", "api_key = real_prod_key_987654321", "real_prod_key_987654321"},
	}
	for _, tc := range maskCases {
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
