package masking

import (
	"strings"
	"testing"
)

func TestMaskStringPsAuxNoCardFalsePositives(t *testing.T) {
	v := NewSecretVault()

	// Realistic ps aux output including VSZ/RSS pairs and decimals whose digit runs
	// would previously trigger the loose (?:\d[ -]?){13,19} Luhn matcher.
	psAux := strings.Join([]string{
		"USER         PID %CPU %MEM    VSZ   RSS TTY      STAT START   TIME COMMAND",
		"root           1  0.0  0.0  22548 13412 ?        Ss   Dec09   0:04 /sbin/init",
		"k          12345  1.2  0.5 4532015 112830366 ?   Sl   14:20   0:15 /usr/bin/node --max-old-space-size=4096 server.js",
		"k          24189  0.0  0.1 45320151 12830366 ?   S    17:40   0:00 /usr/bin/python3 worker.py --rate=0.4532015112830366",
		"k          30112  3.4  1.8 51051051 05105100 ?   Rl   17:45   1:23 /usr/local/bin/gemini-harness --timeout=4532015112830366.5",
		"k          40991  0.1  0.2 1842312 91204 ?       Ssl  Dec10   0:09 /usr/bin/containerd --id=12-4532-0151-1283-0366",
		"k          41002  0.0  0.1 991234  45120 ?       S    17:48   0:00 /usr/bin/caddy run --tag 4532-0151-1283-0366-9999",
		"k          50211  0.0  0.0 123456  78901 ?       S    17:48   0:00 ps aux",
	}, "\n")

	masked, count := v.MaskString(psAux)
	if strings.Contains(masked, "{{CARD_") {
		t.Fatalf("expected 0 {{CARD_...}} false positives in ps aux output, got:\n%s", masked)
	}
	if count != 0 {
		t.Fatalf("expected 0 masked secrets in ps aux output, got %d:\n%s", count, masked)
	}
	if masked != psAux {
		t.Fatalf("expected ps aux output unchanged")
	}
}

func TestMaskStringValidCardsMaskedAndReversible(t *testing.T) {
	cases := []struct {
		name  string
		input string
		card  string
	}{
		{
			name:  "hyphenated 4-4-4-4 Visa",
			input: "payment card=4532-0151-1283-0366 ok",
			card:  "4532-0151-1283-0366",
		},
		{
			name:  "space-separated 4-4-4-4 Visa",
			input: "card: 4532 0151 1283 0366.",
			card:  "4532 0151 1283 0366",
		},
		{
			name:  "contiguous 16-digit Visa",
			input: `{"pan":"4532015112830366"}`,
			card:  "4532015112830366",
		},
		{
			name:  "contiguous 16-digit Mastercard",
			input: "mastercard=5105105105105100",
			card:  "5105105105105100",
		},
		{
			name:  "hyphenated 4-4-4-4 Mastercard",
			input: "mc 5105-1051-0510-5100 end",
			card:  "5105-1051-0510-5100",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := NewSecretVault()
			masked, count := v.MaskString(tc.input)
			if count != 1 {
				t.Fatalf("expected 1 masked card, got %d (masked=%q)", count, masked)
			}
			if strings.Contains(masked, tc.card) {
				t.Fatalf("raw card %q leaked in masked output %q", tc.card, masked)
			}
			if !strings.Contains(masked, "{{CARD_") {
				t.Fatalf("expected {{CARD_...}} placeholder in %q", masked)
			}
			unmasked := v.UnmaskString(masked)
			if unmasked != tc.input {
				t.Fatalf("round-trip failed: got=%q want=%q", unmasked, tc.input)
			}
		})
	}
}

