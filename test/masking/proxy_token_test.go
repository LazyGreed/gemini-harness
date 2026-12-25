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
