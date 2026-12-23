package hooks_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hooks"
)

func TestSnapshotEditBackupsSkipsSymlinksAndOversized(t *testing.T) {
	root := t.TempDir()
	regPath := filepath.Join(root, "regular.txt")
	if err := os.WriteFile(regPath, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "link.txt")
	if err := os.Symlink(regPath, linkPath); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(root, "big.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(hooks.MaxEditBackupBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	backups, err := hooks.SnapshotEditBackups(root, []string{"regular.txt", "link.txt", "big.bin", "new.txt"}, false)
	if err != nil {
		t.Fatalf("SnapshotEditBackups unexpected error: %v", err)
	}
	var rels []string
	for _, b := range backups {
		rels = append(rels, b.Rel)
	}
	if !slices.Contains(rels, "regular.txt") || !slices.Contains(rels, "new.txt") {
		t.Fatalf("expected regular.txt and new.txt in backups, got %v", rels)
	}
	if slices.Contains(rels, "link.txt") {
		t.Fatalf("symlink link.txt must be skipped in SnapshotEditBackups: %v", rels)
	}
	if slices.Contains(rels, "big.bin") {
		t.Fatalf("oversized big.bin must be skipped in SnapshotEditBackups: %v", rels)
	}
}

func TestSnapshotEditBackupsSurfacesPathEscapeError(t *testing.T) {
	root := t.TempDir()
	if _, err := hooks.SnapshotEditBackups(root, []string{"../escape.txt"}, false); err == nil {
		t.Fatal("expected SnapshotEditBackups to surface sandbox path error")
	}
}

func TestHooksLoadRejectsUndecodedKeysAndBadGlobs(t *testing.T) {
	root := t.TempDir()
	hdir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(hdir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(hdir, "hooks.toml"), []byte("[[on_edit]]\nnmae = \"typo\"\ncommand = \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hooks.Load(root); err == nil || !strings.Contains(err.Error(), "nmae") {
		t.Fatalf("expected undecoded key error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(hdir, "hooks.toml"), []byte("[[on_edit]]\nname = \"badglob\"\nglob = \"[\"\ncommand = \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hooks.Load(root); err == nil || !strings.Contains(err.Error(), "invalid on_edit[0] glob") {
		t.Fatalf("expected invalid glob error, got %v", err)
	}

	if _, err := hooks.MatchesPath("[", "a.txt"); err == nil {
		t.Fatal("expected MatchesPath to surface invalid glob error")
	}
}

func TestEditMiddlewareRollbackOnBlockingHookFailure(t *testing.T) {
	root := t.TempDir()
	hdir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(hdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hdir, "hooks.toml"), []byte("[[on_edit]]\nname = \"lint\"\nglob = \"*.txt\"\ncommand = \"false\"\nblock_on_fail = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "doc.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := hooks.RunWithEditMiddleware(context.Background(), hooks.EditMiddlewareOptions{
		WorkspaceRoot: root,
		PreEditPaths:  []string{"doc.txt"},
		RunCommand: func(context.Context, string, string, int) (int, string, error) {
			return 1, "lint failed", errors.New("exit status 1")
		},
	}, func() (map[string]any, []string, error) {
		if writeErr := os.WriteFile(target, []byte("after\n"), 0o644); writeErr != nil {
			return nil, nil, writeErr
		}
		return map[string]any{"ok": true}, []string{"doc.txt"}, nil
	})
	if err == nil {
		t.Fatal("expected blocking on_edit hook failure")
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil || string(got) != "before\n" {
		t.Fatalf("expected rollback to restore %q, got %q (err=%v)", "before\n", string(got), readErr)
	}
}

func TestEditMiddlewareRollbackRefusesExternalModification(t *testing.T) {
	root := t.TempDir()
	hdir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(hdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hdir, "hooks.toml"), []byte("[[on_edit]]\nname = \"lint\"\nglob = \"*.txt\"\ncommand = \"false\"\nblock_on_fail = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "doc.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := hooks.RunWithEditMiddleware(context.Background(), hooks.EditMiddlewareOptions{
		WorkspaceRoot: root,
		PreEditPaths:  []string{"doc.txt"},
		RunCommand: func(context.Context, string, string, int) (int, string, error) {
			// External process edits the file while on_edit hook is running.
			if writeErr := os.WriteFile(target, []byte("external-edit\n"), 0o644); writeErr != nil {
				t.Fatalf("external write: %v", writeErr)
			}
			return 1, "lint failed", errors.New("exit status 1")
		},
	}, func() (map[string]any, []string, error) {
		if writeErr := os.WriteFile(target, []byte("after\n"), 0o644); writeErr != nil {
			return nil, nil, writeErr
		}
		return map[string]any{"ok": true}, []string{"doc.txt"}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("expected rollback failure on concurrent modification, got %v", err)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil || string(got) != "external-edit\n" {
		t.Fatalf("rollback clobbered external modification: got %q (err=%v)", string(got), readErr)
	}
}

func TestEditMiddlewareRollbackAlreadyDeletedNewFileIsNoOp(t *testing.T) {
	root := t.TempDir()
	hdir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(hdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hdir, "hooks.toml"), []byte("[[on_edit]]\nname = \"lint\"\nglob = \"*.txt\"\ncommand = \"false\"\nblock_on_fail = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "new.txt")

	_, err := hooks.RunWithEditMiddleware(context.Background(), hooks.EditMiddlewareOptions{
		WorkspaceRoot: root,
		PreEditPaths:  []string{"new.txt"},
		RunCommand: func(context.Context, string, string, int) (int, string, error) {
			if rmErr := os.Remove(target); rmErr != nil {
				t.Fatalf("external remove: %v", rmErr)
			}
			return 1, "lint failed", errors.New("exit status 1")
		},
	}, func() (map[string]any, []string, error) {
		if writeErr := os.WriteFile(target, []byte("created\n"), 0o644); writeErr != nil {
			return nil, nil, writeErr
		}
		return map[string]any{"ok": true}, []string{"new.txt"}, nil
	})
	if err == nil {
		t.Fatal("expected blocking hook error")
	}
	if strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("expected rollback of already-absent new file to succeed as no-op, got %v", err)
	}
	if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected target to remain absent, got stat err=%v", statErr)
	}
}
