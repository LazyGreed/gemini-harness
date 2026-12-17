package clientcfg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BurntSushi/toml"
)

type resolvedOptions struct {
	info          TargetInfo
	transport     TransportKind
	scope         Scope
	serverName    string
	binaryPath    string
	endpointURL   string
	bearerToken   string
	bearerEnvVar  string
	homeDir       string
	workspaceRoot string
	goos          string
}

func resolveOptions(opts RenderOptions) (resolvedOptions, error) {
	info, ok := LookupTarget(opts.Target)
	if !ok {
		return resolvedOptions{}, fmt.Errorf("%w: %q", ErrUnsupportedTarget, opts.Target)
	}

	transport := opts.Transport
	if transport == "" {
		transport = info.DefaultTransport
	}
	if !info.supportsTransport(transport) {
		return resolvedOptions{}, fmt.Errorf("%w: client %q does not support transport %q", ErrUnsupportedTransport, info.Target, transport)
	}

	scope := opts.Scope
	if scope == "" {
		scope = info.DefaultScope
	}
	if !info.supportsScope(scope) {
		return resolvedOptions{}, fmt.Errorf("%w: client %q does not support scope %q", ErrUnsupportedScope, info.Target, scope)
	}

	if scope == ScopeProject && strings.TrimSpace(opts.BearerToken) != "" {
		return resolvedOptions{}, fmt.Errorf("%w (target=%s)", ErrProjectSecretForbidden, info.Target)
	}

	serverName := strings.TrimSpace(opts.ServerName)
	if serverName == "" {
		serverName = DefaultServerName
	}
	binaryPath := strings.TrimSpace(opts.BinaryPath)
	if binaryPath == "" {
		binaryPath = DefaultBinaryName
	}
	bearerEnvVar := strings.TrimSpace(opts.BearerEnvVar)
	if bearerEnvVar == "" {
		bearerEnvVar = DefaultBearerEnvVar
	}
	endpointURL := strings.TrimSpace(opts.EndpointURL)
	if endpointURL == "" {
		if info.Format == FormatConnector {
			endpointURL = DefaultRemoteEndpointURL
		} else {
			endpointURL = DefaultLocalEndpointURL
		}
	}

	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			homeDir = h
		}
	}
	workspaceRoot := strings.TrimSpace(opts.WorkspaceRoot)
	if workspaceRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			workspaceRoot = wd
		}
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}

	return resolvedOptions{
		info:          info,
		transport:     transport,
		scope:         scope,
		serverName:    serverName,
		binaryPath:    binaryPath,
		endpointURL:   endpointURL,
		bearerToken:   strings.TrimSpace(opts.BearerToken),
		bearerEnvVar:  bearerEnvVar,
		homeDir:       homeDir,
		workspaceRoot: workspaceRoot,
		goos:          goos,
	}, nil
}

// Render generates a read-only client configuration snippet, config path, CLI
// command hint, and setup notes without touching the filesystem.
func Render(opts RenderOptions) (RenderResult, error) {
	r, err := resolveOptions(opts)
	if err != nil {
		return RenderResult{}, err
	}

	res := RenderResult{
		Target:        r.info.Target,
		DisplayName:   r.info.DisplayName,
		Transport:     r.transport,
		Scope:         r.scope,
		Format:        r.info.Format,
		ConfigPath:    resolveConfigPath(r),
		CLICommand:    buildCLICommand(r),
		Notes:         buildNotes(r),
		SupportsApply: r.info.SupportsApply,
	}

	switch r.info.Format {
	case FormatConnector:
		res.Snippet = buildConnectorSnippet(r)
	case FormatTOML:
		snippet, err := buildTOMLSnippet(r)
		if err != nil {
			return RenderResult{}, err
		}
		res.Snippet = snippet
	case FormatJSON:
		snippet, err := buildJSONSnippet(r)
		if err != nil {
			return RenderResult{}, err
		}
		res.Snippet = snippet
	default:
		return RenderResult{}, fmt.Errorf("unsupported config format %q", r.info.Format)
	}
	return res, nil
}