func TestMaskStringAdjacentCardsBothMasked(t *testing.T) {
	v := NewSecretVault()
	in := "cards: 4532015112830366,5105105105105100"
	masked, count := v.MaskString(in)
	if count != 2 {
		t.Fatalf("expected 2 masked cards, got %d (masked=%q)", count, masked)
	}
	if strings.Contains(masked, "4532015112830366") || strings.Contains(masked, "5105105105105100") {
		t.Fatalf("raw card leaked in %q", masked)
	}
	unmasked := v.UnmaskString(masked)
	if unmasked != in {
		t.Fatalf("round-trip mismatch: got %q want %q", unmasked, in)
	}
}

func TestMaskStringInvalidCardFormatsRejected(t *testing.T) {
	negatives := []struct {
		name  string
		input string
	}{
		{"failed luhn", "4532-0151-1283-0367"},
		{"non-4-4-4-4 space grouping", "45320151 12830366"},
		{"mixed separators", "4532-0151 1283-0366"},
		{"leading decimal point", "0.4532015112830366"},
		{"trailing decimal digits", "4532015112830366.25"},
		{"all same digits", "0000000000000000"},
		{"too short 12 digits", "453201511283"},
		{"too long 20 digits", "45320151128303661234"},
		{"embedded in alphanumeric", "id4532015112830366x"},
	}

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			v := NewSecretVault()
			masked, count := v.MaskString(tc.input)
			if count != 0 || masked != tc.input {
				t.Fatalf("expected no masking for %q, got count=%d masked=%q", tc.input, count, masked)
			}
		})
	}
}

func TestUnmaskValueSkipsStructuralKeys(t *testing.T) {
	v := NewSecretVault()
	secret := "sk-live-AbCdEf1234567890GhIjKlMnOp"
	tok, count := v.MaskString(secret)
	if count != 1 || tok == secret {
		t.Fatalf("failed to vault secret: count=%d tok=%q", count, tok)
	}

	args := map[string]any{
		"name":       tok,
		"session_id": "sess-" + tok,
		"project_id": tok,
		"job_id":     tok,
		"path":       "/tmp/" + tok,
	}
	unmasked, ok := v.UnmaskValue(args).(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", unmasked)
	}
	for _, skipped := range []string{"name", "session_id", "project_id", "job_id"} {
		got, _ := unmasked[skipped].(string)
		if strings.Contains(got, secret) {
			t.Fatalf("skipMaskKeys[%q] was unmasked: got %q", skipped, got)
		}
		if !strings.Contains(got, tok) {
			t.Fatalf("skipMaskKeys[%q] placeholder altered: got %q want containing %q", skipped, got, tok)
		}
	}
	if gotPath, _ := unmasked["path"].(string); gotPath != "/tmp/"+secret {
		t.Fatalf("non-skipped key path not unmasked: got %q want %q", gotPath, "/tmp/"+secret)
	}
}

func TestMaskStringReMasksKnownVaultedSecretsWithoutContext(t *testing.T) {
	v := NewSecretVault()
	secret := "OpaqueProdSecretValue98765"
	maskedLine, count := v.MaskString("API_KEY=" + secret)
	if count != 1 {
		t.Fatalf("expected 1 vaulted secret, got %d (%q)", count, maskedLine)
	}
	tok := strings.TrimPrefix(maskedLine, "API_KEY=")
	if !strings.HasPrefix(tok, "{{SECRET_") {
		t.Fatalf("unexpected token %q", tok)
	}

	// Secret echoed in a filesystem error without KEY= prefix must still be re-masked.
	errMsg := "open /nonexistent/" + secret + ": no such file or directory"
	maskedErr, errCount := v.MaskString(errMsg)
	if errCount != 1 {
		t.Fatalf("expected 1 known-secret replacement, got %d (%q)", errCount, maskedErr)
	}
	if strings.Contains(maskedErr, secret) {
		t.Fatalf("vaulted secret leaked in error string: %q", maskedErr)
	}
	if want := "open /nonexistent/" + tok + ": no such file or directory"; maskedErr != want {
		t.Fatalf("got %q want %q", maskedErr, want)
	}
}

