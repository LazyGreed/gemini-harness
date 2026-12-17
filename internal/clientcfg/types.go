// Package clientcfg renders, atomically applies, and diagnoses MCP client
// configurations for gemini-harness across supported local and remote clients.
package clientcfg

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Sentinel errors returned by clientcfg operations.
var (
	ErrUnsupportedTarget      = errors.New("unsupported client target")
	ErrUnsupportedTransport   = errors.New("unsupported transport for client")
	ErrUnsupportedScope       = errors.New("unsupported scope for client")
	ErrApplyUnsupported       = errors.New("automatic file apply is not supported for remote connector clients")
	ErrProjectSecretForbidden = errors.New("raw bearer tokens must not be written into project-scoped configs; use stdio or an environment variable reference")
)

// DefaultServerName is the canonical MCP server key used in client configs.
const DefaultServerName = "gemini-harness"

// DefaultBinaryName is the default executable name for stdio commands.
const DefaultBinaryName = "gemini-harness"

// DefaultLocalEndpointURL is the default loopback Streamable HTTP MCP endpoint.
const DefaultLocalEndpointURL = "http://127.0.0.1:8765/mcp"

// DefaultRemoteEndpointURL is the placeholder HTTPS endpoint for web connectors.
const DefaultRemoteEndpointURL = "https://<your-tunnel-domain>/mcp"

// DefaultBearerEnvVar is the default environment variable holding a bearer token.
const DefaultBearerEnvVar = "GEMINI_HARNESS_BEARER_TOKEN"

// DirectToolNames is the canonical 6-tool surface (RFC-0002) used by pi-mcp-adapter.
var DirectToolNames = []string{
	"describe",
	"inspect",
	"act",
	"batch_read",
	"batch",
	"code_run",
}

// ClientTarget identifies a supported MCP client.
type ClientTarget string

const (
	TargetClaudeWeb     ClientTarget = "claude-web"
	TargetClaudeCode    ClientTarget = "claude-code"
	TargetClaudeDesktop ClientTarget = "claude-desktop"
	TargetAntigravity   ClientTarget = "antigravity"
	TargetCodex         ClientTarget = "codex"
	TargetPi            ClientTarget = "pi"
	TargetGeminiCLI     ClientTarget = "gemini-cli"
	TargetCursor        ClientTarget = "cursor"
	TargetWindsurf      ClientTarget = "windsurf"
	TargetVSCode        ClientTarget = "vscode"
	TargetChatGPT       ClientTarget = "chatgpt"
)

// TransportKind selects the MCP transport configured for a client.
type TransportKind string

const (
	TransportStdio TransportKind = "stdio"
	TransportHTTP  TransportKind = "http"
)

// Scope selects whether configuration targets user-global or project-local files.
type Scope string

const (
	ScopeUser    Scope = "user"
	ScopeProject Scope = "project"
)

// ConfigFormat describes the serialization format of a client's configuration.
type ConfigFormat string

const (
	FormatJSON      ConfigFormat = "json"
	FormatTOML      ConfigFormat = "toml"
	FormatConnector ConfigFormat = "connector"
)

// TargetInfo describes metadata and capabilities for a supported MCP client.
type TargetInfo struct {
	Target           ClientTarget    `json:"target"`
	DisplayName      string          `json:"display_name"`
	Transports       []TransportKind `json:"transports"`
	DefaultTransport TransportKind   `json:"default_transport"`
	Scopes           []Scope         `json:"scopes"`
	DefaultScope     Scope           `json:"default_scope"`
	Format           ConfigFormat    `json:"format"`
	SupportsApply    bool            `json:"supports_apply"`
	Summary          string          `json:"summary"`
}

// RenderOptions configures read-only snippet and CLI hint generation.
type RenderOptions struct {
	Target        ClientTarget
	Transport     TransportKind
	Scope         Scope
	ServerName    string
	BinaryPath    string
	EndpointURL   string
	BearerToken   string
	BearerEnvVar  string
	HomeDir       string
	WorkspaceRoot string
	GOOS          string
}

