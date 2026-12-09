// Package piext provides discovery, isolation, and a compatibility shim for Pi
// packages and extensions. It does not require the Pi CLI or Pi inference.
package piext

import (
	"encoding/json"
	"errors"
	"time"
)

const (
	// ExecutionHost runs extension sidecars directly on the native Linux host
	// with the workspace as their working directory.
	ExecutionHost = "host"
	// ExecutionSandbox is deprecated; Bubblewrap sandbox mode has been removed
	// and ExecutionSandbox normalizes to native host execution.
	ExecutionSandbox = "sandbox"

	// StatusLoaded indicates an extension sidecar is running and healthy.
	StatusLoaded = "loaded"
	// StatusError indicates an extension failed to load or exceeded its restart budget.
	StatusError = "error"

	// TokenHeader is the HTTP header carrying the per-sidecar bearer token.
	TokenHeader = "X-Piext-Token"
)

// ErrTier3 reports a deliberately unsupported Pi surface. Extensions remain
// loaded; the call is rejected cleanly.
var ErrTier3 = errors.New("pi extension surface is unsupported (tier 3)")

// Tier3Hooks are agent-loop, inference, and compaction hooks that the harness
// cannot faithfully emulate. They are rejected during registration and when
// invoked directly.
var Tier3Hooks = map[string]struct{}{
	"context":                 {},
	"context_with_system":     {},
	"before_provider_headers": {},
	"model_select":            {},
	"compaction":              {},
}

// Permissions is the per-extension security boundary. Conservative defaults
// grant read-only workspace discovery and tool interception, and deny network
// and process execution until configured.
type Permissions struct {
	FS           bool `json:"fs"`
	Network      bool `json:"network"`
	Exec         bool `json:"exec"`
	ToolOverride bool `json:"tool_override"`
}

// DefaultPermissions returns the built-in permission set for extensions that do
// not declare one.
func DefaultPermissions() Permissions {
	return Permissions{FS: true, Network: false, Exec: false, ToolOverride: true}
}

// Config configures a Manager. WorkspaceRoot is required. HomeDir and the
// runtime paths are overridable for tests.
type Config struct {
	WorkspaceRoot      string
	HomeDir            string
	ExtensionPaths     []string
	ExecutionMode      string
	NodePath           string
	BunPath            string
	DefaultTimeout     time.Duration
	StartTimeout       time.Duration
	RestartBackoff     time.Duration
	MaxToolCalls       int
	DefaultPermissions *Permissions
	// PermissionOverrides maps an extension name or entry path to an explicit
	// permission set. It takes precedence over manifest permissions.
	PermissionOverrides map[string]Permissions
	// Logf receives lifecycle and warning logs. Optional.
	Logf func(format string, args ...any)
}

// ToolSpec describes a Pi-registered tool exposed by the compatibility layer.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
	Extension   string         `json:"extension,omitempty"`
}

// CommandSpec describes a Pi-registered command exposed as a callable harness
// operation.
type CommandSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Extension   string `json:"extension,omitempty"`
}

// SkillInfo summarizes a discovered Pi skill. Skill content remains served by
// the existing harness skill tooling.
type SkillInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope"`
	Path        string `json:"path"`
}

// HookWarning records a cleanly rejected or downgraded Pi API call.
type HookWarning struct {
	Extension string `json:"extension,omitempty"`
	Event     string `json:"event"`
	Tier      int    `json:"tier"`
	Message   string `json:"message"`
}

// ExtensionStatus is a point-in-time snapshot for the Control Center.
type ExtensionStatus struct {
	Name        string        `json:"name"`
	Path        string        `json:"path"`
	Source      string        `json:"source"`
	Status      string        `json:"status"`
	Error       string        `json:"error,omitempty"`
	Permissions Permissions   `json:"permissions"`
	Tools       []ToolSpec    `json:"-"`
	Commands    []CommandSpec `json:"-"`
	Hooks       []string      `json:"hooks,omitempty"`
	Warnings    []HookWarning `json:"warnings,omitempty"`
	PID         int           `json:"pid,omitempty"`
	SocketPath  string        `json:"-"`
	LoadedAt    time.Time     `json:"loaded_at,omitempty"`
	Restarts    int           `json:"restarts,omitempty"`
	LastCrash   *time.Time    `json:"last_crash,omitempty"`
}

// Status is the Manager snapshot consumed by the Control Center and the
// extension_reload operation.
type Status struct {
	ExecutionMode string            `json:"execution_mode"`
	Runtime       string            `json:"runtime"`
	Reloads       int               `json:"reloads"`
	LastReload    *time.Time        `json:"last_reload,omitempty"`
	Extensions    []ExtensionStatus `json:"extensions"`
	Tools         []ToolSpec        `json:"tools,omitempty"`
	Commands      []CommandSpec     `json:"commands,omitempty"`
	Skills        []SkillInfo       `json:"skills,omitempty"`
	Warnings      []HookWarning     `json:"warnings,omitempty"`
}

// ToolCallDecision is the composed result of all tool_call interceptors.
type ToolCallDecision struct {
	Block    bool           `json:"block"`
	Reason   string         `json:"reason,omitempty"`
	Args     map[string]any `json:"args,omitempty"`
	Warnings []HookWarning  `json:"warnings,omitempty"`
}

// ToolResultDecision is the composed result of all tool_result interceptors.
type ToolResultDecision struct {
	Result   any           `json:"result"`
	Modified bool          `json:"modified"`
	Warnings []HookWarning `json:"warnings,omitempty"`
}

// HookResults collects generic hook return values and warnings.
type HookResults struct {
	Results  []any         `json:"results"`
	Warnings []HookWarning `json:"warnings,omitempty"`
}

// DiscoveredExtension describes an extension entry point found during discovery.
type DiscoveredExtension struct {
	Name        string
	Path        string
	Source      string
	PackageName string
	Permissions *Permissions
}

type hookDecision struct {
	Block       bool           `json:"block"`
	Reason      string         `json:"reason,omitempty"`
	Args        map[string]any `json:"args,omitempty"`
	HasArgs     bool           `json:"has_args"`
	Result      any            `json:"result,omitempty"`
	HasResult   bool           `json:"has_result"`
	FromContent bool           `json:"from_content,omitempty"`
	Redacted    bool           `json:"redacted"`
	Value       any            `json:"value,omitempty"`
	Warnings    []HookWarning  `json:"warnings,omitempty"`
}

type rpcResponse struct {
	OK       bool            `json:"ok"`
	Result   json.RawMessage `json:"result"`
	Error    string          `json:"error,omitempty"`
	Warnings []HookWarning   `json:"warnings,omitempty"`
}
