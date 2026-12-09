package release_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/release"
)

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func fixtureFetch(binary []byte, manifest string) release.FetchFunc {
	return func(_ context.Context, url string, _ int64) ([]byte, error) {
		switch {
		case strings.HasSuffix(url, "/SHA256SUMS"):
			return []byte(manifest), nil
		case strings.HasSuffix(url, "/gemini-harness_linux_amd64"):
			return binary, nil
		default:
			return nil, fmt.Errorf("unexpected URL %s", url)
		}
	}
}

func testConfig(executable string, fetch release.FetchFunc) release.Config {
	return release.Config{GOOS: "linux", GOARCH: "amd64", Executable: executable, BaseURL: "https://example.invalid/releases", Fetch: fetch}
}

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", ".release-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func writeExecutable(t *testing.T, content []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(tempDir(t), "gemini-harness")
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(list))
	for i, entry := range list {
		names[i] = entry.Name()
	}
	return names
}

func TestUpdateInstallsVerifiedBinary(t *testing.T) {
	old := []byte("old binary")
	next := []byte("new binary")
	target := writeExecutable(t, old, 0o700)
	manifest := checksum(next) + "  gemini-harness_linux_amd64\n"
	var out bytes.Buffer

	if err := release.UpdateWithConfig(context.Background(), &out, testConfig(target, fixtureFetch(next, manifest))); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := readFile(t, target); !bytes.Equal(got, next) {
		t.Fatalf("executable content = %q, want %q", got, next)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("mode = %o, want preserved 700", got)
	}
	if names := entries(t, filepath.Dir(target)); len(names) != 1 || names[0] != "gemini-harness" {
		t.Fatalf("directory entries = %v, want only the executable", names)
	}
	if !strings.Contains(out.String(), "Updated gemini-harness") {
		t.Fatalf("output = %q, want an update message", out.String())
	}
}

func TestUpdateReportsAlreadyUpToDate(t *testing.T) {
	current := []byte("same binary")
	target := writeExecutable(t, current, 0o755)
	manifest := checksum(current) + "  gemini-harness_linux_amd64\n"
	var out bytes.Buffer

	if err := release.UpdateWithConfig(context.Background(), &out, testConfig(target, fixtureFetch(current, manifest))); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := readFile(t, target); !bytes.Equal(got, current) {
		t.Fatalf("executable changed to %q", got)
	}
	if !strings.Contains(out.String(), "already up to date") {
		t.Fatalf("output = %q, want an up-to-date message", out.String())
	}
}

func TestUpdateRejectsCorruptDownload(t *testing.T) {
	old := []byte("working binary")
	target := writeExecutable(t, old, 0o755)
	corrupt := []byte("corrupt binary")
	manifest := checksum([]byte("something else")) + "  gemini-harness_linux_amd64\n"

	err := release.UpdateWithConfig(context.Background(), &bytes.Buffer{}, testConfig(target, fixtureFetch(corrupt, manifest)))
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("error = %v, want a digest mismatch", err)
	}
	if got := readFile(t, target); !bytes.Equal(got, old) {
		t.Fatalf("existing executable changed to %q", got)
	}
	if names := entries(t, filepath.Dir(target)); len(names) != 1 {
		t.Fatalf("directory entries = %v, want the staged file removed", names)
	}
}

func TestUpdatePreservesExecutableWhenDownloadFails(t *testing.T) {
	old := []byte("working binary")
	target := writeExecutable(t, old, 0o755)
	fetch := func(_ context.Context, url string, _ int64) ([]byte, error) {
		if strings.HasSuffix(url, "/SHA256SUMS") {
			return []byte(checksum(old) + "  gemini-harness_linux_amd64\n"), nil
		}
		return nil, errors.New("connection reset")
	}

	err := release.UpdateWithConfig(context.Background(), &bytes.Buffer{}, testConfig(target, fetch))
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("error = %v, want the download failure", err)
	}
	if got := readFile(t, target); !bytes.Equal(got, old) {
		t.Fatalf("existing executable changed to %q", got)
	}
}

