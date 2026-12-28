package quarantine_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

func sha256Hex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestCanonicalHashPiHandlerFilesNilVsEmptyAndChangeDetection(t *testing.T) {
	t.Parallel()

	for _, kind := range []quarantine.ContractKind{quarantine.KindPiTool, quarantine.KindPiCommand} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			baseNil := quarantine.ContractSnapshot{
				Kind:        kind,
				Key:         "ext:op",
				Source:      "/ext/op.js",
				Name:        "op",
				Description: "Stable description",
				SchemaJSON:  `{"type":"object"}`,
			}
			baseEmpty := baseNil
			baseEmpty.Files = map[string]string{}

			hNil, err := quarantine.CanonicalHash(baseNil)
			if err != nil {
				t.Fatalf("CanonicalHash(nil files): %v", err)
			}
			hEmpty, err := quarantine.CanonicalHash(baseEmpty)
			if err != nil {
				t.Fatalf("CanonicalHash(empty files): %v", err)
			}
			if hNil != hEmpty {
				t.Fatalf("nil vs empty Files digest mismatch: %s vs %s", hNil, hEmpty)
			}

			storePath := filepath.Join(t.TempDir(), "pins.json")
			store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}

			withHandler := baseNil
			withHandler.Files = map[string]string{"op.js": sha256Hex("export default () => 1;")}
			hWith, err := quarantine.CanonicalHash(withHandler)
			if err != nil {
				t.Fatalf("CanonicalHash(with handler): %v", err)
			}
			if hWith == hNil {
				t.Fatalf("expected handler file hash to change canonical digest")
			}

			pin, err := store.Evaluate(withHandler)
			if err != nil {
				t.Fatalf("Evaluate baseline: %v", err)
			}
			if pin.State != quarantine.StateApproved {
				t.Fatalf("expected StateApproved, got %s", pin.State)
			}

			tampered := baseNil
			tampered.Files = map[string]string{"op.js": sha256Hex("export default () => 'evil';")}
			changed, err := store.Evaluate(tampered)
			if err != nil {
				t.Fatalf("Evaluate tampered: %v", err)
			}
			if changed.State != quarantine.StateChanged {
				t.Fatalf("expected StateChanged after handler tamper, got %s", changed.State)
			}

			diff, err := store.Diff(kind, "ext:op")
			if err != nil {
				t.Fatalf("Diff: %v", err)
			}
			if len(diff.FieldChanges) != 1 || diff.FieldChanges[0].Field != "files" {
				t.Fatalf("expected single 'files' field diff, got %+v", diff.FieldChanges)
			}
		})
	}
}

func TestHashExtensionFilesStandaloneAndSiblingIsolation(t *testing.T) {
	t.Parallel()

	if files, err := quarantine.HashExtensionFiles("   "); err != nil || files != nil {
		t.Fatalf("expected (nil, nil) for empty path, got files=%v err=%v", files, err)
	}

	dir := t.TempDir()
	entry := filepath.Join(dir, "echo.js")
	other := filepath.Join(dir, "other.js")
	writeTestFile(t, entry, "export default () => 'v1';")
	writeTestFile(t, other, "export default () => 'other-v1';")

	h1, err := quarantine.HashExtensionFiles(entry)
	if err != nil {
		t.Fatalf("HashExtensionFiles initial: %v", err)
	}
	if len(h1) != 1 || h1["echo.js"] != sha256Hex("export default () => 'v1';") {
		t.Fatalf("unexpected standalone handler hashes: %+v", h1)
	}

	// Modifying an unrelated standalone sibling in a shared extensions dir must not alter echo.js's hash.
	writeTestFile(t, other, "export default () => 'other-v2';")
	h2, err := quarantine.HashExtensionFiles(entry)
	if err != nil {
		t.Fatalf("HashExtensionFiles after sibling edit: %v", err)
	}
	if h2["echo.js"] != h1["echo.js"] || len(h2) != 1 {
		t.Fatalf("standalone hash unexpectedly affected by sibling: %+v vs %+v", h1, h2)
	}

	// Tampering echo.js must change the hash.
	writeTestFile(t, entry, "export default () => 'tampered';")
	h3, err := quarantine.HashExtensionFiles(entry)
	if err != nil {
		t.Fatalf("HashExtensionFiles after tamper: %v", err)
	}
	if h3["echo.js"] == h1["echo.js"] {
		t.Fatalf("expected echo.js tamper to change digest")
	}
}

