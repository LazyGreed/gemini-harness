package contextmode_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/contextmode"
)

func TestStoreCarrierProvenanceAndLegacyCompat(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ctx-carrier")
	store, err := contextmode.NewStore(dir, contextmode.DefaultIndexOptions())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	ctx := context.Background()

	// Explicit metadata["carrier"] is normalized, persisted at top-level JSON and metadata,
	// without mutating caller's map.
	callerMeta := map[string]string{contextmode.CarrierMetadataKey: "  Skill  ", "note": "x"}
	explicit, err := store.Index(ctx, "custom:item", "hello skill world\n", callerMeta)
	if err != nil {
		t.Fatalf("Index explicit: %v", err)
	}
	if callerMeta[contextmode.CarrierMetadataKey] != "  Skill  " {
		t.Fatalf("Index mutated caller meta map: %+v", callerMeta)
	}
	if explicit.Metadata[contextmode.CarrierMetadataKey] != "skill" || contextmode.EntryCarrier(explicit) != "skill" {
		t.Fatalf("unexpected explicit carrier: meta=%+v entryCarrier=%q", explicit.Metadata, contextmode.EntryCarrier(explicit))
	}
	rawIdx, err := os.ReadFile(filepath.Join(dir, string(explicit.ID)+".idx.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawIdx, &doc); err != nil {
		t.Fatalf("unmarshal idx json: %v", err)
	}
	if doc["carrier"] != "skill" {
		t.Fatalf("idx.json top-level carrier = %#v, want %q", doc["carrier"], "skill")
	}

	// Deterministic inference from known carrier source prefixes.
	cases := []struct {
		source string
		want   string
	}{
		{"guidance:AGENTS.md", "guidance"},
		{"skill:deploy-helper", "skill"},
		{"pi:browser_search", "pi_extension"},
		{"pi_extension:custom-tool", "pi_extension"},
		{"hook:pre-commit", "hook"},
	}
	for _, tc := range cases {
		ent, err := store.Index(ctx, tc.source, "sample content\n", nil)
		if err != nil {
			t.Fatalf("Index(%s): %v", tc.source, err)
		}
		if ent.Metadata[contextmode.CarrierMetadataKey] != tc.want || contextmode.EntryCarrier(ent) != tc.want {
			t.Fatalf("source %q carrier = %q (meta=%+v), want %q", tc.source, contextmode.EntryCarrier(ent), ent.Metadata, tc.want)
		}
		got, err := store.Get(ctx, ent.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", tc.source, err)
		}
		if got.Metadata[contextmode.CarrierMetadataKey] != tc.want {
			t.Fatalf("reloaded carrier for %q = %+v, want %q", tc.source, got.Metadata, tc.want)
		}
	}

	// Explicit metadata["carrier"] wins over source prefix.
	override, err := store.Index(ctx, "skill:wrapped", "body\n", map[string]string{contextmode.CarrierMetadataKey: "pi_extension"})
	if err != nil {
		t.Fatalf("Index override: %v", err)
	}
	if override.Metadata[contextmode.CarrierMetadataKey] != "pi_extension" {
		t.Fatalf("expected explicit carrier override, got %+v", override.Metadata)
	}

	// Non-carrier sources omit carrier everywhere and leave nil Metadata untouched.
	plain, err := store.Index(ctx, "shell:go-test", "ok\n", nil)
	if err != nil {
		t.Fatalf("Index plain: %v", err)
	}
	if plain.Metadata != nil || contextmode.EntryCarrier(plain) != "" {
		t.Fatalf("expected nil metadata and empty carrier for shell source, got meta=%+v carrier=%q", plain.Metadata, contextmode.EntryCarrier(plain))
	}
	plainRaw, err := os.ReadFile(filepath.Join(dir, string(plain.ID)+".idx.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainRaw), `"carrier"`) {
		t.Fatalf("expected omitted carrier field in idx.json, got %s", string(plainRaw))
	}

	// Legacy .idx.json without top-level "carrier" or metadata.carrier remains readable.
	legacyID := contextmode.EntryID("ctx-legacy-0001")
	legacyDoc := map[string]any{
		"entry": map[string]any{
			"id":            string(legacyID),
			"source":        "shell:legacy",
			"content_bytes": 3,
			"line_count":    1,
			"chunk_count":   1,
			"sha256":        strings.Repeat("a", 64),
			"created_at":    time.Now().UTC().Format(time.RFC3339Nano),
		},
		"line_offsets":   []int{0},
		"chunks":         []any{},
		"inverted_index": map[string][]int{},
	}
	legacyBytes, err := json.Marshal(legacyDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, string(legacyID)+".raw"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, string(legacyID)+".idx.json"), legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	legacyGot, err := store.Get(ctx, legacyID)
	if err != nil {
		t.Fatalf("Get legacy entry: %v", err)
	}
	if legacyGot.Metadata != nil || contextmode.EntryCarrier(legacyGot) != "" {
		t.Fatalf("legacy entry unexpectedly gained metadata/carrier: %+v", legacyGot)
	}

	// Top-level "carrier" without metadata.carrier populates normalized metadata on load.
	topID := contextmode.EntryID("ctx-top-0002")
	topDoc := map[string]any{
		"carrier": "PI_EXTENSION",
		"entry": map[string]any{
			"id":            string(topID),
			"source":        "custom:top",
			"content_bytes": 3,
			"line_count":    1,
			"chunk_count":   1,
			"sha256":        strings.Repeat("b", 64),
			"created_at":    time.Now().UTC().Format(time.RFC3339Nano),
		},
		"line_offsets":   []int{0},
		"chunks":         []any{},
		"inverted_index": map[string][]int{},
	}
	topBytes, err := json.Marshal(topDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, string(topID)+".raw"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, string(topID)+".idx.json"), topBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	topGot, err := store.Get(ctx, topID)
	if err != nil {
		t.Fatalf("Get top-carrier entry: %v", err)
	}
	if topGot.Metadata[contextmode.CarrierMetadataKey] != "pi_extension" || contextmode.EntryCarrier(topGot) != "pi_extension" {
		t.Fatalf("expected normalized carrier from top-level field, got %+v", topGot.Metadata)
	}
}
