package safefs_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestProtectedSegmentsAndValidateRelativePath(t *testing.T) {
	if seg, ok := safefs.HasProtectedSegment("sub/.git/config"); !ok || seg != ".git" {
		t.Fatalf("expected .git protected, got (%q, %v)", seg, ok)
	}
	if seg, ok := safefs.HasProtectedSegment(".harness/config.toml"); !ok || seg != ".harness" {
		t.Fatalf("expected .harness protected, got (%q, %v)", seg, ok)
	}
	if seg, ok := safefs.HasProtectedSegment(".wt/task/stream", ".wt"); !ok || seg != ".wt" {
		t.Fatalf("expected .wt protected, got (%q, %v)", seg, ok)
	}
	if _, ok := safefs.HasProtectedSegment(".gitignore"); ok {
		t.Fatal(".gitignore must not be flagged as protected")
	}

	if got, err := safefs.ValidateRelativePath("./dir/../sub/file.go"); err != nil || got != filepath.Join("sub", "file.go") {
		t.Fatalf("ValidateRelativePath valid = (%q, %v)", got, err)
	}
	for _, bad := range []string{"", "   ", "a\x00b", "/etc/passwd", "../escape", "a/../../escape", ".git/HEAD", ".harness/state"} {
		if _, err := safefs.ValidateRelativePath(bad); err == nil {
			t.Errorf("ValidateRelativePath(%q) expected error, got nil", bad)
		}
	}
}

func TestResolveConfinedAndRelativeSymlinkGuards(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	testutil.WriteFile(t, filepath.Join(root, "src", "main.go"), "package main\n")
	testutil.WriteFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	testutil.WriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")

	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "out_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".git"), filepath.Join(root, "git_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "src", "main.go"), filepath.Join(root, "ok_link.go")); err != nil {
		t.Fatal(err)
	}

	resolved, err := safefs.ResolveConfined(root, "src/new_file.go")
	if err != nil {
		t.Fatalf("ResolveConfined new file: %v", err)
	}
	if !strings.HasSuffix(resolved, filepath.Join("src", "new_file.go")) {
		t.Fatalf("unexpected resolved path: %q", resolved)
	}

	// Absolute path inside root succeeds in ResolveConfined, rejected in ResolveRelative.
	absInside := filepath.Join(root, "src", "main.go")
	if _, err := safefs.ResolveConfined(root, absInside); err != nil {
		t.Fatalf("ResolveConfined abs inside root: %v", err)
	}
	if _, err := safefs.ResolveRelative(root, absInside); !errors.Is(err, safefs.ErrPathEscape) {
		t.Fatalf("ResolveRelative(abs) err = %v, want ErrPathEscape", err)
	}

	// Internal symlink stays inside root and resolves safely.
	if got, err := safefs.ResolveConfined(root, "ok_link.go"); err != nil || !strings.HasSuffix(got, filepath.Join("src", "main.go")) {
		t.Fatalf("ResolveConfined internal symlink = (%q, %v)", got, err)
	}

	// Escapes and protected targets are rejected.
	escapeCases := []struct {
		raw  string
		want error
	}{
		{"../outside", safefs.ErrPathEscape},
		{"leak.txt", safefs.ErrPathEscape},
		{"out_dir/new_secret.txt", safefs.ErrPathEscape},
		{".git/HEAD", safefs.ErrProtectedPath},
		{"git_link/HEAD", safefs.ErrProtectedPath},
		{".harness/hooks.toml", safefs.ErrProtectedPath},
		{"bad\x00path", safefs.ErrInvalidPath},
	}
	for _, tc := range escapeCases {
		_, err := safefs.ResolveConfined(root, tc.raw)
		if !errors.Is(err, tc.want) {
			t.Errorf("ResolveConfined(%q) = %v, want %v", tc.raw, err, tc.want)
		}
	}
}

func TestOpenRootAndNoFollowOperations(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "sub", "data.txt"), "hello world")
	testutil.WriteFile(t, filepath.Join(outside, "ext.txt"), "outside")
	if err := os.Symlink(filepath.Join(outside, "ext.txt"), filepath.Join(dir, "sub", "link.txt")); err != nil {
		t.Fatal(err)
	}

	osRoot, err := safefs.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer osRoot.Close()

	if got, err := osRoot.ReadFile(filepath.Join("sub", "data.txt")); err != nil || string(got) != "hello world" {
		t.Fatalf("os.Root.ReadFile = (%q, %v)", got, err)
	}
	if _, err := osRoot.ReadFile(filepath.Join("sub", "link.txt")); err == nil {
		t.Fatal("os.Root followed symlink escaping root")
	}

	// Test O_NOFOLLOW traversal and regular file reading.
	rootFile, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFile.Close()

	createdDir, err := safefs.OpenDirUnder(rootFile, "a/b", true, 0o755)
	if err != nil {
		t.Fatalf("OpenDirUnder create: %v", err)
	}
	_ = createdDir.Close()

	data, err := safefs.ReadFileNoFollow(filepath.Join(dir, "sub", "data.txt"), 64)
	if err != nil || string(data) != "hello world" {
		t.Fatalf("ReadFileNoFollow = (%q, %v)", data, err)
	}
	if _, err := safefs.ReadFileNoFollow(filepath.Join(dir, "sub", "data.txt"), 5); err == nil {
		t.Fatal("ReadFileNoFollow expected maxBytes error")
	}
	if _, err := safefs.ReadFileNoFollow(filepath.Join(dir, "sub", "link.txt"), 64); err == nil {
		t.Fatal("ReadFileNoFollow must reject symlinks")
	}

	// FIFO must be rejected without blocking thanks to O_NONBLOCK + regular file check.
	fifoPath := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := safefs.ReadFileNoFollow(fifoPath, 64); err == nil {
		t.Fatal("ReadFileNoFollow must reject FIFO")
	}
}

