package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestRunDispatchesOpsCommandWithFlags(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"install", []string{"install", "--package", "/tmp/package", "--sha256", "bad"}, "--sha256 must be"},
		{"start", []string{"start", "--local-only", "--tunnel"}, "mutually exclusive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), test.args, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code != 2 {
				t.Fatalf("Run(%q) = %d, want 2 (stderr %q, error %v)", test.args, code, stderr.String(), err)
			}
			observed := stderr.String()
			if err != nil {
				observed += err.Error()
			}
			if strings.Contains(observed, "flag provided but not defined") {
				t.Fatalf("command flags were parsed by the global set: %s", observed)
			}
			if !strings.Contains(observed, test.want) {
				t.Fatalf("command did not reach ops validation: want %q in %q", test.want, observed)
			}
		})
	}
}

func TestVersionOutputAndBuildCommit(t *testing.T) {
	baseInfo := cli.BuildInfo{Version: "v0.2.12"}
	for _, args := range [][]string{{"--version"}, {"version"}} {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), args, baseInfo, &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("Run(%q) = (%d, %v), want (0, nil)", args, code, err)
		}
		if got := stdout.String(); got != "gemini-harness v0.2.12\n" {
			t.Fatalf("Run(%q) stdout = %q, want %q", args, got, "gemini-harness v0.2.12\n")
		}
	}

	commitInfo := cli.BuildInfo{Version: "v0.2.12", Commit: "deadbeef"}
	for _, args := range [][]string{{"--version"}, {"version"}} {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), args, commitInfo, &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("Run(%q) with commit = (%d, %v), want (0, nil)", args, code, err)
		}
		if got := stdout.String(); got != "gemini-harness v0.2.12 (deadbeef)\n" {
			t.Fatalf("Run(%q) with commit stdout = %q, want %q", args, got, "gemini-harness v0.2.12 (deadbeef)\n")
		}
	}
}

func TestDoctorPiCLIFlag(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		if _, bunErr := exec.LookPath("bun"); bunErr != nil {
			t.Skip("neither node nor bun is installed")
		}
	}

	t.Run("clean workspace exits 0 with structured JSON", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ws := t.TempDir()
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "doctor", "--pi"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if err != nil {
			t.Fatalf("Run(doctor --pi) error: %v (stderr: %s)", err, stderr.String())
		}
		if code != 0 {
			t.Fatalf("Run(doctor --pi) code = %d, want 0 (stdout: %s, stderr: %s)", code, stdout.String(), stderr.String())
		}
		var report harness.PiDoctorReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal doctor --pi output: %v\nstdout:\n%s", err, stdout.String())
		}
		if !report.OK || !report.RuntimeDetails.Available {
			t.Fatalf("expected healthy doctor --pi report, got %+v", report)
		}
	})

	t.Run("incompatible tier3 package exits 1 with diagnostics", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ws := t.TempDir()
		pkgDir := filepath.Join(ws, ".pi", "packages", "bad-tui")
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"bad-tui","version":"1.0.0","pi":{"extensions":["index.js"]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "index.js"), []byte(`module.exports = { activate(pi) { pi.registerTuiComponent("x", () => {}); } };`), 0o644); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "doctor", "--pi"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if err != nil {
			t.Fatalf("Run(doctor --pi) error: %v", err)
		}
		if code != 1 {
			t.Fatalf("Run(doctor --pi) code = %d, want 1 (stdout: %s)", code, stdout.String())
		}
		var report harness.PiDoctorReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal doctor --pi output: %v", err)
		}
		if report.OK || report.TierSummary.Tier3Unsupported == 0 {
			t.Fatalf("expected Tier 3 failure in report, got %+v", report)
		}
	})
}
