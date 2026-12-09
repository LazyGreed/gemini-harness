package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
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
