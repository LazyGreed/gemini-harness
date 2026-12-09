package piext_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func findCheck(t *testing.T, report *piext.CompatReport, category, name string) piext.CapabilityCheck {
	t.Helper()
	for _, c := range report.Checks {
		if c.Category == category && c.Name == name {
			return c
		}
	}
	t.Fatalf("missing capability check category=%q name=%q in %+v", category, name, report.Checks)
	return piext.CapabilityCheck{}
}

func TestVerifyPackageCompatSupportedPackage(t *testing.T) {
	pkgDir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(pkgDir, "package.json"), `{
  "name": "universal-demo",
  "version": "1.2.3",
  "pi": {
    "extensions": ["src/index.ts"],
    "permissions": { "fs": true, "exec": true, "tool_override": true }
  }
}`)
	testutil.WriteFile(t, filepath.Join(pkgDir, "src", "index.ts"), `
import { registerTool, registerCommand, on, exec, events } from '@mariozechner/pi-coding-agent';
export default function activate(pi: any) {
  registerTool({ name: 'demo', async execute() { return exec('echo hi'); } });
  registerCommand('demo_cmd', async () => 'ok');
  on('tool_call', async (ev: any) => ev);
  on('session_start', async () => { pi.ui.notify('ready'); });
  events.emit('boot');
}
`)

	report, err := piext.VerifyPackageCompat(context.Background(), pkgDir)
	if err != nil {
		t.Fatalf("VerifyPackageCompat failed: %v", err)
	}
	if !report.Compatible {
		t.Fatalf("expected Compatible=true, got report: %+v", report)
	}
	if report.PackageName != "universal-demo" || report.Version != "1.2.3" {
		t.Fatalf("unexpected package metadata: name=%q version=%q", report.PackageName, report.Version)
	}
	if report.UnsupportedCount != 0 || report.DegradedCount != 0 {
		t.Fatalf("expected zero unsupported/degraded checks, got %+v", report)
	}
	if len(report.Entrypoints) != 1 {
		t.Fatalf("expected 1 entrypoint, got %v", report.Entrypoints)
	}

	for _, want := range [][2]string{
		{"manifest", "package.json"},
		{"entrypoint", "src/index.ts"},
		{"runtime", "typescript"},
		{"api", "@mariozechner/pi-coding-agent"},
		{"api", "ui.notify"},
		{"api", "events"},
		{"tool", "registerTool"},
		{"command", "registerCommand"},
		{"hook", "tool_call"},
		{"hook", "session_start"},
		{"rpc", "exec"},
		{"permission", "fs"},
		{"permission", "exec"},
		{"permission", "tool_override"},
	} {
		chk := findCheck(t, report, want[0], want[1])
		if chk.Status != piext.CapabilitySupported {
			t.Fatalf("check %v: got status %q, want supported", want, chk.Status)
		}
	}
}

func TestVerifyPackageCompatReportsUnsupportedAndDegradedExplicitly(t *testing.T) {
	pkgDir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(pkgDir, "package.json"), `{
  "name": "mixed-compat",
  "version": "0.1.0",
  "gypfile": true,
  "pi": {
    "extensions": ["index.js"],
    "permissions": { "fs": false, "exec": false, "network": true },
    "rpc": ["custom_unsupported_rpc"]
  }
}`)
	testutil.WriteFile(t, filepath.Join(pkgDir, "index.js"), `
module.exports = function(pi) {
  pi.registerTool({ name: 'ok_tool', async execute() { return pi.exec('ls'); } });
  pi.on('compaction', () => {});
  pi.on('custom_unbridged_event', () => {});
  pi.registerTuiComponent('panel', {});
  pi.ui.confirm('continue?');
};
`)

	report, err := piext.VerifyPackageCompat(context.Background(), pkgDir)
	if err != nil {
		t.Fatalf("VerifyPackageCompat failed: %v", err)
	}
	if report.Compatible {
		t.Fatalf("expected Compatible=false due to unsupported capabilities, got %+v", report)
	}
	if report.UnsupportedCount < 4 {
		t.Fatalf("expected at least 4 unsupported checks, got %d (%+v)", report.UnsupportedCount, report.Checks)
	}
	if report.DegradedCount < 3 {
		t.Fatalf("expected at least 3 degraded checks, got %d (%+v)", report.DegradedCount, report.Checks)
	}

	for _, want := range [][2]string{
		{"hook", "compaction"},
		{"api", "registerTuiComponent"},
		{"api", "ui.confirm"},
		{"rpc", "custom_unsupported_rpc"},
	} {
		chk := findCheck(t, report, want[0], want[1])
		if chk.Status != piext.CapabilityUnsupported {
			t.Fatalf("check %v: got status %q, want unsupported", want, chk.Status)
		}
	}

	for _, want := range [][2]string{
		{"hook", "custom_unbridged_event"},
		{"rpc", "exec"},
		{"permission", "network"},
		{"runtime", "native-addon"},
	} {
		chk := findCheck(t, report, want[0], want[1])
		if chk.Status != piext.CapabilityDegraded {
			t.Fatalf("check %v: got status %q, want degraded", want, chk.Status)
		}
	}
}

func TestVerifyPackageCompatRejectsEscapingEntrypointAndCanceledContext(t *testing.T) {
	pkgDir := t.TempDir()
	outside := t.TempDir()
	testutil.WriteFile(t, filepath.Join(outside, "evil.js"), "module.exports = () => {};")
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(pkgDir, "escape.js")); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, filepath.Join(pkgDir, "package.json"), `{
  "name": "escape-pkg",
  "pi": { "extensions": ["escape.js"] }
}`)

	report, err := piext.VerifyPackageCompat(context.Background(), pkgDir)
	if err != nil {
		t.Fatalf("VerifyPackageCompat returned error instead of report: %v", err)
	}
	if report.Compatible {
		t.Fatalf("expected Compatible=false for escaping symlink entrypoint")
	}
	chk := findCheck(t, report, "entrypoint", "escape.js")
	if chk.Status != piext.CapabilityUnsupported {
		t.Fatalf("expected unsupported status for escaping entrypoint, got %+v", chk)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := piext.VerifyPackageCompat(canceled, pkgDir); err == nil {
		t.Fatal("expected error for canceled context")
	}
}
