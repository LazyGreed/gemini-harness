// Package piext provides discovery, isolation, and a compatibility shim for Pi
// packages and extensions. It does not require the Pi CLI or Pi inference.
package piext

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// ExecutionHost runs extension sidecars directly on the native Linux host
	// with the workspace as their working directory.
	ExecutionHost = "host"
	// ExecutionSandbox records that the harness runs in sandbox execution_mode
	// while Pi extension sidecars remain unsandboxed native host processes.
	ExecutionSandbox = "sandbox"

	// StatusLoaded indicates an extension sidecar is running and healthy.
	StatusLoaded = "loaded"
	// StatusError indicates an extension failed to load or exceeded its restart budget.
	StatusError = "error"
	// StatusIncompatible indicates an extension requires unsupported Tier-3 Pi surfaces.
	StatusIncompatible = "incompatible"
	// StatusSkipped indicates an extension was auto-skipped by default policy
	// (for example, agent-loop, TUI, or subagent packages).
	StatusSkipped = "skipped"

	// MaxCatalogDescriptionChars is the maximum rune length of Pi tool and command
	// summaries surfaced in catalog/status listings.
	MaxCatalogDescriptionChars = 160

	// TokenHeader is the HTTP header carrying the per-sidecar bearer token.
	TokenHeader = "X-Piext-Token"
)

// ErrTier3 reports a deliberately unsupported Pi surface. Extensions remain
// loaded; the call is rejected cleanly.
var ErrTier3 = errors.New("pi extension surface is unsupported (tier 3)")

// ErrUnsupportedInHeadless reports that a Pi tool or command required an
// interactive UI surface unavailable in headless mode.
var ErrUnsupportedInHeadless = errors.New("UNSUPPORTED_IN_HEADLESS")

// HeadlessUnsupportedError is a typed error returned when a Pi extension
// accesses an unsupported headless UI surface instead of throwing an uncaught TypeError.
type HeadlessUnsupportedError struct {
	Code    string `json:"code"`
	Surface string `json:"surface,omitempty"`
	Message string `json:"message"`
}

func (e *HeadlessUnsupportedError) Error() string {
	if e == nil {
		return ErrUnsupportedInHeadless.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Surface != "" {
		return "UNSUPPORTED_IN_HEADLESS: " + e.Surface
	}
	return ErrUnsupportedInHeadless.Error()
}

func (e *HeadlessUnsupportedError) Unwrap() error {
	return ErrUnsupportedInHeadless
}

// PackageCategory classifies a Pi package or extension under the narrowed
// Gemini Harness Pi compatibility policy (Skills + stateless Tool/Command packages).
type PackageCategory string

const (
	// CategorySupported represents Skills and stateless Tool/Command packages.
	CategorySupported PackageCategory = "stateless_tool_or_skill"
	// CategoryAgentLoop represents agent-loop, inference, provider, or compaction packages.
	CategoryAgentLoop PackageCategory = "agent_loop"
	// CategoryTUI represents interactive TUI, widget, statusline, or overlay packages.
	CategoryTUI PackageCategory = "tui"
	// CategorySubagent represents subagent or multi-agent runner packages.
	CategorySubagent PackageCategory = "subagent"
)

// PackageClassification records whether a Pi package/extension is supported or
// auto-skipped by default.
type PackageClassification struct {
	Category PackageCategory `json:"category"`
	AutoSkip bool            `json:"auto_skip"`
	Reason   string          `json:"reason,omitempty"`
	Signals  []string        `json:"signals,omitempty"`
}

// TruncateDescription normalizes whitespace and caps desc to at most maxChars
// runes, appending "..." when truncated.
func TruncateDescription(desc string, maxChars int) string {
	normalized := strings.Join(strings.Fields(strings.TrimSpace(desc)), " ")
	if maxChars <= 0 || utf8.RuneCountInString(normalized) <= maxChars {
		return normalized
	}
	runes := []rune(normalized)
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	cut := strings.TrimRight(string(runes[:maxChars-3]), " ,;:-")
	return cut + "..."
}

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

// Permissions is the per-extension RPC callback gate enforced by the harness on
// extension->harness RPC calls. On native Linux host sidecars it does not
// provide OS-level filesystem, network, or process isolation.
type Permissions struct {
	FS           bool `json:"fs"`
	Network      bool `json:"network"`
	Exec         bool `json:"exec"`
	ToolOverride bool `json:"tool_override"`
}

// RuntimeConfinement describes the actual OS-level isolation boundary of an
// extension sidecar process.
type RuntimeConfinement struct {
	RuntimeMode string `json:"runtime_mode"`
	Sandboxed   bool   `json:"sandboxed"`
	Note        string `json:"note"`
}

// NativeRuntimeConfinement returns honest confinement metadata for native
// Linux host sidecars, clarifying that rpc_permissions only gate RPC callbacks.
func NativeRuntimeConfinement() RuntimeConfinement {
	return RuntimeConfinement{
		RuntimeMode: "native",
		Sandboxed:   false,
		Note:        "Native host sidecar runs unsandboxed; rpc_permissions only gate extension->harness RPC callbacks, not OS-level fs/network/exec access.",
	}
}

// DefaultPermissions returns the built-in RPC callback permission set for
// extensions that do not declare one.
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
	// AllowUnsupportedPackages disables default auto-skip for agent-loop, TUI,
	// and subagent Pi packages when explicitly opted in.
	AllowUnsupportedPackages bool
	// AllowAutoSkipped lists specific extension or package names explicitly
	// opted in despite matching an auto-skip category.
	AllowAutoSkipped []string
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

// PackageSkillDir describes a skill directory discovered inside a Pi package.
type PackageSkillDir struct {
	DirName string
	Dir     string
	Source  string
}

// ExtensionStatus is a point-in-time snapshot for the Control Center.
type ExtensionStatus struct {
	Name        string             `json:"name"`
	Path        string             `json:"path"`
	Source      string             `json:"source"`
	Status      string             `json:"status"`
	Category    string             `json:"category,omitempty"`
	SkipReason  string             `json:"skip_reason,omitempty"`
	Error       string             `json:"error,omitempty"`
	Permissions Permissions        `json:"rpc_permissions"`
	Confinement RuntimeConfinement `json:"confinement"`
	Tools       []ToolSpec         `json:"-"`
	Commands    []CommandSpec      `json:"-"`
	Hooks       []string           `json:"hooks,omitempty"`
	Warnings    []HookWarning      `json:"warnings,omitempty"`
	PID         int                `json:"pid,omitempty"`
	SocketPath  string             `json:"-"`
	LoadedAt    time.Time          `json:"loaded_at,omitempty"`
	Restarts    int                `json:"restarts,omitempty"`
	LastCrash   *time.Time         `json:"last_crash,omitempty"`
}

// Status is the Manager snapshot consumed by the Control Center and the
// extension_reload operation.
type Status struct {
	ExecutionMode string             `json:"execution_mode"`
	RuntimeMode   string             `json:"runtime_mode"`
	Sandboxed     bool               `json:"sandboxed"`
	Confinement   RuntimeConfinement `json:"confinement"`
	Runtime       string             `json:"runtime"`
	Reloads       int                `json:"reloads"`
	LastReload    *time.Time         `json:"last_reload,omitempty"`
	Extensions    []ExtensionStatus  `json:"extensions"`
	Tools         []ToolSpec         `json:"tools,omitempty"`
	Commands      []CommandSpec      `json:"commands,omitempty"`
	Skills        []SkillInfo        `json:"skills,omitempty"`
	Warnings      []HookWarning      `json:"warnings,omitempty"`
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
