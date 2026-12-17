package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
	"github.com/LazyGreed/gemini-harness/internal/clientcfg"
)

func TestClientReadOnlyCommandsCreateZeroHarnessFiles(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	t.Setenv("HOME", home)

	cases := [][]string{
		{"--workspace-root", ws, "client", "list"},
		{"--workspace-root", ws, "client", "list", "--json"},
		{"--workspace-root", ws, "client", "print", "antigravity"},
		{"--workspace-root", ws, "client", "print", "codex", "--transport", "http", "--json"},
		{"--workspace-root", ws, "client", "print", "claude-web"},
		{"--workspace-root", ws, "client", "print", "--transport", "http", "--scope", "project", "claude-code"},
		{"--workspace-root", ws, "client", "check", "claude-code", "--scope", "project", "--json"},
		{"--workspace-root", ws, "client", "setup", "claude-code", "--scope", "project", "--dry-run"},
	}

	for _, args := range cases {
		t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), args, cli.DefaultBuildInfo(), &stdout, &stderr)
			if err != nil {
				t.Fatalf("Run(%v) error: %v (stderr=%q)", args, err, stderr.String())
			}
			if code != 0 {
				t.Fatalf("Run(%v) code = %d, want 0 (stdout=%q, stderr=%q)", args, code, stdout.String(), stderr.String())
			}
			if _, statErr := os.Stat(filepath.Join(ws, ".harness")); !os.IsNotExist(statErr) {
				t.Fatalf("RFC-0001 violation: %v created .harness in workspace", args)
			}
			entries, err := os.ReadDir(ws)
			if err != nil {
				t.Fatalf("ReadDir(ws): %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("read-only/dry-run command %v created files in workspace: %v", args, entries)
			}
		})
	}
}

func TestClientSetupAndCheckEndToEnd(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	t.Setenv("HOME", home)

	// Setup Pi project config via CLI.
	var stdout, stderr bytes.Buffer
	code, err := cli.Run(context.Background(), []string{
		"--workspace-root", ws,
		"client", "setup", "pi", "--scope", "project", "--transport", "stdio", "--json",
	}, cli.DefaultBuildInfo(), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("client setup pi = (%d, %v), stderr=%q", code, err, stderr.String())
	}
	var applyRes clientcfg.ApplyResult
	if err := json.Unmarshal(stdout.Bytes(), &applyRes); err != nil {
		t.Fatalf("unmarshal apply result: %v\n%s", err, stdout.String())
	}
	if !applyRes.Created || !applyRes.Changed {
		t.Fatalf("expected Created=true, Changed=true, got %+v", applyRes)
	}
	if applyRes.ConfigPath != filepath.Join(ws, ".pi", "mcp.json") {
		t.Fatalf("unexpected config path: %s", applyRes.ConfigPath)
	}

	// Verify zero .harness/ created even by setup.
	if _, statErr := os.Stat(filepath.Join(ws, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("client setup must not create .harness/")
	}

	// Check Pi project config via CLI.
	stdout.Reset()
	stderr.Reset()
	code, err = cli.Run(context.Background(), []string{
		"--workspace-root", ws,
		"client", "check", "pi", "--scope", "project", "--json",
	}, cli.DefaultBuildInfo(), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("client check pi = (%d, %v), stdout=%q, stderr=%q", code, err, stdout.String(), stderr.String())
	}
	var checkRes clientcfg.CheckResult
	if err := json.Unmarshal(stdout.Bytes(), &checkRes); err != nil {
		t.Fatalf("unmarshal check result: %v\n%s", err, stdout.String())
	}
	if !checkRes.OK {
		t.Fatalf("expected checkRes.OK=true, got %+v", checkRes)
	}
}

func TestClientCommandValidationErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"missing subcommand", []string{"client"}, 2},
		{"unknown subcommand", []string{"client", "bogus"}, 2},
		{"missing target on print", []string{"client", "print"}, 2},
		{"invalid target", []string{"client", "print", "unknown-client"}, 2},
		{"invalid transport", []string{"client", "print", "claude-code", "--transport", "grpc"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code, _ := cli.Run(context.Background(), tc.args, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code != tc.want {
				t.Fatalf("Run(%v) code = %d, want %d (stderr=%q)", tc.args, code, tc.want, stderr.String())
			}
		})
	}
}