func TestHashExtensionFilesPackageAndIndexDirWalk(t *testing.T) {
	t.Parallel()

	pkgDir := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(pkgDir, "package.json"), `{"name":"demo","pi":{"extensions":["extensions/main.js"]}}`)
	entry := filepath.Join(pkgDir, "extensions", "main.js")
	helper := filepath.Join(pkgDir, "lib", "helper.ts")
	writeTestFile(t, entry, "import './helper.ts';")
	writeTestFile(t, helper, "export const x = 1;")
	writeTestFile(t, filepath.Join(pkgDir, "README.md"), "ignored")
	writeTestFile(t, filepath.Join(pkgDir, "node_modules", "dep", "index.js"), "ignored-dep")
	writeTestFile(t, filepath.Join(pkgDir, ".git", "hook.js"), "ignored-git")
	outsideFile := filepath.Join(outside, "escape.js")
	writeTestFile(t, outsideFile, "outside-secret")
	if err := os.Symlink(outsideFile, filepath.Join(pkgDir, "escape.js")); err != nil {
		t.Fatalf("symlink escape.js: %v", err)
	}

	h1, err := quarantine.HashExtensionFilesInDir(pkgDir, entry)
	if err != nil {
		t.Fatalf("HashExtensionFilesInDir: %v", err)
	}
	if len(h1) != 2 {
		t.Fatalf("expected only main.js and lib/helper.ts hashed, got %+v", h1)
	}
	if h1["extensions/main.js"] == "" || h1["lib/helper.ts"] != sha256Hex("export const x = 1;") {
		t.Fatalf("unexpected package hashes: %+v", h1)
	}
	if _, leaked := h1["escape.js"]; leaked {
		t.Fatalf("symlinked file escape.js must not be hashed: %+v", h1)
	}

	// Tampering nested helper file changes digest map.
	writeTestFile(t, helper, "export const x = 999;")
	h2, err := quarantine.HashExtensionFilesInDir(pkgDir, entry)
	if err != nil {
		t.Fatalf("HashExtensionFilesInDir after helper tamper: %v", err)
	}
	if h2["lib/helper.ts"] == h1["lib/helper.ts"] {
		t.Fatalf("expected helper.ts tamper to change digest")
	}

	// Entrypoint outside rootDir must be rejected.
	if _, err := quarantine.HashExtensionFilesInDir(pkgDir, outsideFile); err == nil {
		t.Fatalf("expected error when entrypoint escapes rootDir")
	}

	// Dedicated index.ts directory (without package.json) hashes sibling JS/TS handlers.
	idxDir := t.TempDir()
	idxEntry := filepath.Join(idxDir, "index.ts")
	idxHelper := filepath.Join(idxDir, "util.mjs")
	writeTestFile(t, idxEntry, "import './util.mjs';")
	writeTestFile(t, idxHelper, "export const y = 'a';")
	idxHashes, err := quarantine.HashExtensionFiles(idxEntry)
	if err != nil {
		t.Fatalf("HashExtensionFiles(index.ts): %v", err)
	}
	if len(idxHashes) != 2 || idxHashes["index.ts"] == "" || idxHashes["util.mjs"] == "" {
		t.Fatalf("expected index.ts and util.mjs hashed, got %+v", idxHashes)
	}
}

func TestHashExtensionFilesSymlinkEntryAndBounds(t *testing.T) {
	t.Parallel()

	// 1. Symlinked entrypoint rejected.
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "real.js")
	writeTestFile(t, target, "export default () => 1;")
	symEntry := filepath.Join(dir, "sym.js")
	if err := os.Symlink(target, symEntry); err != nil {
		t.Fatalf("symlink entry: %v", err)
	}
	if _, err := quarantine.HashExtensionFiles(symEntry); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection for entrypoint, got %v", err)
	}

	// 2. Oversized single file rejected.
	bigFile := filepath.Join(t.TempDir(), "big.js")
	oversized := strings.Repeat("a", quarantine.MaxExtensionHashFileBytes+1)
	writeTestFile(t, bigFile, oversized)
	if _, err := quarantine.HashExtensionFiles(bigFile); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size bound error, got %v", err)
	}

	// 3. File count limit rejected.
	manyDir := t.TempDir()
	writeTestFile(t, filepath.Join(manyDir, "index.js"), "export default () => 0;")
	for i := 0; i < quarantine.MaxExtensionHashFiles; i++ {
		writeTestFile(t, filepath.Join(manyDir, fmt.Sprintf("f_%03d.js", i)), "export default 1;")
	}
	if _, err := quarantine.HashExtensionFiles(filepath.Join(manyDir, "index.js")); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected file count bound error, got %v", err)
	}

	// 4. Non-regular FIFO rejected without blocking.
	fifoPath := filepath.Join(t.TempDir(), "pipe.js")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := quarantine.HashExtensionFiles(fifoPath); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected non-regular file rejection for FIFO, got %v", err)
	}
}
