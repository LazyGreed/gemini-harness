package masking_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestProxyTokenMasking(t *testing.T) {
	redactCases := []struct {
		name   string
		input  string
		secret string
		want   string
	}{
		{
			name:   "unquoted env assignment with sk-proxy token",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=sk-proxy-live-secret-9876543210",
			secret: "sk-proxy-live-secret-9876543210",
			want:   "{{API_KEY_",
		},
		{
			name:   "unquoted env assignment with opaque token",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=prx_9f8e7d6c5b4a3210",
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "double-quoted env assignment",
			input:  `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN="prx_9f8e7d6c5b4a3210"`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "single-quoted env assignment",
			input:  `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN='prx_9f8e7d6c5b4a3210'`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "hyphenated HTTP header mixed case",
			input:  "X-Harness-Proxy-Token: prx_9f8e7d6c5b4a3210",
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "hyphenated HTTP header lowercase",
			input:  "x-harness-proxy-token: prx_9f8e7d6c5b4a3210",
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "hyphenated HTTP header without space after colon",
			input:  "X-Harness-Proxy-Token:prx_9f8e7d6c5b4a3210",
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "quoted header value",
			input:  `X-Harness-Proxy-Token: "prx_9f8e7d6c5b4a3210"`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "bare PROXY_TOKEN env assignment",
			input:  "PROXY_TOKEN=9f8e7d6c5b4a3210aabbccdd",
			secret: "9f8e7d6c5b4a3210aabbccdd",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-quoted X-Harness-Proxy-Token with space",
			input:  `{"X-Harness-Proxy-Token": "prx_9f8e7d6c5b4a3210"}`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-quoted GEMINI_HARNESS_TRUSTED_PROXY_TOKEN without space",
			input:  `{"GEMINI_HARNESS_TRUSTED_PROXY_TOKEN":"prx_9f8e7d6c5b4a3210"}`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-quoted proxy_token with space",
			input:  `{"proxy_token": "prx_9f8e7d6c5b4a3210"}`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-quoted proxy_token without space",
			input:  `{"proxy_token":"prx_9f8e7d6c5b4a3210"}`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-quoted generic api_key without space",
			input:  `{"api_key":"ProdLiveSecretValue98765"}`,
			secret: "ProdLiveSecretValue98765",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-serialized http.Header array",
			input:  `{"X-Harness-Proxy-Token":["prx_9f8e7d6c5b4a3210"]}`,
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "underscore header name X_Harness_Proxy_Token",
			input:  "X_Harness_Proxy_Token=prx_9f8e7d6c5b4a3210",
			secret: "prx_9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "openssl rand hex 32-byte token",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			secret: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want:   "{{SECRET_",
		},
		{
			name:   "all-digit 32-char token env",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=12345678901234567890123456789012",
			secret: "12345678901234567890123456789012",
			want:   "{{SECRET_",
		},
		{
			name:   "all-digit 32-char repeated token header",
			input:  "X-Harness-Proxy-Token: 00000000000000000000000000000000",
			secret: "00000000000000000000000000000000",
			want:   "{{SECRET_",
		},
		{
			name:   "low-entropy unquoted lowercase token",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=simpleproxytoken",
			secret: "simpleproxytoken",
			want:   "{{SECRET_",
		},
		{
			name:   "base64url token without dot",
			input:  "X-Harness-Proxy-Token: 47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU",
			secret: "47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU",
			want:   "{{SECRET_",
		},
		{
			name:   "dotted token unquoted header",
			input:  "X-Harness-Proxy-Token: prx.9f8e7d6c5b4a3210",
			secret: "prx.9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "dotted token unquoted env",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=prx.9f8e7d6c5b4a3210",
			secret: "prx.9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "dotted token JSON-quoted proxy_token",
			input:  `{"proxy_token": "prx.9f8e7d6c5b4a3210"}`,
			secret: "prx.9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "double-quoted token with delimiter punctuation",
			input:  "X-Harness-Proxy-Token: \"prx,semi;tick`{br}[arr](grp)\"",
			secret: "prx,semi;tick`{br}[arr](grp)",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON-quoted token with delimiter punctuation",
			input:  `{"GEMINI_HARNESS_TRUSTED_PROXY_TOKEN":"prx,semi;tick` + "`" + `{br}[arr](grp)"}`,
			secret: "prx,semi;tick`{br}[arr](grp)",
			want:   "{{SECRET_",
		},
		{
			name:   "single-quoted token with delimiter punctuation",
			input:  "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN='prx,semi;tick`{br}[arr](grp)'",
			secret: "prx,semi;tick`{br}[arr](grp)",
			want:   "{{SECRET_",
		},
		{
			name:   "short explicit header token",
			input:  "X-Harness-Proxy-Token: abcd",
			secret: "abcd",
			want:   "{{SECRET_",
		},
		{
			name:   "Go map format single token",
			input:  "map[X-Harness-Proxy-Token:[prx.9f8e7d6c5b4a3210]]",
			secret: "prx.9f8e7d6c5b4a3210",
			want:   "{{SECRET_",
		},
		{
			name:   "Go map format multi-token with sibling headers",
			input:  "map[Accept:[*/*] X-Harness-Proxy-Token:[abcd 1234567890] User-Agent:[test]]",
			secret: "abcd 1234567890",
			want:   "{{SECRET_",
		},
		{
			name:   "Go map format short token",
			input:  "map[X-Harness-Proxy-Token:[abcd]]",
			secret: "abcd",
			want:   "{{SECRET_",
		},
		{
			name:   "JSON double-quoted escaped quote token",
			input:  `{"X-Harness-Proxy-Token": "prx\"9f8e7d6c"}`,
			secret: `prx\"9f8e7d6c`,
			want:   "{{SECRET_",
		},
	}

	for _, tc := range redactCases {
		t.Run("redact/"+tc.name, func(t *testing.T) {
			v := masking.NewSecretVault()
			masked, n := v.MaskString(tc.input)
			if n != 1 {
				t.Fatalf("expected 1 masked secret for %q, got count=%d masked=%q", tc.input, n, masked)
			}
			if strings.Contains(masked, tc.secret) {
				t.Fatalf("proxy token %q leaked in masked output %q", tc.secret, masked)
			}
			if !strings.Contains(masked, tc.want) {
				t.Fatalf("expected placeholder containing %q in %q", tc.want, masked)
			}
			if got := v.UnmaskString(masked); got != tc.input {
				t.Fatalf("round-trip mismatch: got %q want %q", got, tc.input)
			}
		})
	}

	noMaskCases := []struct {
		name  string
		input string
	}{
		{name: "empty quoted env", input: `PROXY_TOKEN=""`},
		{name: "empty single-quoted env", input: "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=''"},
		{name: "empty unquoted env", input: "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN="},
		{name: "header none", input: "X-Harness-Proxy-Token: none"},
		{name: "header disabled", input: "X-Harness-Proxy-Token: disabled"},
		{name: "placeholder keyword", input: "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=placeholder"},
		{name: "changeme keyword", input: "PROXY_TOKEN=changeme"},
		{name: "your_ prefix", input: "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=your_proxy_token"},
		{name: "example dummy substring", input: "GEMINI_HARNESS_TRUSTED_PROXY_TOKEN=sk-proxy-example-secret-12345"},
		{name: "env var reference", input: "X-Harness-Proxy-Token: $PROXY_TOKEN"},
		{name: "angle bracket placeholder header", input: "X-Harness-Proxy-Token: <token>"},
		{name: "angle bracket placeholder JSON", input: `{"X-Harness-Proxy-Token": "<token>"}`},
		{name: "example-token header", input: "X-Harness-Proxy-Token: example-token"},
		{name: "example-token JSON", input: `{"proxy_token": "example-token"}`},
		{name: "placeholder JSON", input: `{"X-Harness-Proxy-Token": "placeholder"}`},
		{name: "empty JSON proxy_token", input: `{"proxy_token": ""}`},
		{name: "empty JSON header", input: `{"X-Harness-Proxy-Token":""}`},
		{name: "empty Go map slice", input: "map[X-Harness-Proxy-Token:[]]"},
		{name: "Go map none placeholder", input: "map[X-Harness-Proxy-Token:[none]]"},
		{name: "Go map env var placeholder", input: "map[X-Harness-Proxy-Token:[$PROXY_TOKEN]]"},
		{name: "Go map angle bracket placeholder", input: "map[X-Harness-Proxy-Token:[<token>]]"},
		{name: "already vaulted placeholder unquoted", input: "X-Harness-Proxy-Token: {{SECRET_12345678}}"},
		{name: "already vaulted placeholder JSON", input: `{"X-Harness-Proxy-Token": "{{SECRET_12345678}}"}`},
		{name: "template placeholder ellipsis", input: "X-Harness-Proxy-Token: {{SECRET_...}}"},
		{name: "JSON none", input: `{"X-Harness-Proxy-Token": "none"}`},
		{name: "redacted marker", input: `{"X-Harness-Proxy-Token": "redacted"}`},
		{name: "Go map already vaulted placeholder", input: "map[X-Harness-Proxy-Token:[{{SECRET_12345678}}]]"},
		{name: "YAML proxy_token_header metadata", input: "proxy_token_header: X-Tok"},
		{name: "YAML proxy_token_enabled metadata", input: "proxy_token_enabled: true"},
		{name: "JSON proxy_token_ttl metadata", input: `{"proxy_token_ttl": "3600"}`},
	}

	for _, tc := range noMaskCases {
		t.Run("no_mask/"+tc.name, func(t *testing.T) {
			v := masking.NewSecretVault()
			masked, n := v.MaskString(tc.input)
			if n != 0 || masked != tc.input {
				t.Fatalf("expected no masking for %q, got count=%d masked=%q", tc.input, n, masked)
			}
		})
	}
}

func TestProxyTokenMaskValueAndInvisibleRunes(t *testing.T) {
	v := masking.NewSecretVault()
	secret := "prx,semi;tick`{br}[arr](grp)"
	payload := map[string]any{
		"header": "X-Harness-Proxy-Token: " + `"` + secret + `"`,
		"gomap":  "map[X-Harness-Proxy-Token:[prx.9f8e7d6c5b4a3210]]",
		"json":   `{"proxy_token":"12345678901234567890123456789012"}`,
	}
	maskedAny, n := v.MaskValue(payload)
	if n != 3 {
		t.Fatalf("expected 3 masked secrets from MaskValue, got count=%d masked=%#v", n, maskedAny)
	}
	maskedMap := maskedAny.(map[string]any)
	for _, leaked := range []string{secret, "prx.9f8e7d6c5b4a3210", "12345678901234567890123456789012"} {
		for k, val := range maskedMap {
			if strings.Contains(val.(string), leaked) {
				t.Fatalf("field %q leaked %q in %q", k, leaked, val.(string))
			}
		}
	}
	restored := v.UnmaskValue(maskedMap).(map[string]any)
	for k, want := range payload {
		if got := restored[k].(string); got != want.(string) {
			t.Fatalf("MaskValue round-trip mismatch for %q: got %q want %q", k, got, want.(string))
		}
	}

	// Invisible rune injected inside a dotted proxy token must still mask cleanly.
	obf := "X-Harness-Proxy-Token: prx.\u200B9f8e7d6c5b4a3210"
	maskedObf, obfCount := v.MaskString(obf)
	if obfCount != 1 {
		t.Fatalf("expected 1 masked obfuscated token, got %d (%q)", obfCount, maskedObf)
	}
	if strings.Contains(maskedObf, "9f8e7d6c5b4a3210") {
		t.Fatalf("obfuscated proxy token leaked: %q", maskedObf)
	}
	if got := v.UnmaskString(maskedObf); got != "X-Harness-Proxy-Token: prx.9f8e7d6c5b4a3210" {
		t.Fatalf("obfuscated round-trip mismatch: %q", got)
	}
}
