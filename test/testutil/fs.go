package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// WriteFile creates parent directories and writes content to path with mode 0644.
func WriteFile(t testing.TB, path, content string) {
	t.Helper()
	WriteFileMode(t, path, []byte(content), 0o644)
}

// WriteFileMode creates parent directories and writes data to path with the given mode.
func WriteFileMode(t testing.TB, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ReadFile reads path and returns its string contents, failing the test on error.
func ReadFile(t testing.TB, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