func TestMaskValueReMasksKnownVaultedSecretsInSkipMaskKeys(t *testing.T) {
	v := NewSecretVault()
	secret := "OpaqueSessionLeakSecret42"
	maskedLine, count := v.MaskString("PASSWORD=" + secret)
	if count != 1 {
		t.Fatalf("expected 1 vaulted secret, got %d", count)
	}
	tok := strings.TrimPrefix(maskedLine, "PASSWORD=")

	// Map with skipMaskKeys containing already-vaulted plaintext secret.
	m := map[string]any{
		"name":       secret,
		"session_id": "s-" + secret,
		"sha256":     "deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567",
	}
	maskedMapAny, n := v.MaskValue(m)
	if n != 2 {
		t.Fatalf("expected 2 replacements in map, got %d", n)
	}
	maskedMap := maskedMapAny.(map[string]any)
	if maskedMap["name"] != tok {
		t.Fatalf("name not re-masked: got %q want %q", maskedMap["name"], tok)
	}
	if maskedMap["session_id"] != "s-"+tok {
		t.Fatalf("session_id not re-masked: got %q want %q", maskedMap["session_id"], "s-"+tok)
	}
	if maskedMap["sha256"] != m["sha256"] {
		t.Fatalf("sha256 unexpectedly altered: got %q", maskedMap["sha256"])
	}

	// Struct with json:"name" and json:"session_id" fields.
	type resultStruct struct {
		Name      string `json:"name"`
		SessionID string `json:"session_id"`
		SHA256    string `json:"sha256"`
	}
	st := resultStruct{
		Name:      secret,
		SessionID: "s-" + secret,
		SHA256:    "0123456789abcdef",
	}
	maskedStructAny, sn := v.MaskValue(st)
	if sn != 2 {
		t.Fatalf("expected 2 replacements in struct, got %d", sn)
	}
	maskedSt := maskedStructAny.(resultStruct)
	if maskedSt.Name != tok || maskedSt.SessionID != "s-"+tok || maskedSt.SHA256 != st.SHA256 {
		t.Fatalf("unexpected struct masking result: %+v", maskedSt)
	}
}

func TestMaskStringAWSExampleKeyExemptedAndRealKeyMasked(t *testing.T) {
	v := NewSecretVault()

	// Official AWS documentation example key contains "EXAMPLE" and is intentionally exempted.
	exampleKey := "AKIAIOSFODNN7EXAMPLE"
	exampleInput := "aws_access_key_id=" + exampleKey
	maskedExample, exampleCount := v.MaskString(exampleInput)
	if exampleCount != 0 {
		t.Fatalf("expected AWS example key to be exempted (count=0), got count=%d (%q)", exampleCount, maskedExample)
	}
	if maskedExample != exampleInput {
		t.Fatalf("expected AWS example key unchanged: got %q want %q", maskedExample, exampleInput)
	}
	if strings.Contains(maskedExample, "{{API_KEY_") {
		t.Fatalf("AWS example key must not produce placeholder: %q", maskedExample)
	}

	// Non-example AWS access key ID matching AKIA[0-9A-Z]{16} must be masked and reversible.
	realKey := "AKIA7F9K2M4Q8X1Z3W5V"
	realInput := "aws_access_key_id=" + realKey
	maskedReal, realCount := v.MaskString(realInput)
	if realCount != 1 {
		t.Fatalf("expected non-example AWS key to be masked (count=1), got count=%d (%q)", realCount, maskedReal)
	}
	if strings.Contains(maskedReal, realKey) {
		t.Fatalf("non-example AWS key leaked in masked output: %q", maskedReal)
	}
	if !strings.Contains(maskedReal, "{{API_KEY_") {
		t.Fatalf("expected {{API_KEY_...}} placeholder in %q", maskedReal)
	}
	if unmasked := v.UnmaskString(maskedReal); unmasked != realInput {
		t.Fatalf("round-trip failed: got %q want %q", unmasked, realInput)
	}
}