func TestUpdateRejectsUnsupportedPlatform(t *testing.T) {
	target := writeExecutable(t, []byte("binary"), 0o755)
	for _, platform := range []release.Config{
		{GOOS: "darwin", GOARCH: "amd64"},
		{GOOS: "linux", GOARCH: "386"},
	} {
		cfg := testConfig(target, func(context.Context, string, int64) ([]byte, error) {
			t.Fatal("fetch called for an unsupported platform")
			return nil, nil
		})
		cfg.GOOS, cfg.GOARCH = platform.GOOS, platform.GOARCH
		if err := release.UpdateWithConfig(context.Background(), &bytes.Buffer{}, cfg); err == nil || !strings.Contains(err.Error(), "Linux amd64 and arm64") {
			t.Fatalf("%s/%s error = %v, want an unsupported-platform error", platform.GOOS, platform.GOARCH, err)
		}
	}
}

func TestUpdateRejectsSymlinkExecutable(t *testing.T) {
	dir := tempDir(t)
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "gemini-harness")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	err := release.UpdateWithConfig(context.Background(), &bytes.Buffer{}, testConfig(link, func(context.Context, string, int64) ([]byte, error) {
		t.Fatal("fetch called for a symlink executable")
		return nil, nil
	}))
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error = %v, want a symlink refusal", err)
	}
}

func TestUpdateRejectsWritableAncestor(t *testing.T) {
	ancestor := filepath.Join(tempDir(t), "writable")
	dir := filepath.Join(ancestor, "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "gemini-harness")
	if err := os.WriteFile(target, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ancestor, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ancestor, 0o700) })

	err := release.UpdateWithConfig(context.Background(), &bytes.Buffer{}, testConfig(target, func(context.Context, string, int64) ([]byte, error) {
		t.Fatal("fetch called for a writable ancestor")
		return nil, nil
	}))
	if err == nil || !strings.Contains(err.Error(), "writable by group or other") {
		t.Fatalf("error = %v, want a writable-ancestor refusal", err)
	}
}

func TestIsUnsafeWriteModeRejectsSharedGroupAndWorld(t *testing.T) {
	if !release.IsUnsafeWriteMode(0o775, uint32(os.Geteuid()), 0) {
		t.Fatal("expected group-writable root/shared group to be rejected")
	}
	if !release.IsUnsafeWriteMode(0o757, uint32(os.Geteuid()), uint32(os.Getegid())) {
		t.Fatal("expected world-writable mode to be rejected")
	}
}

func TestManifestDigest(t *testing.T) {
	digest := strings.Repeat("a", 64)
	tests := []struct {
		name     string
		manifest string
		asset    string
		want     string
		wantErr  string
	}{
		{name: "text mode", manifest: digest + "  gemini-harness_linux_arm64\n", asset: "gemini-harness_linux_arm64", want: digest},
		{name: "binary mode", manifest: digest + " *gemini-harness_linux_arm64\n", asset: "gemini-harness_linux_arm64", want: digest},
		{name: "missing asset", manifest: digest + "  gemini-harness_linux_amd64\n", asset: "gemini-harness_linux_arm64", wantErr: "no entry"},
		{name: "malformed digest", manifest: "not-a-digest  gemini-harness_linux_amd64\n", asset: "gemini-harness_linux_amd64", wantErr: "malformed"},
		{name: "conflicting digests", manifest: digest + "  gemini-harness_linux_amd64\n" + strings.Repeat("b", 64) + "  gemini-harness_linux_amd64\n", asset: "gemini-harness_linux_amd64", wantErr: "conflicting"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := release.ManifestDigest([]byte(test.manifest), test.asset)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("ManifestDigest = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestFetchHTTPSRejectsPlainHTTP(t *testing.T) {
	if _, err := release.FetchHTTPS(context.Background(), "http://example.invalid/SHA256SUMS", release.MaxManifestSize); err == nil || !strings.Contains(err.Error(), "HTTPS is required") {
		t.Fatalf("error = %v, want an HTTPS refusal", err)
	}
}
