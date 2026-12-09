package cua_test

import (
	"encoding/json"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cua"
)

func TestCUACatalogAndValidation(t *testing.T) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(cua.RawCatalogJSON(), &entries); err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool, len(entries))
	for name := range entries {
		names["cua_"+name] = true
	}
	specs, err := cua.Catalog(names)
	if err != nil || len(specs) != 42 {
		t.Fatalf("expected 42 CUA specs, got %d, err=%v", len(specs), err)
	}

	// Missing $defs in CheckRunSteps must fail cleanly without panicking.
	if err := cua.CheckRunSteps(cua.SchemaFields{}, map[string]any{}); err == nil {
		t.Fatal("expected error when run_steps schema lacks $defs")
	}
}
