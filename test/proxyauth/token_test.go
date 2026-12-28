package proxyauth_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/proxyauth"
)

func TestValidateTrustedProxyToken(t *testing.T) {
	if proxyauth.MinTrustedProxyTokenLen != 32 {
		t.Fatalf("MinTrustedProxyTokenLen = %d, want 32", proxyauth.MinTrustedProxyTokenLen)
	}

	valid32 := "abcdefghijklmnopqrstuvwxyz012345"
	validHex64 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validBase64URL := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmn-_0"

	t.Run("accepts valid values", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{name: "empty disables token mode", raw: "", want: ""},
			{name: "exact minimum 32 bytes", raw: valid32, want: valid32},
			{name: "surrounding whitespace trimmed", raw: "  \t" + valid32 + "\n ", want: valid32},
			{name: "hex 64 bytes", raw: validHex64, want: validHex64},
			{name: "base64url without dot", raw: validBase64URL, want: validBase64URL},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := proxyauth.ValidateTrustedProxyToken(tc.raw)
				if err != nil {
					t.Fatalf("ValidateTrustedProxyToken(%q) error = %v", tc.raw, err)
				}
				if got != tc.want {
					t.Fatalf("ValidateTrustedProxyToken(%q) = %q, want %q", tc.raw, got, tc.want)
				}
			})
		}
	})

	t.Run("rejects invalid values", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{name: "spaces only", raw: "   "},
			{name: "tabs and newline only", raw: "\t\n "},
			{name: "single char", raw: "x"},
			{name: "31 bytes", raw: valid32[:31]},
			{name: "dot", raw: valid32[:15] + "." + valid32[16:]},
			{name: "comma", raw: valid32[:15] + "," + valid32[16:]},
			{name: "semicolon", raw: valid32[:15] + ";" + valid32[16:]},
			{name: "internal space", raw: valid32[:15] + " " + valid32[16:]},
			{name: "slash", raw: valid32[:15] + "/" + valid32[16:]},
			{name: "plus", raw: valid32[:15] + "+" + valid32[16:]},
			{name: "equals", raw: valid32[:15] + "=" + valid32[16:]},
			{name: "non-ascii", raw: valid32[:31] + "é"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := proxyauth.ValidateTrustedProxyToken(tc.raw)
				if err == nil {
					t.Fatalf("ValidateTrustedProxyToken(%q) = %q, want error", tc.raw, got)
				}
				msg := err.Error()
				if !strings.Contains(msg, "openssl rand -hex 32") || !strings.Contains(msg, "base64url") {
					t.Fatalf("error %q missing actionable generation guidance", msg)
				}
			})
		}
	})
}
