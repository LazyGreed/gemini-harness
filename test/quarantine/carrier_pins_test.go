package quarantine_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

func TestCarrierContractKindsValidAndIsolated(t *testing.T) {
	t.Parallel()

	for _, kind := range []quarantine.ContractKind{quarantine.KindGuidance, quarantine.KindHook} {
		if !kind.Valid() {
			t.Fatalf("expected ContractKind %q to be valid", kind)
		}
	}

	guidanceSnap := quarantine.ContractSnapshot{
		Kind:    quarantine.KindGuidance,
		Key:     "AGENTS.md",
		Source:  "AGENTS.md",
		Name:    "AGENTS.md",
		Content: "rule one\r\nrule two\n",
	}
	guidanceLF := guidanceSnap
	guidanceLF.Content = "rule one\nrule two\n"

	hCRLF, err := quarantine.CanonicalHash(guidanceSnap)
	if err != nil {
		t.Fatalf("CanonicalHash(guidance CRLF): %v", err)
	}
	hLF, err := quarantine.CanonicalHash(guidanceLF)
	if err != nil {
		t.Fatalf("CanonicalHash(guidance LF): %v", err)
	}
	if !strings.HasPrefix(hCRLF, "sha256:") || hCRLF != hLF {
		t.Fatalf("expected matching sha256 canonical hashes for CRLF/LF guidance, got %q vs %q", hCRLF, hLF)
	}

	hookSnap := quarantine.ContractSnapshot{
		Kind:    quarantine.KindHook,
		Key:     "AGENTS.md",
		Source:  ".harness/hooks.toml",
		Name:    "hooks.toml",
		Content: guidanceLF.Content,
	}
	hHook, err := quarantine.CanonicalHash(hookSnap)
	if err != nil {
		t.Fatalf("CanonicalHash(hook): %v", err)
	}
	if hHook == hLF {
		t.Fatalf("expected distinct hashes for guidance vs hook kinds with same key/content, both got %q", hHook)
	}

	storePath := filepath.Join(t.TempDir(), ".harness", "private", "contract-pins.json")
	store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	gPin, err := store.Evaluate(guidanceLF)
	if err != nil {
		t.Fatalf("Evaluate(guidance): %v", err)
	}
	hkPin, err := store.Evaluate(hookSnap)
	if err != nil {
		t.Fatalf("Evaluate(hook): %v", err)
	}
	if gPin.State != quarantine.StateApproved || hkPin.State != quarantine.StateApproved {
		t.Fatalf("expected auto-baseline approved states, got guidance=%s hook=%s", gPin.State, hkPin.State)
	}

	// Mutating guidance triggers StateChanged while hook pin stays unaffected.
	mutated := guidanceLF
	mutated.Content = "rule one\nrule injected\n"
	changedPin, err := store.Evaluate(mutated)
	if err != nil {
		t.Fatalf("Evaluate(mutated guidance): %v", err)
	}
	if changedPin.State != quarantine.StateChanged {
		t.Fatalf("expected StateChanged on mutated guidance, got %s", changedPin.State)
	}
	if gotHook, ok := store.Get(quarantine.KindHook, hookSnap.Key); !ok || gotHook.State != quarantine.StateApproved {
		t.Fatalf("expected hook pin unaffected and approved, got ok=%v pin=%+v", ok, gotHook)
	}
	if gList := store.List(quarantine.KindGuidance, true); len(gList) != 1 || gList[0].Key != "AGENTS.md" {
		t.Fatalf("expected 1 quarantined guidance pin, got %+v", gList)
	}
	if hList := store.List(quarantine.KindHook, true); len(hList) != 0 {
		t.Fatalf("expected 0 quarantined hook pins, got %+v", hList)
	}

	// Reopening preserves both kinds cleanly.
	reopened, err := quarantine.OpenStore(storePath, quarantine.PolicyPending)
	if err != nil {
		t.Fatalf("reopen OpenStore: %v", err)
	}
	if got, ok := reopened.Get(quarantine.KindGuidance, "AGENTS.md"); !ok || got.State != quarantine.StateChanged {
		t.Fatalf("expected persisted changed guidance pin after reopen, got ok=%v pin=%+v", ok, got)
	}
	if got, ok := reopened.Get(quarantine.KindHook, hookSnap.Key); !ok || got.State != quarantine.StateApproved {
		t.Fatalf("expected persisted approved hook pin after reopen, got ok=%v pin=%+v", ok, got)
	}
	if _, err := reopened.Approve(quarantine.KindGuidance, "AGENTS.md"); err != nil {
		t.Fatalf("Approve guidance: %v", err)
	}
	if got, ok := reopened.Get(quarantine.KindGuidance, "AGENTS.md"); !ok || got.State != quarantine.StateApproved {
		t.Fatalf("expected approved guidance pin after Approve, got ok=%v pin=%+v", ok, got)
	}

	// PolicyPending holds unseen hook contract in StatePending until approved.
	pendingPath := filepath.Join(t.TempDir(), "pending-pins.json")
	pendingStore, err := quarantine.OpenStore(pendingPath, quarantine.PolicyPending)
	if err != nil {
		t.Fatalf("OpenStore pending: %v", err)
	}
	pPin, err := pendingStore.Evaluate(hookSnap)
	if err != nil {
		t.Fatalf("Evaluate pending hook: %v", err)
	}
	if pPin.State != quarantine.StatePending {
		t.Fatalf("expected StatePending for unseen hook under PolicyPending, got %s", pPin.State)
	}
}
