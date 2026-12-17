package hooks_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hooks"
)

func TestRestoreEditBackupsDoesNotFollowSwappedSymlink(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "target.txt")
	victim := filepath.Join(tmp, "victim.txt")

	origData := []byte("original content\n")
	victimData := []byte("do not overwrite\n")

	if err := os.WriteFile(target, origData, 0o640); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatalf("chmod target: %v", err)
	}
	if err := os.WriteFile(victim, victimData, 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}

	backups, err := hooks.SnapshotEditBackups(tmp, []string{"target.txt"}, false)
	if err != nil {
		t.Fatalf("SnapshotEditBackups: %v", err)
	}
	if len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %d", len(backups))
	}
	origMode := backups[0].Mode

	// Swap target with a symlink pointing to victim before rollback.
	if err := os.Remove(target); err != nil {
		t.Fatalf("remove target: %v", err)
	}
	if err := os.Symlink(victim, target); err != nil {
		t.Fatalf("symlink target -> victim: %v", err)
	}

	if err := hooks.RestoreEditBackups(backups); err != nil {
		t.Fatalf("RestoreEditBackups: %v", err)
	}

	// Victim must remain untouched.
	gotVictim, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(gotVictim) != string(victimData) {
		t.Fatalf("victim file was modified via symlink: got %q, want %q", gotVictim, victimData)
	}

	// Target must be replaced atomically with a regular file containing original content and mode.
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat target: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("target is still a symlink after restore")
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("target is not a regular file after restore: mode=%v", info.Mode())
	}
	if info.Mode().Perm() != origMode {
		t.Fatalf("target mode = %o, want %o", info.Mode().Perm(), origMode)
	}
	gotTarget, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(gotTarget) != string(origData) {
		t.Fatalf("target content = %q, want %q", gotTarget, origData)
	}
}

func TestRestoreEditBackupsRemovesNewlyCreatedFile(t *testing.T) {
	tmp := t.TempDir()
	created := filepath.Join(tmp, "created.txt")

	backups, err := hooks.SnapshotEditBackups(tmp, []string{"created.txt"}, false)
	if err != nil {
		t.Fatalf("SnapshotEditBackups: %v", err)
	}
	if len(backups) != 1 || backups[0].Existed {
		t.Fatalf("expected 1 non-existent backup entry, got %+v", backups)
	}

	if err := os.WriteFile(created, []byte("new\n"), 0o600); err != nil {
		t.Fatalf("write created file: %v", err)
	}
	if err := hooks.RestoreEditBackups(backups); err != nil {
		t.Fatalf("RestoreEditBackups: %v", err)
	}
	if _, err := os.Lstat(created); !os.IsNotExist(err) {
		t.Fatalf("expected created file to be removed, lstat err = %v", err)
	}
}
