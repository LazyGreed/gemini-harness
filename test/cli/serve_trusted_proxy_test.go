package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
	"github.com/LazyGreed/gemini-harness/internal/config"
)

func writeServeConfig(t *testing.T, dir, content string) string {
	t.Helper()
	harnessDir := filepath.Join(dir, ".harness")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(harnessDir, "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestServeTrustedProxyValidationAndHelp(t *testing.T) {
	tokenEnv := config.EnvPrefix + "TRUSTED_PROXY_TOKEN"
	valid32 := "abcdefghijklmnopqrstuvwxyz012345"
	short31 := valid32[:31]

	t.Run("help mentions token env var and loopback requirement", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"serve", "--help"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("serve --help returned (%d, %v), stderr=%q", code, err, stderr.String())
		}
		helpText := stdout.String() + stderr.String()
		for _, want := range []string{"--unix-socket", tokenEnv, "loopback"} {
			if !strings.Contains(helpText, want) {
				t.Fatalf("serve --help missing %q:\n%s", want, helpText)
			}
		}
	})

	t.Run("neither unix-socket nor token returns exit 2 naming both", func(t *testing.T) {
		t.Setenv(tokenEnv, "")
		ws := t.TempDir()
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "serve", "--trusted-proxy"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 2 || err == nil {
			t.Fatalf("got (%d, %v), want (2, error)", code, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "--unix-socket") || !strings.Contains(msg, tokenEnv) {
			t.Fatalf("error %q must name both --unix-socket and %s", msg, tokenEnv)
		}
	})

	t.Run("whitespace-only unix-socket with unset token returns exit 2", func(t *testing.T) {
		t.Setenv(tokenEnv, "")
		ws := t.TempDir()
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "serve", "--trusted-proxy", "--unix-socket", "   "}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 2 || err == nil {
			t.Fatalf("got (%d, %v), want (2, error)", code, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "--unix-socket") || !strings.Contains(msg, tokenEnv) {
			t.Fatalf("error %q must name both --unix-socket and %s", msg, tokenEnv)
		}
	})

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "without unix-socket", args: []string{"serve", "--trusted-proxy"}},
		{name: "with unix-socket", args: []string{"serve", "--trusted-proxy", "--unix-socket", "/tmp/mcp.sock"}},
	} {
		t.Run("whitespace-only token rejected "+tc.name, func(t *testing.T) {
			t.Setenv(tokenEnv, "   \t ")
			ws := t.TempDir()
			args := append([]string{"--workspace-root", ws}, tc.args...)
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), args, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code == 0 || err == nil {
				t.Fatalf("expected error for whitespace-only token, got (%d, %v)", code, err)
			}
			if !strings.Contains(err.Error(), tokenEnv) {
				t.Fatalf("error %q must mention %s", err.Error(), tokenEnv)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		token string
		args  []string
		cfg   string
	}{
		{name: "default loopback host", token: valid32, args: []string{"--log-level", "bogus"}},
		{name: "explicit 127.0.0.1 with padded token", token: "  " + valid32 + "  ", args: []string{"--host", "127.0.0.1", "--log-level", "bogus"}},
		{name: "explicit ipv6 loopback", token: valid32, args: []string{"--host", "::1", "--log-level", "bogus"}},
		{name: "explicit localhost", token: valid32, args: []string{"--host", "localhost", "--log-level", "bogus"}},
		{name: "unix-socket-only", token: "", args: []string{"--unix-socket", "/tmp/mcp.sock", "--log-level", "bogus"}},
		{name: "unix-socket plus token overrides non-loopback config host", token: valid32, args: []string{"--unix-socket", "/tmp/mcp.sock", "--log-level", "bogus"}, cfg: "host = \"0.0.0.0\"\ntrust_cloudflare = false\n"},
	} {
		t.Run("advances past check: "+tc.name, func(t *testing.T) {
			t.Setenv(tokenEnv, tc.token)
			ws := t.TempDir()
			if tc.cfg != "" {
				writeServeConfig(t, ws, tc.cfg)
			}
			args := append([]string{"--workspace-root", ws, "serve", "--trusted-proxy"}, tc.args...)
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), args, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code != 2 || err == nil || !strings.Contains(err.Error(), "unsupported --log-level") {
				t.Fatalf("expected to advance to unsupported --log-level (2), got (%d, %v)", code, err)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "31 bytes", token: short31},
		{name: "dot", token: valid32[:15] + "." + valid32[16:]},
		{name: "comma", token: valid32[:15] + "," + valid32[16:]},
	} {
		t.Run("invalid token rejected: "+tc.name, func(t *testing.T) {
			t.Setenv(tokenEnv, tc.token)
			ws := t.TempDir()
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "serve", "--trusted-proxy"}, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code == 0 || err == nil {
				t.Fatalf("expected error for invalid token %q, got (%d, %v)", tc.token, code, err)
			}
			if !strings.Contains(err.Error(), tokenEnv) {
				t.Fatalf("error %q must mention %s", err.Error(), tokenEnv)
			}
		})
	}

	for _, tc := range []struct {
		name string
		cfg  string
		args []string
	}{
		{name: "flag 0.0.0.0 trust_cloudflare false", cfg: "trust_cloudflare = false\n", args: []string{"--host", "0.0.0.0"}},
		{name: "flag 0.0.0.0 trust_cloudflare true", cfg: "trust_cloudflare = true\n", args: []string{"--host", "0.0.0.0"}},
		{name: "flag LAN IP", cfg: "trust_cloudflare = false\n", args: []string{"--host", "192.168.1.20"}},
		{name: "config file 0.0.0.0 trust_cloudflare false", cfg: "host = \"0.0.0.0\"\ntrust_cloudflare = false\n"},
	} {
		t.Run("token-only non-loopback rejected: "+tc.name, func(t *testing.T) {
			t.Setenv(tokenEnv, valid32)
			ws := t.TempDir()
			writeServeConfig(t, ws, tc.cfg)
			args := append([]string{"--workspace-root", ws, "serve", "--trusted-proxy"}, tc.args...)
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), args, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code != 2 || err == nil {
				t.Fatalf("got (%d, %v), want (2, error)", code, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "--trusted-proxy") || !strings.Contains(msg, "loopback") {
				t.Fatalf("error %q must mention --trusted-proxy and loopback", msg)
			}
		})
	}

	t.Run("config file 0.0.0.0 trust_cloudflare true rejected by config validation", func(t *testing.T) {
		t.Setenv(tokenEnv, valid32)
		ws := t.TempDir()
		writeServeConfig(t, ws, "host = \"0.0.0.0\"\ntrust_cloudflare = true\n")
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "serve", "--trusted-proxy"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 1 || err == nil || !strings.Contains(err.Error(), "trust_cloudflare") || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("got (%d, %v), want (1, trust_cloudflare loopback error)", code, err)
		}
	})
}

