// Package proxyauth validates shared trusted-proxy authentication tokens.
package proxyauth

import (
	"fmt"
	"strings"
)

// MinTrustedProxyTokenLen is the minimum byte length for an enabled trusted-proxy token.
const MinTrustedProxyTokenLen = 32

// ValidateTrustedProxyToken trims raw and validates it as a shared trusted-proxy token.
// An empty raw string disables token mode and returns ("", nil).
// Enabled tokens must be at least MinTrustedProxyTokenLen bytes and contain only ASCII
// bytes from [A-Za-z0-9_-].
func ValidateTrustedProxyToken(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("must not be whitespace-only (generate with `openssl rand -hex 32` or base64url without `.`)")
	}
	if len(trimmed) < MinTrustedProxyTokenLen {
		return "", fmt.Errorf("must be at least %d bytes (got %d); generate with `openssl rand -hex 32` or base64url without `.`", MinTrustedProxyTokenLen, len(trimmed))
	}
	for i := 0; i < len(trimmed); i++ {
		if !isTokenByte(trimmed[i]) {
			return "", fmt.Errorf("contains disallowed byte %q at index %d; allowed set is [A-Za-z0-9_-] (generate with `openssl rand -hex 32` or base64url without `.`)", trimmed[i], i)
		}
	}
	return trimmed, nil
}

func isTokenByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-'
}
