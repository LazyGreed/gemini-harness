package testutil

import (
	"os"
	"testing"
	"time"
)

const pollInterval = 10 * time.Millisecond

// WaitUntil polls cond at short intervals until it returns true or timeout expires.
func WaitUntil(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		<-ticker.C
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// WaitUntilValue polls fn until it returns ok=true or timeout expires, returning the produced value.
func WaitUntilValue[T any](t testing.TB, timeout time.Duration, desc string, fn func() (T, bool)) T {
	t.Helper()
	if v, ok := fn(); ok {
		return v
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		<-ticker.C
		if v, ok := fn(); ok {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// WaitForFile waits until path exists according to os.Stat or timeout expires.
func WaitForFile(t testing.TB, path string, timeout time.Duration) {
	t.Helper()
	WaitUntil(t, timeout, "file "+path, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

// WaitForChan waits for a value from ch or fails if timeout expires first.
func WaitForChan[T any](t testing.TB, ch <-chan T, timeout time.Duration, desc string) T {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatalf("channel closed while waiting for %s", desc)
		}
		return v
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		var zero T
		return zero
	}
}

// AssertNever checks periodically across duration that cond never becomes true.
func AssertNever(t testing.TB, duration time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		t.Fatalf("unexpected condition true immediately: %s", desc)
	}
	deadline := time.Now().Add(duration)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		<-ticker.C
		if cond() {
			t.Fatalf("unexpected condition became true: %s", desc)
		}
		if time.Now().After(deadline) {
			return
		}
	}
}
