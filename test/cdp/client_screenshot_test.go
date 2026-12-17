package cdp_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cdp"
)

func TestWriteScreenshotFile_SymlinkedRootRejectsIntermediateSymlink(t *testing.T) {
	baseDir := t.TempDir()
	realRoot := filepath.Join(baseDir, "real-workspace")
	linkRoot := filepath.Join(baseDir, "link-workspace")
	outsideNested := filepath.Join(baseDir, "outside", "nested")

	for _, dir := range []string{realRoot, outsideNested} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	// Intermediate symlink under root pointing to outside/nested.
	// Using a real subdirectory beneath the symlink ensures os.Lstat(dirPath)
	// sees a regular directory, catching any fallback to os.Open(dirPath).
	if err := os.Symlink(filepath.Join(baseDir, "outside"), filepath.Join(realRoot, "dirlink")); err != nil {
		t.Fatal(err)
	}

	client, err := cdp.New(linkRoot, "")
	if err != nil {
		t.Fatalf("New(%q): %v", linkRoot, err)
	}
	defer client.Close()
	client.SetHostMode(func() bool { return false })

	// 1. Raw symlinked root prefix + intermediate symlink under root must fail with ELOOP/ENOTDIR.
	viaRawRoot := filepath.Join(linkRoot, "dirlink", "nested", "escape-raw.png")
	if err := client.WriteScreenshotFile(viaRawRoot, []byte("evil")); err == nil || (!errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR)) {
		t.Fatalf("WriteScreenshotFile(%q) err = %v, want ELOOP or ENOTDIR", viaRawRoot, err)
	}
	if _, err := os.Stat(filepath.Join(outsideNested, "escape-raw.png")); !os.IsNotExist(err) {
		t.Fatalf("escape-raw.png must not be created outside root, stat err = %v", err)
	}

	// 2. Canonicalized root prefix + intermediate symlink under root must also fail with ELOOP/ENOTDIR.
	viaCanonicalRoot := filepath.Join(realRoot, "dirlink", "nested", "escape-canon.png")
	if err := client.WriteScreenshotFile(viaCanonicalRoot, []byte("evil")); err == nil || (!errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR)) {
		t.Fatalf("WriteScreenshotFile(%q) err = %v, want ELOOP or ENOTDIR", viaCanonicalRoot, err)
	}
	if _, err := os.Stat(filepath.Join(outsideNested, "escape-canon.png")); !os.IsNotExist(err) {
		t.Fatalf("escape-canon.png must not be created outside root, stat err = %v", err)
	}

	// 3. Legitimate nested path under symlinked root succeeds.
	okPath := filepath.Join(linkRoot, "shots", "nested", "ok.png")
	if err := client.WriteScreenshotFile(okPath, []byte("png-ok")); err != nil {
		t.Fatalf("WriteScreenshotFile(%q) failed: %v", okPath, err)
	}
	got, err := os.ReadFile(filepath.Join(realRoot, "shots", "nested", "ok.png"))
	if err != nil || string(got) != "png-ok" {
		t.Fatalf("read written screenshot = %q, err = %v; want png-ok", string(got), err)
	}
}

func TestWriteScreenshotFile_AtomicRenameAndCleanup(t *testing.T) {
	baseDir := t.TempDir()
	root := filepath.Join(baseDir, "workspace")
	outsideDir := filepath.Join(baseDir, "outside")
	for _, dir := range []string{root, outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	client, err := cdp.New(root, "")
	if err != nil {
		t.Fatalf("New(%q): %v", root, err)
	}
	defer client.Close()

	shotDir := filepath.Join(root, "atomic")
	shotPath := filepath.Join(shotDir, "shot.png")

	// Initial write.
	if err := client.WriteScreenshotFile(shotPath, []byte("version-1")); err != nil {
		t.Fatalf("initial WriteScreenshotFile failed: %v", err)
	}
	info1, err := os.Lstat(shotPath)
	if err != nil {
		t.Fatalf("lstat initial screenshot: %v", err)
	}
	stat1, ok := info1.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected Stat_t type %T", info1.Sys())
	}

	// Hold an open descriptor to the original file to prove overwrite is atomic
	// (new inode via renameat) rather than in-place O_TRUNC.
	oldFD, err := os.Open(shotPath)
	if err != nil {
		t.Fatalf("open original screenshot: %v", err)
	}
	defer oldFD.Close()

	// Overwrite with new contents.
	if err := client.WriteScreenshotFile(shotPath, []byte("version-2-updated")); err != nil {
		t.Fatalf("overwrite WriteScreenshotFile failed: %v", err)
	}

	info2, err := os.Lstat(shotPath)
	if err != nil {
		t.Fatalf("lstat updated screenshot: %v", err)
	}
	stat2, ok := info2.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected Stat_t type %T", info2.Sys())
	}
	if stat1.Ino == stat2.Ino {
		t.Fatalf("expected atomic rename to replace inode, got identical inode %d", stat2.Ino)
	}

	oldBytes, err := io.ReadAll(oldFD)
	if err != nil || string(oldBytes) != "version-1" {
		t.Fatalf("old fd read = %q, err = %v; want version-1 (not truncated in place)", string(oldBytes), err)
	}
	newBytes, err := os.ReadFile(shotPath)
	if err != nil || string(newBytes) != "version-2-updated" {
		t.Fatalf("new file read = %q, err = %v; want version-2-updated", string(newBytes), err)
	}

	// Symlink target must not be clobbered and no temp files may remain.
	outsideTarget := filepath.Join(outsideDir, "keep.png")
	if err := os.WriteFile(outsideTarget, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	leafLink := filepath.Join(shotDir, "leaf-link.png")
	if err := os.Symlink(outsideTarget, leafLink); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteScreenshotFile(leafLink, []byte("clobber")); err == nil || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("WriteScreenshotFile(symlink leaf) err = %v, want ELOOP", err)
	}
	gotOutside, err := os.ReadFile(outsideTarget)
	if err != nil || string(gotOutside) != "untouched" {
		t.Fatalf("symlink target modified: got %q, err = %v", string(gotOutside), err)
	}

	// Non-regular destination (directory) must be rejected without leaving temp files.
	dirTarget := filepath.Join(shotDir, "subdir-as-file")
	if err := os.Mkdir(dirTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteScreenshotFile(dirTarget, []byte("data")); err == nil {
		t.Fatalf("WriteScreenshotFile(%q) succeeded on directory, want error", dirTarget)
	}

	// Verify no temporary files were left behind in shotDir.
	entries, err := os.ReadDir(shotDir)
	if err != nil {
		t.Fatalf("readdir %q: %v", shotDir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".screenshot-") || strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file found in %q: %s", shotDir, entry.Name())
		}
	}
}
