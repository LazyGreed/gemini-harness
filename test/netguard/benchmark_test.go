package netguard_test

import (
	"net/netip"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

func BenchmarkValidateAddrPublicV4(b *testing.B) {
	addr := netip.MustParseAddr("93.184.216.34")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := netguard.StrictPublicPolicy.ValidateAddr(addr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateAddrLoopback(b *testing.B) {
	addr := netip.MustParseAddr("127.0.0.1")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := netguard.DefaultFetchPolicy.ValidateAddr(addr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIsLoopbackHostIPv4Port(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !netguard.IsLoopbackHost("127.0.0.1:8765") {
			b.Fatal("expected loopback")
		}
	}
}

func BenchmarkIsLoopbackHostLocalhostPort(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !netguard.IsLoopbackHost("localhost:8765") {
			b.Fatal("expected loopback")
		}
	}
}

func BenchmarkIsLoopbackHostIPv6Port(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !netguard.IsLoopbackHost("[::1]:8765") {
			b.Fatal("expected loopback")
		}
	}
}
