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