func resolveConfigPath(r resolvedOptions) string {
	switch r.info.Target {
	case TargetAntigravity:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".agents", "mcp_config.json")
		}
		return filepath.Join(r.homeDir, ".gemini", "config", "mcp_config.json")
	case TargetClaudeCode:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".mcp.json")
		}
		return filepath.Join(r.homeDir, ".claude.json")
	case TargetClaudeDesktop:
		switch r.goos {
		case "darwin":
			return filepath.Join(r.homeDir, "Library", "Application Support", "Claude", "claude_desktop_config.json")
		case "windows":
			return filepath.Join(r.homeDir, "AppData", "Roaming", "Claude", "claude_desktop_config.json")
		default:
			return filepath.Join(r.homeDir, ".config", "Claude", "claude_desktop_config.json")
		}
	case TargetCodex:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".codex", "config.toml")
		}
		return filepath.Join(r.homeDir, ".codex", "config.toml")
	case TargetPi:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".pi", "mcp.json")
		}
		return filepath.Join(r.homeDir, ".pi", "agent", "mcp.json")
	case TargetGeminiCLI:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".gemini", "settings.json")
		}
		return filepath.Join(r.homeDir, ".gemini", "settings.json")
	case TargetCursor:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".cursor", "mcp.json")
		}
		return filepath.Join(r.homeDir, ".cursor", "mcp.json")
	case TargetWindsurf:
		return filepath.Join(r.homeDir, ".codeium", "windsurf", "mcp_config.json")
	case TargetVSCode:
		if r.scope == ScopeProject {
			return filepath.Join(r.workspaceRoot, ".vscode", "mcp.json")
		}
		return filepath.Join(r.homeDir, ".copilot", "mcp-config.json")
	case TargetClaudeWeb, TargetChatGPT:
		return ""
	default:
		return ""
	}
}

func jsonRootKey(target ClientTarget, scope Scope) string {
	if target == TargetVSCode && scope == ScopeProject {
		return "servers"
	}
	return "mcpServers"
}

func authHeaderValue(r resolvedOptions) string {
	if r.scope == ScopeUser && r.bearerToken != "" {
		return "Bearer " + r.bearerToken
	}
	return fmt.Sprintf("Bearer ${%s}", r.bearerEnvVar)
}

