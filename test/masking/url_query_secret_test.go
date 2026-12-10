package masking_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestURLQueryParamSecretMasking(t *testing.T) {
	v := masking.NewSecretVault()
	hex48 := "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718"
	apiKey := "sk_live_9876543210abcdef123456"
	rawSecret := "mySuperSecretValue998877"
	raw := strings.Join([]string{
		"GET http://127.0.0.1:8766/api/job/log?id=1&token=" + hex48 + "&tail=20",
		"https://api.example.com/v1/data?api_key=" + apiKey + "&format=json",
		"https://api.example.com/v1/items?key=ABCDEFGHIJKL123456",
		"https://api.example.com/v1/hook?secret=" + rawSecret,
		"https://api.example.com/v1/safe?key=short",
	}, "\n")

	masked, count := v.MaskString(raw)
	if count < 4 {
		t.Fatalf("expected >=4 URL secrets masked, got %d; masked=%s", count, masked)
	}
	for _, leaked := range []string{hex48, apiKey, "ABCDEFGHIJKL123456", rawSecret} {
		if strings.Contains(masked, leaked) {
			t.Fatalf("secret %q leaked in masked output: %s", leaked, masked)
		}
	}
	if !strings.Contains(masked, "?id=1&token={{TOKEN_") {
		t.Fatalf("expected ?token={{TOKEN_...}} placeholder, got: %s", masked)
	}
	if !strings.Contains(masked, "?api_key={{API_KEY_") {
		t.Fatalf("expected ?api_key={{API_KEY_...}} placeholder, got: %s", masked)
	}
	if !strings.Contains(masked, "?secret={{SECRET_") {
		t.Fatalf("expected ?secret={{SECRET_...}} placeholder, got: %s", masked)
	}
	if !strings.Contains(masked, "?key=short") {
		t.Fatalf("short benign ?key=short should not be redacted, got: %s", masked)
	}
}