func TestWriteFileAtomicAndBackupSet(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.toml")

	if err := safefs.WriteFileAtomic(target, []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}
	if got := testutil.ReadFile(t, target); got != "initial\n" {
		t.Fatalf("content = %q", got)
	}

	// Ensure no temp files remain after atomic rename.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.toml" {
		t.Fatalf("unexpected directory entries after WriteFileAtomic: %v", entries)
	}

	// BackupSet captures pre-edit state (both existing and non-existent) and restores cleanly.
	created := filepath.Join(dir, "created.txt")
	bs := safefs.NewBackupSet()
	if err := bs.WriteAtomic(target, []byte("edit-1\n"), 0o644); err != nil {
		t.Fatalf("WriteAtomic target 1: %v", err)
	}
	// Second edit to same path must not overwrite the original snapshot.
	if err := bs.WriteAtomic(target, []byte("edit-2\n"), 0o644); err != nil {
		t.Fatalf("WriteAtomic target 2: %v", err)
	}
	if err := bs.WriteAtomic(created, []byte("brand new\n"), 0o600); err != nil {
		t.Fatalf("WriteAtomic created: %v", err)
	}
	if err := bs.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if got := testutil.ReadFile(t, target); got != "initial\n" {
		t.Fatalf("restored content = %q, want initial", got)
	}
	restoredInfo, err := os.Stat(target)
	if err != nil || restoredInfo.Mode().Perm() != 0o600 {
		t.Fatalf("restored mode = %v, err=%v", restoredInfo.Mode().Perm(), err)
	}
	if _, err := os.Stat(created); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected newly created file to be removed on restore, got err=%v", err)
	}

	// Single-file helper WriteFileWithBackup.
	restore, err := safefs.WriteFileWithBackup(target, []byte("temporary\n"), 0o600)
	if err != nil {
		t.Fatalf("WriteFileWithBackup: %v", err)
	}
	if got := testutil.ReadFile(t, target); got != "temporary\n" {
		t.Fatalf("after WriteFileWithBackup = %q", got)
	}
	if err := restore(); err != nil {
		t.Fatalf("restore callback: %v", err)
	}
	if got := testutil.ReadFile(t, target); got != "initial\n" {
		t.Fatalf("after restore callback = %q", got)
	}
}

func TestTruncateUTF8AndLimitedBuffer(t *testing.T) {
	// 'h','e','l','l','o',' ' (6 bytes) + '🌍' (4 bytes) = 10 bytes.
	sample := "hello 🌍!"
	for limit := 0; limit <= len(sample)+2; limit++ {
		got := safefs.TruncateUTF8(sample, limit)
		if len(got) > max(0, limit) {
			t.Fatalf("TruncateUTF8(%d) exceeded limit: len=%d", limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("TruncateUTF8(%d) produced invalid UTF-8: %q", limit, got)
		}
	}
	if got := safefs.TruncateUTF8(sample, 9); got != "hello " {
		t.Fatalf("TruncateUTF8(9) = %q, want %q", got, "hello ")
	}
	if got := safefs.TruncateUTF8("  abc  ", 2); got != "  " {
		t.Fatalf("TruncateUTF8(\"  abc  \", 2) = %q, want %q", got, "  ")
	}
	if got := safefs.TrimAndTruncateUTF8("  abc  ", 2); got != "ab" {
		t.Fatalf("TrimAndTruncateUTF8 = %q, want ab", got)
	}

	buf := safefs.NewLimitedBuffer(8)
	if n, err := buf.WriteString("hello "); err != nil || n != 6 {
		t.Fatalf("WriteString = (%d, %v)", n, err)
	}
	if n, err := buf.Write([]byte("🌍!")); err != nil || n != 5 {
		t.Fatalf("Write = (%d, %v)", n, err)
	}
	if !buf.Truncated() || buf.Dropped() != 3 || buf.Len() != 8 {
		t.Fatalf("unexpected buffer stats: truncated=%v dropped=%d len=%d", buf.Truncated(), buf.Dropped(), buf.Len())
	}
	if got := buf.StringUTF8(); !utf8.ValidString(got) || got != "hello " {
		t.Fatalf("StringUTF8 = %q, want %q", got, "hello ")
	}
	if !bytes.Equal(buf.Bytes(), []byte("hello \xf0\x9f")) {
		t.Fatalf("Bytes = %x", buf.Bytes())
	}
	buf.Reset()
	if buf.Len() != 0 || buf.Truncated() || buf.Dropped() != 0 {
		t.Fatal("Reset did not clear buffer state")
	}

	strict := safefs.NewStrictLimitedBuffer(4)
	if _, err := strict.WriteString("abcd"); err != nil {
		t.Fatalf("strict write within limit: %v", err)
	}
	if _, err := strict.WriteString("e"); !errors.Is(err, safefs.ErrBufferLimitExceeded) {
		t.Fatalf("strict overflow = %v, want ErrBufferLimitExceeded", err)
	}
}
