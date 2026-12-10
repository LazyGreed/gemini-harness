package piext_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestNestedExtensionSubdirDiscoveryZeroWarnings(t *testing.T) {
	requireRuntime(t)
	pkgDir := filepath.Join(t.TempDir(), "pi-tps")
	testutil.WriteFile(t, filepath.Join(pkgDir, "package.json"), `{
  "name": "@monotykamary/pi-tps",
  "pi": {
    "extensions": ["./extensions"]
  }
}`)
	testutil.WriteFile(t, filepath.Join(pkgDir, "extensions", "pi-tps", "index.ts"), `export default function(pi) {}`)

	ws := t.TempDir()
	home := t.TempDir()
	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:  ws,
		HomeDir:        home,
		ExtensionPaths: []string{filepath.Join(pkgDir, "package.json")},
		StartTimeout:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("piext.New: %v", err)
	}
	defer mgr.Close()

	if err := mgr.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	status := mgr.Status()
	if len(status.Warnings) != 0 {
		t.Fatalf("expected zero discovery warnings, got: %+v", status.Warnings)
	}
	found := false
	for _, ext := range status.Extensions {
		if strings.HasSuffix(ext.Path, filepath.Join("extensions", "pi-tps", "index.ts")) && ext.Status == piext.StatusLoaded {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected nested extensions/pi-tps/index.ts to load, got: %+v", status.Extensions)
	}
}

func TestTier3IncompatibleExtensionCleanDiagnostic(t *testing.T) {
	requireRuntime(t)
	ws := t.TempDir()
	home := t.TempDir()
	extDir := filepath.Join(home, ".pi", "agent", "extensions", "tier3-subagents")
	testutil.WriteFile(t, filepath.Join(extDir, "index.mjs"), `
import { ScrollView, Key, UnshimmedTUIWidget } from "@earendil-works/pi-tui";
export default function(pi) {
  void ScrollView; void Key; void UnshimmedTUIWidget;
}
`)

	mgr, err := piext.New(piext.Config{
		WorkspaceRoot:  ws,
		HomeDir:        home,
		ExtensionPaths: []string{filepath.Join(extDir, "index.mjs")},
		StartTimeout:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("piext.New: %v", err)
	}
	defer mgr.Close()

	if err := mgr.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	status := mgr.Status()
	found := false
	for _, ext := range status.Extensions {
		if strings.Contains(ext.Path, "tier3-subagents") {
			found = true
			if ext.Status != piext.StatusIncompatible {
				t.Fatalf("expected status=%q, got %q (error=%q)", piext.StatusIncompatible, ext.Status, ext.Error)
			}
			if !strings.Contains(ext.Error, "Tier-3") || !strings.Contains(ext.Error, "UnshimmedTUIWidget") {
				t.Fatalf("expected structured Tier-3 diagnostic mentioning UnshimmedTUIWidget, got %q", ext.Error)
			}
		}
	}
	if !found {
		t.Fatalf("expected tier3-subagents in status, got: %+v", status.Extensions)
	}
}