func buildServerEntry(r resolvedOptions) map[string]any {
	switch r.info.Target {
	case TargetAntigravity:
		if r.transport == TransportHTTP {
			return map[string]any{
				"serverUrl":      r.endpointURL,
				"timeoutSeconds": 60,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
			}
		}
		return map[string]any{
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetClaudeCode:
		if r.transport == TransportHTTP {
			return map[string]any{
				"type": "http",
				"url":  r.endpointURL,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
			}
		}
		return map[string]any{
			"type":    "stdio",
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetClaudeDesktop:
		return map[string]any{
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetCodex:
		if r.transport == TransportHTTP {
			return map[string]any{
				"url":                  r.endpointURL,
				"bearer_token_env_var": r.bearerEnvVar,
			}
		}
		return map[string]any{
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetPi:
		direct := append([]string(nil), DirectToolNames...)
		if r.transport == TransportHTTP {
			return map[string]any{
				"url": r.endpointURL,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
				"directTools": direct,
			}
		}
		return map[string]any{
			"command":     r.binaryPath,
			"args":        []string{"stdio"},
			"directTools": direct,
		}
	case TargetGeminiCLI:
		if r.transport == TransportHTTP {
			return map[string]any{
				"httpUrl": r.endpointURL,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
			}
		}
		return map[string]any{
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetCursor:
		if r.transport == TransportHTTP {
			return map[string]any{
				"url": r.endpointURL,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
			}
		}
		return map[string]any{
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetWindsurf:
		if r.transport == TransportHTTP {
			return map[string]any{
				"serverUrl": r.endpointURL,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
			}
		}
		return map[string]any{
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	case TargetVSCode:
		if r.transport == TransportHTTP {
			return map[string]any{
				"type": "http",
				"url":  r.endpointURL,
				"headers": map[string]any{
					"Authorization": authHeaderValue(r),
				},
			}
		}
		return map[string]any{
			"type":    "stdio",
			"command": r.binaryPath,
			"args":    []string{"stdio"},
		}
	default:
		return map[string]any{}
	}
}

func buildJSONSnippet(r resolvedOptions) (string, error) {
	rootKey := jsonRootKey(r.info.Target, r.scope)
	doc := map[string]any{
		rootKey: map[string]any{
			r.serverName: buildServerEntry(r),
		},
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal %s JSON snippet: %w", r.info.Target, err)
	}
	return string(encoded) + "\n", nil
}

func buildTOMLSnippet(r resolvedOptions) (string, error) {
	doc := map[string]any{
		"mcp_servers": map[string]any{
			r.serverName: buildServerEntry(r),
		},
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return "", fmt.Errorf("encode %s TOML snippet: %w", r.info.Target, err)
	}
	return buf.String(), nil
}

func buildConnectorSnippet(r resolvedOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Connector Name: %s\n", r.serverName)
	fmt.Fprintf(&b, "MCP Server URL: %s\n", r.endpointURL)
	b.WriteString("Authentication: OAuth 2.1 (PKCE S256 + Dynamic Client Registration)\n")
	if r.info.Target == TargetClaudeWeb {
		b.WriteString("Steps: Open claude.ai -> Settings -> Connectors -> Add custom connector, paste the HTTPS /mcp URL, and complete OAuth sign-in.\n")
	} else {
		b.WriteString("Steps: Open ChatGPT -> Settings -> Connectors -> Create, paste the HTTPS /mcp URL, select OAuth, and complete sign-in.\n")
	}
	return b.String()
}

func buildCLICommand(r resolvedOptions) string {
	switch r.info.Target {
	case TargetAntigravity:
		if r.transport == TransportHTTP {
			return fmt.Sprintf("agy mcp add --transport http %s %s", r.serverName, r.endpointURL)
		}
		return fmt.Sprintf("agy mcp add %s -- %s stdio", r.serverName, r.binaryPath)
	case TargetClaudeCode:
		if r.transport == TransportHTTP {
			return fmt.Sprintf("claude mcp add --transport http --scope %s %s %s", r.scope, r.serverName, r.endpointURL)
		}
		return fmt.Sprintf("claude mcp add --scope %s %s -- %s stdio", r.scope, r.serverName, r.binaryPath)
	case TargetCodex:
		if r.transport == TransportHTTP {
			return fmt.Sprintf("codex mcp add %s --url %s --bearer-token-env-var %s", r.serverName, r.endpointURL, r.bearerEnvVar)
		}
		return fmt.Sprintf("codex mcp add %s -- %s stdio", r.serverName, r.binaryPath)
	default:
		return ""
	}
}

func buildNotes(r resolvedOptions) []string {
	var notes []string
	switch r.info.Target {
	case TargetClaudeWeb:
		notes = append(notes,
			"Requires a public HTTPS endpoint (for example via Cloudflare Tunnel or Tailscale Funnel).",
			"Cloudflare Bot Fight Mode caveat: disable or bypass Bot Fight Mode / Super Bot Fight Mode for /mcp, /.well-known/*, and /oauth/* so Claude Web server-side OAuth and MCP requests are not blocked.",
			"OAuth 2.1 with PKCE (S256) and Dynamic Client Registration is handled automatically by gemini-harness.",
		)
	case TargetChatGPT:
		notes = append(notes,
			"Requires a public HTTPS endpoint (for example via Cloudflare Tunnel or Tailscale Funnel).",
			"OAuth 2.1 with PKCE (S256) and Dynamic Client Registration is handled automatically by gemini-harness.",
		)
	case TargetCodex:
		if r.transport == TransportHTTP {
			notes = append(notes,
				fmt.Sprintf("Export %s before starting Codex, or run `codex mcp login %s` to use OAuth 2.1 loopback DCR.", r.bearerEnvVar, r.serverName),
			)
		}
	case TargetPi:
		notes = append(notes,
			"Requires pi-mcp-adapter; directTools exposes all 6 gemini-harness tools directly without double-proxy overhead.",
		)
	case TargetClaudeDesktop:
		notes = append(notes,
			"For remote HTTPS access in Claude Desktop, configure a custom connector via claude.ai (see `gemini-harness client print claude-web`).",
		)
	case TargetVSCode:
		if r.scope == ScopeProject {
			notes = append(notes,
				"VS Code workspace MCP configs use the top-level `servers` key in .vscode/mcp.json (Copilot also reads .mcp.json).",
			)
		}
	}

	if r.transport == TransportHTTP && r.info.Format != FormatConnector && r.info.Target != TargetCodex {
		if r.scope == ScopeProject || r.bearerToken == "" {
			notes = append(notes,
				fmt.Sprintf("Set %s in your environment (never commit raw bearer tokens to project-scoped configs), or authenticate with OAuth 2.1 loopback DCR.", r.bearerEnvVar),
			)
		}
	}
	return notes
}
