package masking_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestMaskValueMasksJSONRawMessageAndUTF8Bytes(t *testing.T) {
	v := masking.NewSecretVault()
	secret := "sk-live-RawMessageSecretTest9876543210"

	// Direct json.RawMessage
	rawJSON := json.RawMessage(`{"key":"` + secret + `"}`)
	maskedVal, n := v.MaskValue(rawJSON)
	if n == 0 {
		t.Fatal("expected json.RawMessage to be masked")
	}
	maskedJSON, ok := maskedVal.(json.RawMessage)
	if !ok {
		t.Fatalf("expected json.RawMessage return type, got %T", maskedVal)
	}
	if strings.Contains(string(maskedJSON), secret) {
		t.Fatalf("raw secret remained in json.RawMessage: %s", maskedJSON)
	}

	// Struct containing json.RawMessage and []byte fields
	type payload struct {
		Raw    json.RawMessage
		Data   []byte
		Binary []byte
	}
	in := payload{
		Raw:    json.RawMessage(`{"token":"` + secret + `"}`),
		Data:   []byte("Authorization: Bearer " + secret),
		Binary: []byte{0xff, 0xfe, 0xfd, 0x00},
	}
	maskedStructVal, n := v.MaskValue(in)
	if n < 2 {
		t.Fatalf("expected at least 2 masked fields, got %d", n)
	}
	out := maskedStructVal.(payload)
	if strings.Contains(string(out.Raw), secret) || strings.Contains(string(out.Data), secret) {
		t.Fatalf("secret leaked in struct fields: raw=%q data=%q", string(out.Raw), string(out.Data))
	}
	if string(out.Binary) != string(in.Binary) {
		t.Fatal("non-UTF8 binary slice was unexpectedly modified")
	}
}

func TestSecretVaultBoundedSize(t *testing.T) {
	v := masking.NewSecretVaultWithLimit(4)
	for i := 0; i < 10; i++ {
		secret := fmt.Sprintf("sk-live-BoundedVaultSecret%02dABCDEF123456", i)
		masked, n := v.MaskString("val=" + secret)
		if n != 1 || strings.Contains(masked, secret) {
			t.Fatalf("iteration %d failed to mask: n=%d masked=%q", i, n, masked)
		}
	}
	if stats := v.Stats(); stats.VaultedSecrets > 4 {
		t.Fatalf("expected vaulted secrets <= 4, got %d", stats.VaultedSecrets)
	}
}
