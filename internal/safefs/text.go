package safefs

import (
	"bytes"
	"errors"
	"strings"
	"unicode/utf8"
)

// ErrBufferLimitExceeded is returned by a strict LimitedBuffer when a write exceeds capacity.
var ErrBufferLimitExceeded = errors.New("safefs: output limit exceeded")

// TruncateUTF8 shortens s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	// If the rune starting before cut is incomplete in s[:cut], step back over it too.
	if cut > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:cut])
		if r == utf8.RuneError && size == 1 {
			// Preserve raw invalid bytes inside the string unless cut sliced a valid multi-byte prefix.
			// Check whether s[cut-1:] begins a valid multi-byte rune that was split at cut.
			if full, fullSize := utf8.DecodeRuneInString(s[cut-1:]); full != utf8.RuneError && fullSize > 1 {
				cut--
			}
		}
	}
	return s[:cut]
}

// LimitedBuffer is a bounded bytes buffer implementing io.Writer and io.StringWriter.
// By default it discards excess bytes while recording Truncated/Dropped; in strict mode
// it returns ErrBufferLimitExceeded instead of writing past the cap.
type LimitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	strict    bool
	truncated bool
	dropped   int64
}

// NewLimitedBuffer creates a bounded buffer that accepts all writes and discards beyond maxBytes.
func NewLimitedBuffer(maxBytes int) *LimitedBuffer {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &LimitedBuffer{limit: maxBytes}
}

// NewStrictLimitedBuffer creates a bounded buffer that fails writes exceeding maxBytes.
func NewStrictLimitedBuffer(maxBytes int) *LimitedBuffer {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &LimitedBuffer{limit: maxBytes, strict: true}
}

func (b *LimitedBuffer) reserve(n int) (int, error) {
	if b.strict {
		if b.buf.Len()+n > b.limit {
			b.truncated = true
			return 0, ErrBufferLimitExceeded
		}
		return n, nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		if n > 0 {
			b.truncated = true
			b.dropped += int64(n)
		}
		return 0, nil
	}
	if n > remaining {
		b.truncated = true
		b.dropped += int64(n - remaining)
		return remaining, nil
	}
	return n, nil
}

// Write appends p up to the buffer limit.
func (b *LimitedBuffer) Write(p []byte) (int, error) {
	take, err := b.reserve(len(p))
	if err != nil {
		return 0, err
	}
	if take > 0 {
		_, _ = b.buf.Write(p[:take])
	}
	return len(p), nil
}

// WriteString appends s up to the buffer limit.
func (b *LimitedBuffer) WriteString(s string) (int, error) {
	take, err := b.reserve(len(s))
	if err != nil {
		return 0, err
	}
	if take > 0 {
		_, _ = b.buf.WriteString(s[:take])
	}
	return len(s), nil
}

// Bytes returns the captured bytes.
func (b *LimitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

// String returns the captured contents as a string.
func (b *LimitedBuffer) String() string {
	return b.buf.String()
}

// StringUTF8 returns the captured contents trimmed to a valid UTF-8 rune boundary if truncated.
func (b *LimitedBuffer) StringUTF8() string {
	s := b.buf.String()
	if !b.truncated {
		return s
	}
	// If the final byte(s) were sliced from a multi-byte rune, trim them cleanly.
	for len(s) > 0 && !utf8.FullRuneInString(trimToLastStart(s)) {
		i := len(s) - 1
		for i > 0 && !utf8.RuneStart(s[i]) {
			i--
		}
		s = s[:i]
		break
	}
	return s
}

func trimToLastStart(s string) string {
	i := len(s)
	for i > 0 {
		i--
		if utf8.RuneStart(s[i]) {
			return s[i:]
		}
	}
	return s
}

// Len returns the number of bytes currently stored.
func (b *LimitedBuffer) Len() int {
	return b.buf.Len()
}

// Cap returns the configured maximum byte capacity.
func (b *LimitedBuffer) Cap() int {
	return b.limit
}

// Truncated reports whether any written bytes were rejected or discarded due to the limit.
func (b *LimitedBuffer) Truncated() bool {
	return b.truncated
}

// Dropped returns the total number of bytes discarded in non-strict mode.
func (b *LimitedBuffer) Dropped() int64 {
	return b.dropped
}

// Reset clears captured bytes and truncation counters while preserving capacity.
func (b *LimitedBuffer) Reset() {
	b.buf.Reset()
	b.truncated = false
	b.dropped = 0
}

// TrimAndTruncateUTF8 trims leading/trailing whitespace and truncates safely at a UTF-8 boundary.
func TrimAndTruncateUTF8(s string, maxBytes int) string {
	return TruncateUTF8(strings.TrimSpace(s), maxBytes)
}