func TestRunHubRejectsInvalidTrustedProxyToken(t *testing.T) {
	tokenEnv := config.EnvPrefix + "TRUSTED_PROXY_TOKEN"
	valid32 := "abcdefghijklmnopqrstuvwxyz012345"
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	content := `listen = "127.0.0.1:0"
public_url = "https://hub.example.com"
socket_dir = ` + `"` + filepath.Join(dir, "socks") + `"` + `
state_path = ` + `"` + filepath.Join(dir, "state.json") + `"` + `
allow_users = ["alice"]
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "whitespace-only", raw: "   \t\n "},
		{name: "31 bytes", raw: valid32[:31]},
		{name: "dot", raw: valid32[:15] + "." + valid32[16:]},
		{name: "comma", raw: valid32[:15] + "," + valid32[16:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tokenEnv, tc.raw)
			var stdout, stderr bytes.Buffer
			code, err := cli.Run(context.Background(), []string{"hub", "--config", cfgPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
			if code == 0 || err == nil {
				t.Fatalf("expected error for invalid %s (%q), got (%d, %v)", tokenEnv, tc.raw, code, err)
			}
			if !strings.Contains(err.Error(), tokenEnv) {
				t.Fatalf("error %q must mention %s", err.Error(), tokenEnv)
			}
		})
	}
}
