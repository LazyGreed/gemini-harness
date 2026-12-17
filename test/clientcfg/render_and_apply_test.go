package clientcfg_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/clientcfg"
)

func TestRenderAllTargets(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	ws := filepath.Join(t.TempDir(), "workspace")

	targets := clientcfg.ListTargets()
	if len(targets) != 11 {
		t.Fatalf("ListTargets() count = %d, want 11", len(targets))
	}

	for _, info := range targets {
		for _, transport := range info.Transports {
			for _, scope := range info.Scopes {
				t.Run(string(info.Target)+"/"+string(transport)+"/"+string(scope), func(t *testing.T) {
					res, err := clientcfg.Render(clientcfg.RenderOptions{
						Target:        info.Target,
						Transport:     transport,
						Scope:         scope,
						HomeDir:       home,
						WorkspaceRoot: ws,
						GOOS:          "linux",
					})
					if err != nil {
						t.Fatalf("Render failed: %v", err)
					}
					if res.Snippet == "" {
						t.Fatalf("expected non-empty snippet")
					}
					switch info.Format {
					case clientcfg.FormatJSON:
						var parsed map[string]any
						if err := json.Unmarshal([]byte(res.Snippet), &parsed); err != nil {
							t.Fatalf("invalid JSON snippet: %v\n%s", err, res.Snippet)
						}
					case clientcfg.FormatTOML:
						var parsed map[string]any
						if _, err := toml.Decode(res.Snippet, &parsed); err != nil {
							t.Fatalf("invalid TOML snippet: %v\n%s", err, res.Snippet)
						}
					}
				})
			}
		}
	}

	// Verify target-specific formats and hints.
	t.Run("antigravity http uses serverUrl and agy hint", func(t *testing.T) {
		res, err := clientcfg.Render(clientcfg.RenderOptions{
			Target:        clientcfg.TargetAntigravity,
			Transport:     clientcfg.TransportHTTP,
			Scope:         clientcfg.ScopeUser,
			EndpointURL:   "http://127.0.0.1:8765/mcp",
			HomeDir:       home,
			WorkspaceRoot: ws,
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		if !strings.Contains(res.Snippet, `"serverUrl": "http://127.0.0.1:8765/mcp"`) {
			t.Fatalf("expected serverUrl in snippet:\n%s", res.Snippet)
		}
		if !strings.HasPrefix(res.CLICommand, "agy mcp add ") {
			t.Fatalf("expected agy mcp add hint, got %q", res.CLICommand)
		}
		if !strings.HasSuffix(res.ConfigPath, filepath.Join(".gemini", "config", "mcp_config.json")) {
			t.Fatalf("unexpected antigravity user path: %s", res.ConfigPath)
		}
	})

	t.Run("claude-code http uses type http and claude mcp add hint", func(t *testing.T) {
		res, err := clientcfg.Render(clientcfg.RenderOptions{
			Target:        clientcfg.TargetClaudeCode,
			Transport:     clientcfg.TransportHTTP,
			Scope:         clientcfg.ScopeProject,
			HomeDir:       home,
			WorkspaceRoot: ws,
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		if !strings.Contains(res.Snippet, `"type": "http"`) {
			t.Fatalf("expected type http in snippet:\n%s", res.Snippet)
		}
		if !strings.HasPrefix(res.CLICommand, "claude mcp add ") {
			t.Fatalf("expected claude mcp add hint, got %q", res.CLICommand)
		}
		if res.ConfigPath != filepath.Join(ws, ".mcp.json") {
			t.Fatalf("unexpected claude-code project path: %s", res.ConfigPath)
		}
	})

	t.Run("codex http uses bearer_token_env_var and codex mcp add hint", func(t *testing.T) {
		res, err := clientcfg.Render(clientcfg.RenderOptions{
			Target:        clientcfg.TargetCodex,
			Transport:     clientcfg.TransportHTTP,
			Scope:         clientcfg.ScopeUser,
			HomeDir:       home,
			WorkspaceRoot: ws,
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		if !strings.Contains(res.Snippet, `bearer_token_env_var = "GEMINI_HARNESS_BEARER_TOKEN"`) {
			t.Fatalf("expected bearer_token_env_var in codex TOML:\n%s", res.Snippet)
		}
		if !strings.HasPrefix(res.CLICommand, "codex mcp add ") {
			t.Fatalf("expected codex mcp add hint, got %q", res.CLICommand)
		}
	})

	t.Run("pi includes exact directTools 6-tool list", func(t *testing.T) {
		res, err := clientcfg.Render(clientcfg.RenderOptions{
			Target:        clientcfg.TargetPi,
			Transport:     clientcfg.TransportStdio,
			Scope:         clientcfg.ScopeProject,
			HomeDir:       home,
			WorkspaceRoot: ws,
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		var doc struct {
			MCPServers map[string]struct {
				Command     string   `json:"command"`
				Args        []string `json:"args"`
				DirectTools []string `json:"directTools"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(res.Snippet), &doc); err != nil {
			t.Fatalf("unmarshal pi snippet: %v", err)
		}
		entry := doc.MCPServers["gemini-harness"]
		wantTools := []string{"describe", "inspect", "act", "batch_read", "batch", "code_run"}
		if !reflect.DeepEqual(entry.DirectTools, wantTools) {
			t.Fatalf("pi directTools = %v, want %v", entry.DirectTools, wantTools)
		}
		if res.ConfigPath != filepath.Join(ws, ".pi", "mcp.json") {
			t.Fatalf("unexpected pi project path: %s", res.ConfigPath)
		}
	})

	t.Run("claude-web includes Cloudflare Bot Fight Mode note", func(t *testing.T) {
		res, err := clientcfg.Render(clientcfg.RenderOptions{
			Target:      clientcfg.TargetClaudeWeb,
			EndpointURL: "https://mcp.example.com/mcp",
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		joined := strings.Join(res.Notes, "\n")
		if !strings.Contains(joined, "Cloudflare Bot Fight Mode") {
			t.Fatalf("expected Cloudflare Bot Fight Mode caveat in notes: %v", res.Notes)
		}
		if res.SupportsApply {
			t.Fatalf("claude-web should not report SupportsApply=true")
		}
	})

	t.Run("claude-desktop resolves OS-specific paths", func(t *testing.T) {
		mac, err := clientcfg.Render(clientcfg.RenderOptions{
			Target:  clientcfg.TargetClaudeDesktop,
			HomeDir: home,
			GOOS:    "darwin",
		})
		if err != nil {
			t.Fatalf("Render darwin: %v", err)
		}
		if !strings.Contains(mac.ConfigPath, filepath.Join("Library", "Application Support", "Claude", "claude_desktop_config.json")) {
			t.Fatalf("unexpected darwin path: %s", mac.ConfigPath)
		}
	})
}

func TestApplyJSONPreservesExistingEntriesAndSupportsDryRun(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	cfgPath := filepath.Join(ws, ".mcp.json")

	initial := `{
  "theme": "dark",
  "mcpServers": {
    "other-server": {
      "command": "other",
      "args": ["serve"]
    }
  }
}
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o644); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	// DryRun must not modify disk.
	dryRes, err := clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: clientcfg.RenderOptions{
			Target:        clientcfg.TargetClaudeCode,
			Transport:     clientcfg.TransportStdio,
			Scope:         clientcfg.ScopeProject,
			HomeDir:       home,
			WorkspaceRoot: ws,
		},
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("Apply(DryRun): %v", err)
	}
	if !dryRes.DryRun || !dryRes.Changed || dryRes.Created {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	onDiskAfterDry, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read after dry-run: %v", err)
	}
	if string(onDiskAfterDry) != initial {
		t.Fatalf("dry-run modified file on disk")
	}

	// Real Apply merges atomically and preserves sibling keys.
	res, err := clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: clientcfg.RenderOptions{
			Target:        clientcfg.TargetClaudeCode,
			Transport:     clientcfg.TransportStdio,
			Scope:         clientcfg.ScopeProject,
			HomeDir:       home,
			WorkspaceRoot: ws,
		},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed || res.Created {
		t.Fatalf("unexpected apply result: %+v", res)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read merged config: %v", err)
	}
	var merged map[string]any
	if err := json.Unmarshal(raw, &merged); err != nil {
		t.Fatalf("unmarshal merged config: %v", err)
	}
	if merged["theme"] != "dark" {
		t.Fatalf("lost top-level key 'theme': %+v", merged)
	}
	servers := merged["mcpServers"].(map[string]any)
	if _, ok := servers["other-server"]; !ok {
		t.Fatalf("lost sibling server 'other-server': %+v", servers)
	}
	if _, ok := servers["gemini-harness"]; !ok {
		t.Fatalf("missing 'gemini-harness' server: %+v", servers)
	}

	// Second Apply is idempotent.
	second, err := clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: clientcfg.RenderOptions{
			Target:        clientcfg.TargetClaudeCode,
			Transport:     clientcfg.TransportStdio,
			Scope:         clientcfg.ScopeProject,
			HomeDir:       home,
			WorkspaceRoot: ws,
		},
	})
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if second.Changed {
		t.Fatalf("expected second apply to report Changed=false")
	}
}

func TestApplyTOMLCodexPreservesExistingSections(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(codexDir, "config.toml")
	initial := "model = \"o3\"\n\n[mcp_servers.existing]\ncommand = \"demo\"\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: clientcfg.RenderOptions{
			Target:      clientcfg.TargetCodex,
			Transport:   clientcfg.TransportHTTP,
			Scope:       clientcfg.ScopeUser,
			EndpointURL: "http://127.0.0.1:8765/mcp",
			HomeDir:     home,
		},
	})
	if err != nil {
		t.Fatalf("Apply codex: %v", err)
	}
	if !res.Changed || res.Created {
		t.Fatalf("unexpected codex apply result: %+v", res)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if _, err := toml.Decode(string(raw), &parsed); err != nil {
		t.Fatalf("decode merged TOML: %v\n%s", err, string(raw))
	}
	if parsed["model"] != "o3" {
		t.Fatalf("lost existing top-level TOML key: %+v", parsed)
	}
	servers := parsed["mcp_servers"].(map[string]any)
	if _, ok := servers["existing"]; !ok {
		t.Fatalf("lost existing mcp_servers.existing: %+v", servers)
	}
	gh := servers["gemini-harness"].(map[string]any)
	if gh["bearer_token_env_var"] != "GEMINI_HARNESS_BEARER_TOKEN" {
		t.Fatalf("unexpected codex bearer_token_env_var: %+v", gh)
	}
}

func TestProjectScopeRejectsRawBearerTokens(t *testing.T) {
	ws := t.TempDir()
	_, err := clientcfg.Render(clientcfg.RenderOptions{
		Target:        clientcfg.TargetClaudeCode,
		Transport:     clientcfg.TransportHTTP,
		Scope:         clientcfg.ScopeProject,
		BearerToken:   "super-secret-raw-token",
		WorkspaceRoot: ws,
	})
	if !errors.Is(err, clientcfg.ErrProjectSecretForbidden) {
		t.Fatalf("Render project with raw token: got %v, want ErrProjectSecretForbidden", err)
	}

	_, err = clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: clientcfg.RenderOptions{
			Target:        clientcfg.TargetAntigravity,
			Transport:     clientcfg.TransportHTTP,
			Scope:         clientcfg.ScopeProject,
			BearerToken:   "super-secret-raw-token",
			WorkspaceRoot: ws,
		},
	})
	if !errors.Is(err, clientcfg.ErrProjectSecretForbidden) {
		t.Fatalf("Apply project with raw token: got %v, want ErrProjectSecretForbidden", err)
	}
}

func TestApplyUnsupportedForRemoteConnectors(t *testing.T) {
	for _, target := range []clientcfg.ClientTarget{clientcfg.TargetClaudeWeb, clientcfg.TargetChatGPT} {
		_, err := clientcfg.Apply(clientcfg.ApplyOptions{
			RenderOptions: clientcfg.RenderOptions{Target: target},
		})
		if !errors.Is(err, clientcfg.ErrApplyUnsupported) {
			t.Fatalf("Apply(%s): got %v, want ErrApplyUnsupported", target, err)
		}
	}
}

func TestCheckLocalConfigAndEndpointReachability(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"http://127.0.0.1/mcp"}`))
		case "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ws := t.TempDir()
	// Apply a clean project config first.
	if _, err := clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: clientcfg.RenderOptions{
			Target:        clientcfg.TargetPi,
			Transport:     clientcfg.TransportHTTP,
			Scope:         clientcfg.ScopeProject,
			EndpointURL:   srv.URL + "/mcp",
			WorkspaceRoot: ws,
		},
	}); err != nil {
		t.Fatalf("Apply pi: %v", err)
	}

	res, err := clientcfg.Check(context.Background(), clientcfg.CheckOptions{
		Target:        clientcfg.TargetPi,
		Scope:         clientcfg.ScopeProject,
		EndpointURL:   srv.URL + "/mcp",
		WorkspaceRoot: ws,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected Check OK=true, got %+v", res)
	}

	// Now inject a raw Bearer secret into the project config and verify secret_hygiene fails.
	leaky := `{"mcpServers":{"gemini-harness":{"url":"http://127.0.0.1:8765/mcp","headers":{"Authorization":"Bearer raw-leaked-secret"}}}}`
	if err := os.WriteFile(filepath.Join(ws, ".pi", "mcp.json"), []byte(leaky), 0o644); err != nil {
		t.Fatal(err)
	}
	leakyRes, err := clientcfg.Check(context.Background(), clientcfg.CheckOptions{
		Target:        clientcfg.TargetPi,
		Scope:         clientcfg.ScopeProject,
		WorkspaceRoot: ws,
	})
	if err != nil {
		t.Fatalf("Check leaky: %v", err)
	}
	if leakyRes.OK {
		t.Fatalf("expected Check OK=false for leaked project bearer token, got %+v", leakyRes)
	}

	// Corrupt JSON must fail config_syntax.
	if err := os.WriteFile(filepath.Join(ws, ".pi", "mcp.json"), []byte(`{bad json`), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptRes, err := clientcfg.Check(context.Background(), clientcfg.CheckOptions{
		Target:        clientcfg.TargetPi,
		Scope:         clientcfg.ScopeProject,
		WorkspaceRoot: ws,
	})
	if err != nil {
		t.Fatalf("Check corrupt: %v", err)
	}
	if corruptRes.OK {
		t.Fatalf("expected Check OK=false for corrupt JSON, got %+v", corruptRes)
	}
}

func TestApplyTOMLCodexPreservesCommentsAndSubtables(t *testing.T) {
	t.Run("adding new server preserves comments and multiline strings", func(t *testing.T) {
		home := t.TempDir()
		codexDir := filepath.Join(home, ".codex")
		if err := os.MkdirAll(codexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(codexDir, "config.toml")
		initial := `# Top-level user comment
model = "o3" # inline comment

note = """
[mcp_servers.gemini-harness]
not a real header
"""

# Existing server comment
[mcp_servers.existing]
command = "demo" # keep this too
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := clientcfg.Apply(clientcfg.ApplyOptions{
			RenderOptions: clientcfg.RenderOptions{
				Target:      clientcfg.TargetCodex,
				Transport:   clientcfg.TransportHTTP,
				Scope:       clientcfg.ScopeUser,
				EndpointURL: "http://127.0.0.1:8765/mcp",
				HomeDir:     home,
			},
		})
		if err != nil {
			t.Fatalf("Apply codex: %v", err)
		}
		if !res.Changed {
			t.Fatalf("expected Changed=true on first Apply")
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		content := string(raw)
		for _, want := range []string{
			"# Top-level user comment",
			`model = "o3" # inline comment`,
			"not a real header",
			"# Existing server comment",
			`command = "demo" # keep this too`,
			"[mcp_servers.gemini-harness]",
		} {
			if !strings.Contains(content, want) {
				t.Fatalf("merged TOML missing %q:\n%s", want, content)
			}
		}

		var parsed map[string]any
		if _, err := toml.Decode(content, &parsed); err != nil {
			t.Fatalf("decode merged TOML: %v\n%s", err, content)
		}
		servers := parsed["mcp_servers"].(map[string]any)
		gh := servers["gemini-harness"].(map[string]any)
		if gh["url"] != "http://127.0.0.1:8765/mcp" {
			t.Fatalf("unexpected gemini-harness url: %+v", gh)
		}

		// Second Apply must be idempotent.
		second, err := clientcfg.Apply(clientcfg.ApplyOptions{
			RenderOptions: clientcfg.RenderOptions{
				Target:      clientcfg.TargetCodex,
				Transport:   clientcfg.TransportHTTP,
				Scope:       clientcfg.ScopeUser,
				EndpointURL: "http://127.0.0.1:8765/mcp",
				HomeDir:     home,
			},
		})
		if err != nil {
			t.Fatalf("second Apply codex: %v", err)
		}
		if second.Changed {
			t.Fatalf("expected second Apply Changed=false")
		}
	})

	t.Run("updating existing server removes stale subtables and preserves surrounding comments", func(t *testing.T) {
		home := t.TempDir()
		codexDir := filepath.Join(home, ".codex")
		if err := os.MkdirAll(codexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(codexDir, "config.toml")
		initial := `# Global header comment
model = "o3"

# Harness section comment
[mcp_servers.gemini-harness]
command = "old-harness"
args = ["old"]

[mcp_servers.gemini-harness.env]
STALE_KEY = "stale"

# Sibling server comment
[mcp_servers.existing]
command = "demo"
# Trailing file comment
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := clientcfg.Apply(clientcfg.ApplyOptions{
			RenderOptions: clientcfg.RenderOptions{
				Target:      clientcfg.TargetCodex,
				Transport:   clientcfg.TransportHTTP,
				Scope:       clientcfg.ScopeUser,
				EndpointURL: "https://mcp.example.com/mcp",
				HomeDir:     home,
			},
		})
		if err != nil {
			t.Fatalf("Apply update codex: %v", err)
		}
		if !res.Changed {
			t.Fatalf("expected Changed=true when updating section")
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		content := string(raw)
		for _, want := range []string{
			"# Global header comment",
			"# Harness section comment",
			"# Sibling server comment",
			"# Trailing file comment",
			"[mcp_servers.existing]",
		} {
			if !strings.Contains(content, want) {
				t.Fatalf("updated TOML lost %q:\n%s", want, content)
			}
		}
		for _, unwanted := range []string{"old-harness", "STALE_KEY", "[mcp_servers.gemini-harness.env]"} {
			if strings.Contains(content, unwanted) {
				t.Fatalf("updated TOML retained stale content %q:\n%s", unwanted, content)
			}
		}

		var parsed map[string]any
		if _, err := toml.Decode(content, &parsed); err != nil {
			t.Fatalf("decode updated TOML: %v\n%s", err, content)
		}
		servers := parsed["mcp_servers"].(map[string]any)
		gh := servers["gemini-harness"].(map[string]any)
		if gh["url"] != "https://mcp.example.com/mcp" {
			t.Fatalf("unexpected updated url: %+v", gh)
		}
		if _, hasEnv := gh["env"]; hasEnv {
			t.Fatalf("expected stale env sub-table removed: %+v", gh)
		}

		// Second Apply must be idempotent.
		second, err := clientcfg.Apply(clientcfg.ApplyOptions{
			RenderOptions: clientcfg.RenderOptions{
				Target:      clientcfg.TargetCodex,
				Transport:   clientcfg.TransportHTTP,
				Scope:       clientcfg.ScopeUser,
				EndpointURL: "https://mcp.example.com/mcp",
				HomeDir:     home,
			},
		})
		if err != nil {
			t.Fatalf("second Apply update: %v", err)
		}
		if second.Changed {
			t.Fatalf("expected second Apply Changed=false")
		}
	})

	t.Run("quoted server name updates in place while preserving comments", func(t *testing.T) {
		home := t.TempDir()
		codexDir := filepath.Join(home, ".codex")
		if err := os.MkdirAll(codexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(codexDir, "config.toml")
		initial := `# Keep me
[mcp_servers."my.harness"]
command = "old"
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := clientcfg.Apply(clientcfg.ApplyOptions{
			RenderOptions: clientcfg.RenderOptions{
				Target:     clientcfg.TargetCodex,
				Transport:  clientcfg.TransportStdio,
				Scope:      clientcfg.ScopeUser,
				ServerName: "my.harness",
				BinaryPath: "/usr/local/bin/gemini-harness",
				HomeDir:    home,
			},
		}); err != nil {
			t.Fatalf("Apply quoted server name: %v", err)
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		content := string(raw)
		if !strings.Contains(content, "# Keep me") {
			t.Fatalf("lost comment:\n%s", content)
		}
		var parsed map[string]any
		if _, err := toml.Decode(content, &parsed); err != nil {
			t.Fatalf("decode quoted server TOML: %v\n%s", err, content)
		}
		servers := parsed["mcp_servers"].(map[string]any)
		entry := servers["my.harness"].(map[string]any)
		if entry["command"] != "/usr/local/bin/gemini-harness" {
			t.Fatalf("unexpected command: %+v", entry)
		}
	})
}

func TestCheckEndpointReachabilityBlocksUnsafeRedirects(t *testing.T) {
	blockedTargets := []struct {
		name   string
		target string
	}{
		{name: "cloud metadata IP", target: "http://169.254.169.254/latest/meta-data/"},
		{name: "cloud metadata hostname", target: "http://metadata.google.internal/computeMetadata/v1/"},
		{name: "blocked harness loopback port", target: "http://127.0.0.1:8765/mcp"},
		{name: "disallowed file scheme", target: "file:///etc/passwd"},
	}

	for _, tc := range blockedTargets {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, tc.target, http.StatusFound)
			}))
			defer srv.Close()

			res, err := clientcfg.Check(context.Background(), clientcfg.CheckOptions{
				Target:      clientcfg.TargetClaudeWeb,
				EndpointURL: srv.URL + "/mcp",
				HTTPClient:  srv.Client(),
			})
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if res.OK {
				t.Fatalf("expected Check OK=false for redirect to %q, got %+v", tc.target, res)
			}
			var foundBlocked bool
			for _, item := range res.Checks {
				if item.Name == "mcp_endpoint" && item.Status == "fail" && strings.Contains(item.Detail, "redirect target blocked") {
					foundBlocked = true
				}
			}
			if !foundBlocked {
				t.Fatalf("expected mcp_endpoint check to fail with redirect target blocked, got: %+v", res.Checks)
			}
		})
	}

	t.Run("safe redirect on allowed loopback port succeeds", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"resource":"http://127.0.0.1/mcp"}`))
			case "/old-mcp":
				http.Redirect(w, r, "/mcp", http.StatusFound)
			case "/mcp":
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		res, err := clientcfg.Check(context.Background(), clientcfg.CheckOptions{
			Target:      clientcfg.TargetClaudeWeb,
			EndpointURL: srv.URL + "/old-mcp",
			HTTPClient:  srv.Client(),
		})
		if err != nil {
			t.Fatalf("Check safe redirect: %v", err)
		}
		if !res.OK {
			t.Fatalf("expected Check OK=true for safe redirect, got %+v", res)
		}
	})
}
