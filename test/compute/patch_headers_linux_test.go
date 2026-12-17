//go:build linux

package compute_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
)

func TestApplyPatchBareAbsoluteHostVsSandbox(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "note.txt")
	writeFixture(t, outsideFile, "alpha\nbeta\n")

	// 1. Host mode accepts standard bare diff -u headers with timestamps.
	hostEng, err := compute.New(compute.Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()

	bareDiff := fmt.Sprintf("--- %s\t2026-01-01 00:00:00 +0000\n+++ %s\t2026-01-01 00:00:01 +0000\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+BETA\n", outsideFile, outsideFile)
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": bareDiff}); err != nil {
		t.Fatalf("host apply_patch bare abs failed: %v", err)
	}
	got, err := os.ReadFile(outsideFile)
	if err != nil || string(got) != "alpha\nBETA\n" {
		t.Fatalf("unexpected outside file content: %q %v", string(got), err)
	}

	// 2. Host mode keeps compatibility with a//abs/path headers.
	doubleSlashDiff := fmt.Sprintf("--- a/%s\n+++ b/%s\n@@ -1,2 +1,2 @@\n alpha\n-BETA\n+GAMMA\n", outsideFile, outsideFile)
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": doubleSlashDiff}); err != nil {
		t.Fatalf("host apply_patch a//abs failed: %v", err)
	}
	got, err = os.ReadFile(outsideFile)
	if err != nil || string(got) != "alpha\nGAMMA\n" {
		t.Fatalf("unexpected outside file content after a//abs: %q %v", string(got), err)
	}

	// 3. Host mode supports /dev/null create and delete for bare absolute paths.
	createdFile := filepath.Join(outsideDir, "created.txt")
	createDiff := fmt.Sprintf("--- /dev/null\t1970-01-01 00:00:00 +0000\n+++ %s\t2026-01-01 00:00:00 +0000\n@@ -0,0 +1,2 @@\n+hello\n+world\n", createdFile)
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": createDiff}); err != nil {
		t.Fatalf("host apply_patch /dev/null create failed: %v", err)
	}
	got, err = os.ReadFile(createdFile)
	if err != nil || string(got) != "hello\nworld\n" {
		t.Fatalf("unexpected created file content: %q %v", string(got), err)
	}

	deleteDiff := fmt.Sprintf("--- %s\t2026-01-01 00:00:00 +0000\n+++ /dev/null\t1970-01-01 00:00:00 +0000\n@@ -1,2 +0,0 @@\n-hello\n-world\n", createdFile)
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": deleteDiff}); err != nil {
		t.Fatalf("host apply_patch /dev/null delete failed: %v", err)
	}
	if _, err := os.Stat(createdFile); !os.IsNotExist(err) {
		t.Fatalf("expected createdFile deleted, stat err=%v", err)
	}

	// 4. a/tmp/... resolves relative to workspace, never hijacking /tmp/...
	wsTmpFile := filepath.Join(root, "tmp", "local.txt")
	writeFixture(t, wsTmpFile, "one\n")
	relTmpDiff := "--- a/tmp/local.txt\n+++ b/tmp/local.txt\n@@ -1 +1 @@\n-one\n+two\n"
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": relTmpDiff}); err != nil {
		t.Fatalf("host apply_patch a/tmp/local.txt failed: %v", err)
	}
	got, err = os.ReadFile(wsTmpFile)
	if err != nil || string(got) != "two\n" {
		t.Fatalf("expected workspace tmp/local.txt updated, got %q %v", string(got), err)
	}

	// 5. Sandbox mode rejects both bare /abs and a//abs outside-workspace patches.
	sbEng, err := compute.New(compute.Config{Root: root, ExecutionMode: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	defer sbEng.Close()

	if _, err := sbEng.Call(context.Background(), "apply_patch", map[string]any{"patch": bareDiff}); err == nil {
		t.Fatal("expected sandbox mode to reject bare outside-workspace diff")
	}
	if _, err := sbEng.Call(context.Background(), "apply_patch", map[string]any{"patch": doubleSlashDiff}); err == nil {
		t.Fatal("expected sandbox mode to reject a//abs outside-workspace diff")
	}
}

func TestApplyPatchQuotedPathsWithSpaces(t *testing.T) {
	root := t.TempDir()
	wsFile := filepath.Join(root, "dir with spaces", "my file.txt")
	writeFixture(t, wsFile, "old line\n")

	outsideDir := t.TempDir()
	extFile := filepath.Join(outsideDir, "foo bar.txt")
	writeFixture(t, extFile, "before\n")

	hostEng, err := compute.New(compute.Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()

	wsDiff := "--- \"a/dir with spaces/my file.txt\"\t2026-01-01 00:00:00 +0000\n+++ \"b/dir with spaces/my file.txt\"\t2026-01-01 00:00:01 +0000\n@@ -1 +1 @@\n-old line\n+new line\n"
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": wsDiff}); err != nil {
		t.Fatalf("quoted workspace patch failed: %v", err)
	}
	got, err := os.ReadFile(wsFile)
	if err != nil || string(got) != "new line\n" {
		t.Fatalf("unexpected wsFile content: %q %v", string(got), err)
	}

	extDiff := fmt.Sprintf("--- %q\t2026-01-01\n+++ %q\t2026-01-01\n@@ -1 +1 @@\n-before\n+after\n", extFile, extFile)
	if _, err := hostEng.Call(context.Background(), "apply_patch", map[string]any{"patch": extDiff}); err != nil {
		t.Fatalf("quoted host abs patch failed: %v", err)
	}
	got, err = os.ReadFile(extFile)
	if err != nil || string(got) != "after\n" {
		t.Fatalf("unexpected extFile content: %q %v", string(got), err)
	}
}

func TestFileEditUnifiedDiffAbsolutePathEmitter(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	extFile := filepath.Join(outsideDir, "editme.txt")
	writeFixture(t, extFile, "hello\nworld\n")
	wsFile := filepath.Join(root, "local.txt")
	writeFixture(t, wsFile, "hello\nworld\n")

	hostEng, err := compute.New(compute.Config{Root: root, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()

	res, err := hostEng.Call(context.Background(), "file_edit", map[string]any{
		"path":     extFile,
		"old_text": "world",
		"new_text": "host",
	})
	if err != nil {
		t.Fatalf("host file_edit failed: %v", err)
	}
	diff, _ := res.(map[string]any)["diff"].(string)
	if !strings.Contains(diff, "--- "+extFile+"\n+++ "+extFile+"\n") {
		t.Fatalf("expected bare abs diff headers, got:\n%s", diff)
	}
	if strings.Contains(diff, "--- a//") || strings.Contains(diff, "+++ b//") {
		t.Fatalf("unexpected double-slash header in diff:\n%s", diff)
	}

	wsRes, err := hostEng.Call(context.Background(), "file_edit", map[string]any{
		"path":     "local.txt",
		"old_text": "world",
		"new_text": "workspace",
	})
	if err != nil {
		t.Fatalf("workspace file_edit failed: %v", err)
	}
	wsDiff, _ := wsRes.(map[string]any)["diff"].(string)
	if !strings.Contains(wsDiff, "--- a/local.txt\n+++ b/local.txt\n") {
		t.Fatalf("expected standard a/b diff headers for relative path, got:\n%s", wsDiff)
	}
}

func TestFileReadBinaryAndOversizedImageRefusalOKFalse(t *testing.T) {
	root := t.TempDir()
	binPath := filepath.Join(root, "blob.bin")
	if err := os.WriteFile(binPath, []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}

	// PNG magic header + >5 MiB payload triggers oversized-image refusal.
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	bigPNG := append(pngHeader, bytes.Repeat([]byte{0x00}, 5*1024*1024+16)...)
	imgPath := filepath.Join(root, "huge.png")
	if err := os.WriteFile(imgPath, bigPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	binRes, err := eng.Call(context.Background(), "file_read", map[string]any{"path": "blob.bin"})
	if err != nil {
		t.Fatalf("binary file_read returned unexpected err: %v", err)
	}
	binMap, ok := binRes.(map[string]any)
	if !ok {
		t.Fatalf("expected map result for binary refusal, got %T", binRes)
	}
	if okVal, present := binMap["ok"].(bool); !present || okVal {
		t.Fatalf("expected ok=false on binary refusal, got %#v", binMap)
	}
	if binMap["is_binary"] != true || binMap["error"] == "" {
		t.Fatalf("expected binary refusal metadata, got %#v", binMap)
	}

	imgRes, err := eng.Call(context.Background(), "file_read", map[string]any{"path": "huge.png"})
	if err != nil {
		t.Fatalf("oversized image file_read returned unexpected err: %v", err)
	}
	imgMap, ok := imgRes.(map[string]any)
	if !ok {
		t.Fatalf("expected map result for oversized image refusal, got %T", imgRes)
	}
	if okVal, present := imgMap["ok"].(bool); !present || okVal {
		t.Fatalf("expected ok=false on oversized image refusal, got %#v", imgMap)
	}
	if imgMap["is_binary"] != true || imgMap["mime_type"] != "image/png" || imgMap["error"] == "" {
		t.Fatalf("expected oversized image refusal metadata, got %#v", imgMap)
	}
}
