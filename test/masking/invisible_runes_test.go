package masking_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestMaskStringPreservesInvisibleRunesWhenNoSecretMatches(t *testing.T) {
	v := masking.NewSecretVault()

	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "hints_zero_emoji_zwj",
			input: "family 👨‍👩‍👧‍👦 ok",
		},
		{
			name:  "hints_zero_khmer_zwsp_zwnj_zwj",
			input: "ខ្ញុំ\u200B\u200C\u200Dសាកល្បង",
		},
		{
			name:  "hints_zero_persian_zwnj",
			input: "می‌خواهم",
		},
		{
			name:  "hints_nonzero_total_zero_colon",
			input: "foo: bar 👨‍👩‍👧‍👦 می‌خواهم ខ្ញុំ\u200C\u200D",
		},
		{
			name:  "hints_nonzero_total_zero_non_luhn_digits",
			input: "ref 1234567890123 👨‍👩‍👧‍👦 می‌خواهم",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, n := v.MaskString(tc.input)
			if n != 0 {
				t.Fatalf("expected count=0, got %d (out=%q)", n, got)
			}
			if got != tc.input {
				t.Fatalf("expected input unchanged:\nwant: %q\ngot:  %q", tc.input, got)
			}
		})
	}
}

func TestMaskStringMasksObfuscatedSecretAndPreservesAdjacentInvisibleRunes(t *testing.T) {
	v := masking.NewSecretVault()

	cleanSecret := "sk-proj-AbCdEf1234567890GhIjKlMnOp"
	obfuscatedSecret := "sk-\u200Bproj-AbCdEf\u200D1234567890GhIjKlMnOp"
	prefix := "می‌خواهم\u200D"
	suffix := "\u200D👨‍👩‍👧‍👦 ខ្ញុំ\u200C\u200D"

	input := prefix + obfuscatedSecret + suffix
	masked, n := v.MaskString(input)
	if n != 1 {
		t.Fatalf("expected count=1, got %d (masked=%q)", n, masked)
	}
	if !strings.HasPrefix(masked, prefix) {
		t.Fatalf("prefix corrupted: want prefix %q, got %q", prefix, masked)
	}
	if !strings.HasSuffix(masked, suffix) {
		t.Fatalf("suffix corrupted: want suffix %q, got %q", suffix, masked)
	}
	if strings.Contains(masked, "AbCdEf") || strings.Contains(masked, "GhIjKlMnOp") {
		t.Fatalf("secret leaked in masked output: %q", masked)
	}

	unmasked := v.UnmaskString(masked)
	wantUnmasked := prefix + cleanSecret + suffix
	if unmasked != wantUnmasked {
		t.Fatalf("UnmaskString mismatch:\nwant: %q\ngot:  %q", wantUnmasked, unmasked)
	}
}

func TestMaskStringMasksKnownVaultedSecretWithInjectedInvisibleRunes(t *testing.T) {
	v := masking.NewSecretVault()

	cleanSecret := "ghp_aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uVwXyZ"
	firstMasked, n := v.MaskString("token=" + cleanSecret)
	if n != 1 {
		t.Fatalf("initial vault failed: n=%d masked=%q", n, firstMasked)
	}
	tok := strings.TrimPrefix(firstMasked, "token=")

	obfuscated := "ghp_aB1\u200BcD2\u200DeF3gH4iJ5kL6mN7oP8qR9sT0uVwXyZ"
	prefix := "می‌خواهم\u200D"
	suffix := "\u200D👨‍👩‍👧‍👦"
	input := prefix + obfuscated + suffix

	got, n := v.MaskString(input)
	if n != 1 {
		t.Fatalf("expected known vaulted secret to be masked once, got %d (out=%q)", n, got)
	}
	want := prefix + tok + suffix
	if got != want {
		t.Fatalf("masked output mismatch:\nwant: %q\ngot:  %q", want, got)
	}
	if unmasked := v.UnmaskString(got); unmasked != prefix+cleanSecret+suffix {
		t.Fatalf("UnmaskString did not restore clean secret: got %q", unmasked)
	}
}