// RenderResult holds the rendered client configuration snippet and guidance.
type RenderResult struct {
	Target        ClientTarget  `json:"target"`
	DisplayName   string        `json:"display_name"`
	Transport     TransportKind `json:"transport"`
	Scope         Scope         `json:"scope"`
	Format        ConfigFormat  `json:"format"`
	ConfigPath    string        `json:"config_path,omitempty"`
	Snippet       string        `json:"snippet"`
	CLICommand    string        `json:"cli_command,omitempty"`
	Notes         []string      `json:"notes,omitempty"`
	SupportsApply bool          `json:"supports_apply"`
}

// ApplyOptions configures atomic config file merging.
type ApplyOptions struct {
	RenderOptions
	DryRun bool
}

// ApplyResult reports the outcome of applying or previewing a client config change.
type ApplyResult struct {
	Target     ClientTarget  `json:"target"`
	Transport  TransportKind `json:"transport"`
	Scope      Scope         `json:"scope"`
	ConfigPath string        `json:"config_path"`
	DryRun     bool          `json:"dry_run"`
	Changed    bool          `json:"changed"`
	Created    bool          `json:"created"`
	Content    string        `json:"content"`
	Notes      []string      `json:"notes,omitempty"`
}

// CheckOptions configures read-only client diagnostics.
type CheckOptions struct {
	Target        ClientTarget
	Scope         Scope
	ServerName    string
	EndpointURL   string
	HomeDir       string
	WorkspaceRoot string
	GOOS          string
	HTTPClient    *http.Client
}

// CheckItem records a single diagnostic check outcome.
type CheckItem struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// CheckResult aggregates read-only diagnostics for a target client.
type CheckResult struct {
	Target      ClientTarget `json:"target"`
	OK          bool         `json:"ok"`
	ConfigPath  string       `json:"config_path,omitempty"`
	EndpointURL string       `json:"endpoint_url,omitempty"`
	Checks      []CheckItem  `json:"checks"`
}

var targetCatalog = []TargetInfo{
	{
		Target:           TargetAntigravity,
		DisplayName:      "Antigravity (CLI & Desktop)",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Google Antigravity CLI (agy) and Desktop using serverUrl or stdio.",
	},
	{
		Target:           TargetClaudeCode,
		DisplayName:      "Claude Code",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Anthropic Claude Code CLI (~/.claude.json or .mcp.json).",
	},
	{
		Target:           TargetClaudeDesktop,
		DisplayName:      "Claude Desktop",
		Transports:       []TransportKind{TransportStdio},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Anthropic Claude Desktop local stdio server configuration.",
	},
	{
		Target:           TargetClaudeWeb,
		DisplayName:      "Claude Web (claude.ai)",
		Transports:       []TransportKind{TransportHTTP},
		DefaultTransport: TransportHTTP,
		Scopes:           []Scope{ScopeUser},
		DefaultScope:     ScopeUser,
		Format:           FormatConnector,
		SupportsApply:    false,
		Summary:          "Remote HTTPS /mcp connector with OAuth 2.1 (PKCE S256 + DCR).",
	},
	{
		Target:           TargetCodex,
		DisplayName:      "OpenAI Codex",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatTOML,
		SupportsApply:    true,
		Summary:          "OpenAI Codex CLI and App (~/.codex/config.toml or .codex/config.toml).",
	},
	{
		Target:           TargetPi,
		DisplayName:      "Pi (pi-mcp-adapter)",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Pi agent with pi-mcp-adapter directTools for the 6-tool surface.",
	},
	{
		Target:           TargetGeminiCLI,
		DisplayName:      "Gemini CLI",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Gemini CLI (~/.gemini/settings.json or .gemini/settings.json).",
	},
	{
		Target:           TargetCursor,
		DisplayName:      "Cursor",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Cursor editor (~/.cursor/mcp.json or .cursor/mcp.json).",
	},
	{
		Target:           TargetWindsurf,
		DisplayName:      "Windsurf",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "Windsurf editor (~/.codeium/windsurf/mcp_config.json).",
	},
	{
		Target:           TargetVSCode,
		DisplayName:      "VS Code / GitHub Copilot",
		Transports:       []TransportKind{TransportStdio, TransportHTTP},
		DefaultTransport: TransportStdio,
		Scopes:           []Scope{ScopeUser, ScopeProject},
		DefaultScope:     ScopeUser,
		Format:           FormatJSON,
		SupportsApply:    true,
		Summary:          "VS Code and GitHub Copilot (~/.copilot/mcp-config.json or .vscode/mcp.json).",
	},
	{
		Target:           TargetChatGPT,
		DisplayName:      "ChatGPT Web",
		Transports:       []TransportKind{TransportHTTP},
		DefaultTransport: TransportHTTP,
		Scopes:           []Scope{ScopeUser},
		DefaultScope:     ScopeUser,
		Format:           FormatConnector,
		SupportsApply:    false,
		Summary:          "Remote HTTPS /mcp connector with OAuth 2.1 (PKCE S256 + DCR).",
	},
}

