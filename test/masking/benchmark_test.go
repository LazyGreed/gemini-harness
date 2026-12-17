package masking_test

import (
	"fmt"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func BenchmarkMaskStringCleanShort(b *testing.B) {
	v := masking.NewSecretVault()
	input := "/home/user/workspace/internal/masking/secrets.go"
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, n := v.MaskString(input)
		if n != 0 || len(out) == 0 {
			b.Fatalf("unexpected result: n=%d", n)
		}
	}
}

func BenchmarkMaskStringCleanLogLine(b *testing.B) {
	v := masking.NewSecretVault()
	input := "build succeeded 42 packages compiled in 1.23s with 0 warnings and 0 errors"
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, n := v.MaskString(input)
		if n != 0 || len(out) == 0 {
			b.Fatalf("unexpected result: n=%d", n)
		}
	}
}

func BenchmarkMaskStringWithAPIKey(b *testing.B) {
	v := masking.NewSecretVault()
	input := "Authorization sk-live-AbCdEf1234567890GhIjKlMnOpQrStUv"
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, n := v.MaskString(input)
		if n != 1 || len(out) == 0 {
			b.Fatalf("unexpected result: n=%d", n)
		}
	}
}

func BenchmarkSecretVaultFIFOEviction(b *testing.B) {
	v := masking.NewSecretVaultWithLimit(256)
	keys := make([]string, 512)
	for i := range keys {
		keys[i] = fmt.Sprintf("sk-live-AbCdEf1234567890GhIjKlMn%06d", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		_, _ = v.MaskString(keys[i%len(keys)])
	}
}
