package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestLiveReloadableKeysMatchesSchema(t *testing.T) {
	schema := config.Schema()
	want := make([]string, 0)
	for _, spec := range schema {
		if spec.LiveReloadable {
			want = append(want, spec.Key)
		}
	}
	slices.Sort(want)

	got := config.LiveReloadableKeys()
	if len(got) == 0 {
		t.Fatal("expected at least one live-reloadable config key")
	}
	if !slices.IsSorted(got) {
		t.Fatalf("LiveReloadableKeys() is not sorted: %v", got)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("LiveReloadableKeys() mismatch:\n got: %v\nwant: %v", got, want)
	}

	if len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Fatalf("LiveReloadableKeys() contains duplicates: %v", got)
	}

	restartOnly := []string{
		"execution_mode",
		"auto_resume_unclean",
		"host",
		"port",
		"disable_desktop",
		"tunnel_name",
	}
	for _, key := range restartOnly {
		if slices.Contains(got, key) {
			t.Errorf("restart-required key %q must not be in LiveReloadableKeys()", key)
		}
	}

	got[0] = "mutated"
	second := config.LiveReloadableKeys()
	if !slices.Equal(second, want) {
		t.Fatalf("LiveReloadableKeys() was not deterministic/isolated across calls:\n got: %v\nwant: %v", second, want)
	}
}

func TestLiveReloadableSummary(t *testing.T) {
	keys := config.LiveReloadableKeys()
	want := strings.Join(keys, ", ")
	got := config.LiveReloadableSummary()
	if got == "" {
		t.Fatal("LiveReloadableSummary() must not be empty")
	}
	if got != want {
		t.Fatalf("LiveReloadableSummary() mismatch:\n got: %q\nwant: %q", got, want)
	}
}