// ListTargets returns a copy of all supported client targets in deterministic order.
func ListTargets() []TargetInfo {
	out := make([]TargetInfo, len(targetCatalog))
	for i, info := range targetCatalog {
		info.Transports = append([]TransportKind(nil), info.Transports...)
		info.Scopes = append([]Scope(nil), info.Scopes...)
		out[i] = info
	}
	return out
}

// AllTargets returns all supported ClientTarget identifiers in deterministic order.
func AllTargets() []ClientTarget {
	out := make([]ClientTarget, len(targetCatalog))
	for i, info := range targetCatalog {
		out[i] = info.Target
	}
	return out
}

// LookupTarget returns metadata for a validated ClientTarget.
func LookupTarget(target ClientTarget) (TargetInfo, bool) {
	for _, info := range targetCatalog {
		if info.Target == target {
			info.Transports = append([]TransportKind(nil), info.Transports...)
			info.Scopes = append([]Scope(nil), info.Scopes...)
			return info, true
		}
	}
	return TargetInfo{}, false
}

// ParseTarget validates and normalizes a client target string.
func ParseTarget(raw string) (ClientTarget, error) {
	norm := ClientTarget(strings.ToLower(strings.TrimSpace(raw)))
	if _, ok := LookupTarget(norm); !ok {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedTarget, raw)
	}
	return norm, nil
}

// ParseTransport validates and normalizes a transport string.
func ParseTransport(raw string) (TransportKind, error) {
	switch TransportKind(strings.ToLower(strings.TrimSpace(raw))) {
	case TransportStdio:
		return TransportStdio, nil
	case TransportHTTP:
		return TransportHTTP, nil
	default:
		return "", fmt.Errorf("%w: %q (expected stdio or http)", ErrUnsupportedTransport, raw)
	}
}

// ParseScope validates and normalizes a configuration scope string.
func ParseScope(raw string) (Scope, error) {
	switch Scope(strings.ToLower(strings.TrimSpace(raw))) {
	case ScopeUser:
		return ScopeUser, nil
	case ScopeProject:
		return ScopeProject, nil
	default:
		return "", fmt.Errorf("%w: %q (expected user or project)", ErrUnsupportedScope, raw)
	}
}

func (info TargetInfo) supportsTransport(t TransportKind) bool {
	for _, candidate := range info.Transports {
		if candidate == t {
			return true
		}
	}
	return false
}

func (info TargetInfo) supportsScope(s Scope) bool {
	for _, candidate := range info.Scopes {
		if candidate == s {
			return true
		}
	}
	return false
}
