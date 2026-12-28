package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// ErrRevisionConflict is returned when config.toml changed on disk since it was read.
var ErrRevisionConflict = errors.New("configuration file changed on disk; reload before saving")

// ValueSource identifies where an effective configuration value originated.
type ValueSource string

const (
	SourceDefault ValueSource = "default"
	SourceFile    ValueSource = "file"
	SourceEnv     ValueSource = "env"
	SourceCLI     ValueSource = "cli"
)

// CLIOverride records a command-line flag that overrode a configuration key at startup.
type CLIOverride struct {
	Flag  string `json:"flag"`
	Value any    `json:"value"`
}

// FieldSpec describes a single canonical TOML configuration key derived from Config.
type FieldSpec struct {
	Key            string   `json:"key"`
	Group          string   `json:"group"`
	Label          string   `json:"label"`
	Description    string   `json:"description"`
	Type           string   `json:"type"` // string, int, bool, tri_bool, string_list, enum
	Default        any      `json:"default"`
	Options        []string `json:"options,omitempty"`
	Min            *int     `json:"min,omitempty"`
	Max            *int     `json:"max,omitempty"`
	LiveReloadable bool     `json:"live_reloadable"`
	ReadOnly       bool     `json:"read_only,omitempty"`
	Deprecated     bool     `json:"deprecated,omitempty"`
	Placeholder    string   `json:"placeholder,omitempty"`
	Unit           string   `json:"unit,omitempty"`
	EnvVar         string   `json:"env_var"`
}

// GroupSpec defines the display order and metadata of Settings sections.
type GroupSpec struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Live        bool   `json:"live,omitempty"`
}

// SettingsGroups lists the canonical Settings sections in display order.
var SettingsGroups = []GroupSpec{
	{ID: "execution", Title: "Execution policy", Description: "Execution mode (restart-required), live runtime capability switches, and loopback CDP endpoint.", Live: true},
	{ID: "workspace", Title: "Workspace", Description: "Root directory and workspace-relative repository boundaries."},
	{ID: "compute_jobs", Title: "Compute & jobs", Description: "Command timeouts, output truncation limits, and background job queues."},
	{ID: "tools_extensions", Title: "Tools & extensions", Description: "MCP tool mode, structured output, workflow v2, and Pi extensions."},
	{ID: "teamboard", Title: "Team Board", Description: "Peer-to-peer collaboration board toggle, message retention, and claim lease defaults."},
	{ID: "gateway", Title: "Gateway & OAuth", Description: "HTTP bind address, ports, public origin, and OAuth redirect policy."},
	{ID: "desktop", Title: "Desktop & CUA", Description: "Virtual display, screenshot encoding, and CUA socket settings."},
	{ID: "audit", Title: "Audit & retention", Description: "Audit log rotation size."},
	{ID: "compatibility", Title: "Compatibility", Description: "Deprecated fields retained for backward compatibility."},
}

type fieldMeta struct {
	Group          string
	Label          string
	Description    string
	Type           string
	Options        []string
	Min            *int
	Max            *int
	LiveReloadable bool
	ReadOnly       bool
	Deprecated     bool
	Placeholder    string
	Unit           string
}

func intPtr(v int) *int { return &v }

var canonicalFieldMeta = map[string]fieldMeta{
	// Execution policy
	"execution_mode": {
		Group:          "execution",
		Label:          "Execution mode",
		Description:    "Runtime isolation mode: sandbox (Bubblewrap + seccomp, workspace-confined, no desktop/CUA) or host (native Linux host, unconfined). Requires daemon restart.",
		Type:           "enum",
		Options:        []string{"sandbox", "host"},
		LiveReloadable: false,
	},
	"allow_git": {
		Group: "execution", Label: "Allow Git operations",
		Description:    "Permit git_ops and workspace git commands during tool execution.",
		Type:           "bool",
		LiveReloadable: true,
	},
	"allow_network": {
		Group: "execution", Label: "Allow network access",
		Description:    "Permit outbound network requests from compute commands and background jobs.",
		Type:           "bool",
		LiveReloadable: true,
	},
	"enable_secret_masking": {
		Group:          "execution",
		Label:          "Rule-Based Secret Masking",
		Description:    "Mask high-confidence secrets outbound with reversible in-memory {{KIND_hash}} placeholders and unmask inbound arguments.",
		Type:           "bool",
		LiveReloadable: true,
	},
	"allow_gpu": {
		Group: "execution", Label: "Allow GPU access",
		Description:    "Permit GPU-enabled compute commands and GPU job admission.",
		Type:           "bool",
		LiveReloadable: true,
	},
	"allow_machine_route": {
		Group: "execution", Label: "Allow remote machine routing",
		Description:    "Permit machine_route SSH/local target registration and remote execution (fail-closed by default).",
		Type:           "bool",
		LiveReloadable: true,
	},
	"allow_browser_cdp": {
		Group: "execution", Label: "Allow browser automation (CDP/BiDi)",
		Description:    "Permit browser_cdp live-tab inspection, navigation, and JavaScript evaluation (fail-closed by default).",
		Type:           "bool",
		LiveReloadable: true,
	},
	"cdp_url": {
		Group: "execution", Label: "Chrome DevTools URL",
		Description:    "Loopback HTTP/WS origin for browser_cdp automation. Nonempty loopback updates apply live.",
		Type:           "string",
		LiveReloadable: true,
		Placeholder:    "http://127.0.0.1:9222",
	},

	// Workspace
	"workspace_root": {
		Group: "workspace", Label: "Workspace root",
		Description: "Primary filesystem root for workspace operations and state.",
		Type:        "string",
		Placeholder: "/path/to/workspace",
	},
	"repository_roots": {
		Group: "workspace", Label: "Repository roots",
		Description: "Workspace-relative subdirectories exposed as repository roots (one per line).",
		Type:        "string_list",
		Placeholder: "repo-a\nservices/api",
	},

	// Compute & jobs
	"default_timeout_sec": {
		Group: "compute_jobs", Label: "Default timeout",
		Description: "Default foreground command timeout in seconds.",
		Type:        "int", Min: intPtr(1), Max: intPtr(86400), Unit: "sec",
	},
	"max_timeout_sec": {
		Group: "compute_jobs", Label: "Maximum timeout",
		Description: "Upper bound for command and job timeouts (must be >= default_timeout_sec).",
		Type:        "int", Min: intPtr(1), Max: intPtr(604800), Unit: "sec",
	},
	"max_output_chars": {
		Group: "compute_jobs", Label: "Max output characters",
		Description: "Maximum characters retained per foreground tool response before truncation.",
		Type:        "int", Min: intPtr(1), Unit: "chars",
	},
	"max_running_jobs": {
		Group: "compute_jobs", Label: "Max running jobs",
		Description: "Maximum concurrent background CPU jobs (0 uses manager default).",
		Type:        "int", Min: intPtr(0), Max: intPtr(256),
	},
	"max_queued_jobs": {
		Group: "compute_jobs", Label: "Max queued jobs",
		Description: "Maximum pending jobs allowed in the background queue (0 uses manager default).",
		Type:        "int", Min: intPtr(0), Max: intPtr(4096),
	},
	"auto_resume_unclean": {
		Group: "compute_jobs", Label: "Auto-resume unclean shutdown",
		Description: "Automatically clear unclean-shutdown pause on startup (with audit log) when no active jobs remain and no emergency stop or persistence error is present (default true; set false to fail closed).",
		Type:        "bool",
	},

	// Tools & extensions
	"tool_mode": {
		Group: "tools_extensions", Label: "MCP tool mode",
		Description: "Published gateway tool layout: compact (6 tools), legacy, or antigravity.",
		Type:        "enum", Options: []string{"compact", "legacy", "antigravity"},
	},
	"tool_profile": {
		Group: "tools_extensions", Label: "Operation catalog profile",
		Description: "Catalog surface exposed in describe: lean (essential coding ops), standard (prunes disabled/niche ops), or full (all ops).",
		Type:        "enum", Options: []string{"lean", "standard", "full"},
	},
	"structured_output": {
		Group: "tools_extensions", Label: "Structured output",
		Description: "Advertise MCP output schemas and structuredContent payloads.",
		Type:        "bool",
	},
	"enable_workflow_v2": {
		Group: "tools_extensions", Label: "Enable Workflow v2",
		Description: "Tri-state toggle for Quintet Workflow v2 operations (unset = default disabled).",
		Type:        "tri_bool", Options: []string{"unset", "true", "false"},
	},
	"enable_pi_extensions": {
		Group: "tools_extensions", Label: "Enable Pi extensions",
		Description: "Load dynamic Pi extension packages, tools, commands, and hooks at startup.",
		Type:        "bool",
	},
	"pi_extension_paths": {
		Group: "tools_extensions", Label: "Pi extension paths",
		Description: "Additional directories or files scanned for Pi extensions (one per line).",
		Type:        "string_list",
		Placeholder: ".pi/extensions",
	},

	// Team Board
	"enable_team_board": {
		Group: "teamboard", Label: "Enable Team Board",
		Description: "Enable the peer-to-peer Team Board collaboration plane and Control Center tab.",
		Type:        "bool",
	},
	"team_board_max_messages": {
		Group: "teamboard", Label: "Team Board max messages",
		Description: "Maximum retained messages per Team Board (50-5000).",
		Type:        "int", Min: intPtr(50), Max: intPtr(5000), Unit: "msgs",
	},
	"team_board_default_lease_sec": {
		Group: "teamboard", Label: "Team Board default lease",
		Description: "Default work claim lease duration in seconds (30-86400).",
		Type:        "int", Min: intPtr(30), Max: intPtr(86400), Unit: "sec",
	},

	// Gateway & OAuth
	"host": {
		Group: "gateway", Label: "Gateway host",
		Description: "Bind hostname or IP address for the MCP HTTP server (loopback required for trust_cloudflare).",
		Type:        "string",
		Placeholder: "127.0.0.1",
	},
	"port": {
		Group: "gateway", Label: "Gateway port",
		Description: "TCP port for the MCP HTTP server.",
		Type:        "int", Min: intPtr(1), Max: intPtr(65535),
	},
	"dashboard_port": {
		Group: "gateway", Label: "Dashboard port",
		Description: "Loopback TCP port for the Control Center UI (0 binds an ephemeral loopback port).",
		Type:        "int", Min: intPtr(0), Max: intPtr(65535),
	},
	"public_url": {
		Group: "gateway", Label: "Public URL",
		Description: "Canonical HTTPS origin (or loopback HTTP origin) used for OAuth metadata and redirects.",
		Type:        "string",
		Placeholder: "https://mcp.example.com",
	},
	"static_redirect_uris": {
		Group: "gateway", Label: "Static OAuth redirect URIs",
		Description: "Explicitly allowed static OAuth redirect URIs (one per line).",
		Type:        "string_list",
		Placeholder: "https://client.example.com/callback",
	},
	"trust_cloudflare": {
		Group: "gateway", Label: "Trust Cloudflare proxy",
		Description: "Trust Cloudflare forwarded headers (requires a loopback gateway host).",
		Type:        "bool",
	},

	// Desktop & CUA
	"disable_desktop": {
		Group: "desktop", Label: "Disable desktop / CUA",
		Description: "Disable virtual desktop and computer-use automation tools.",
		Type:        "bool",
	},
	"desktop_display": {
		Group: "desktop", Label: "Desktop display (legacy)",
		Description: "Legacy X11 display identifier used by the optional desktop driver.",
		Type:        "string",
		Deprecated:  true,
		Placeholder: ":99",
	},
	"desktop_resolution": {
		Group: "desktop", Label: "Desktop resolution (legacy)",
		Description: "Legacy virtual desktop screen resolution (WxH).",
		Type:        "string",
		Deprecated:  true,
		Placeholder: "1280x800",
	},
	"cua_image_mode": {
		Group: "desktop", Label: "CUA image mode (legacy)",
		Description: "Legacy desktop screenshot encoding returned to MCP clients.",
		Type:        "enum", Options: []string{"multimodal", "text_only"},
		Deprecated: true,
	},
	"cua_jpeg_quality": {
		Group: "desktop", Label: "CUA JPEG quality (legacy)",
		Description: "Legacy JPEG compression quality for desktop screenshots (1-100).",
		Type:        "int", Min: intPtr(1), Max: intPtr(100),
		Deprecated: true,
	},
	"cua_max_image_width": {
		Group: "desktop", Label: "CUA max image width (legacy)",
		Description: "Legacy maximum pixel width for scaled desktop screenshots.",
		Type:        "int", Min: intPtr(1), Max: intPtr(7680), Unit: "px",
		Deprecated: true,
	},
	"cua_socket_path": {
		Group: "desktop", Label: "CUA socket path (legacy)",
		Description: "Legacy Unix socket path for the optional CUA desktop driver.",
		Type:        "string",
		Deprecated:  true,
		Placeholder: ".harness/cua.sock",
	},

	// Audit & retention
	"audit_max_bytes": {
		Group: "audit", Label: "Audit max bytes",
		Description: "Maximum size of the audit log file in bytes before rotation.",
		Type:        "int", Min: intPtr(1), Unit: "bytes",
	},

	// Compatibility
	"tunnel_name": {
		Group: "compatibility", Label: "Tunnel name (deprecated)",
		Description: "Legacy Cloudflare tunnel name retained read-only for compatibility. Manage tunnels via CLI launch flags.",
		Type:        "string",
		ReadOnly:    true,
		Deprecated:  true,
	},
}

// Schema returns the canonical list of all TOML-backed configuration fields derived from Config.
// Every struct field with a non-dash toml tag is guaranteed to appear in the returned slice.
func Schema() []FieldSpec {
	def := Default()
	rt := reflect.TypeOf(def)
	rv := reflect.ValueOf(def)
	specs := make([]FieldSpec, 0, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if key == "" || key == "-" {
			continue
		}
		meta, ok := canonicalFieldMeta[key]
		if !ok {
			meta = fieldMeta{
				Group:       "compatibility",
				Label:       key,
				Description: "Configuration key " + key,
				Type:        inferFieldType(f.Type),
			}
		}
		specs = append(specs, FieldSpec{
			Key:            key,
			Group:          meta.Group,
			Label:          meta.Label,
			Description:    meta.Description,
			Type:           meta.Type,
			Default:        extractFieldValue(rv.Field(i)),
			Options:        slices.Clone(meta.Options),
			Min:            meta.Min,
			Max:            meta.Max,
			LiveReloadable: meta.LiveReloadable,
			ReadOnly:       meta.ReadOnly,
			Deprecated:     meta.Deprecated,
			Placeholder:    meta.Placeholder,
			Unit:           meta.Unit,
			EnvVar:         EnvPrefix + strings.ToUpper(key),
		})
	}
	return specs
}

// SchemaByKey returns a map from TOML key to FieldSpec.
func SchemaByKey() map[string]FieldSpec {
	specs := Schema()
	out := make(map[string]FieldSpec, len(specs))
	for _, s := range specs {
		out[s.Key] = s
	}
	return out
}

// LiveReloadableKeys returns all canonical TOML keys marked LiveReloadable
// in Schema(), sorted lexicographically for deterministic output.
func LiveReloadableKeys() []string {
	specs := Schema()
	keys := make([]string, 0, len(specs))
	for _, s := range specs {
		if s.LiveReloadable {
			keys = append(keys, s.Key)
		}
	}
	slices.Sort(keys)
	return keys
}

// LiveReloadableSummary returns a comma-space separated list of
// LiveReloadableKeys() for catalog descriptions and operator messages.
func LiveReloadableSummary() string {
	return strings.Join(LiveReloadableKeys(), ", ")
}

func inferFieldType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "bool"
	case reflect.Int:
		return "int"
	case reflect.Slice:
		return "string_list"
	case reflect.Pointer:
		if t.Elem().Kind() == reflect.Bool {
			return "tri_bool"
		}
	}
	return "string"
}

func extractFieldValue(v reflect.Value) any {
	switch v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Int:
		return int(v.Int())
	case reflect.Bool:
		return v.Bool()
	case reflect.Slice:
		if v.IsNil() {
			return []string{}
		}
		out := make([]string, v.Len())
		for i := 0; i < v.Len(); i++ {
			out[i] = v.Index(i).String()
		}
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		if v.Elem().Kind() == reflect.Bool {
			return v.Elem().Bool()
		}
	}
	return nil
}

// ConfigMap returns a map of TOML key -> value for all 40 TOML-backed fields of cfg.
func ConfigMap(cfg Config) map[string]any {
	rt := reflect.TypeOf(cfg)
	rv := reflect.ValueOf(cfg)
	out := make(map[string]any, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		key, _, _ := strings.Cut(rt.Field(i).Tag.Get("toml"), ",")
		if key == "" || key == "-" {
			continue
		}
		out[key] = extractFieldValue(rv.Field(i))
	}
	return out
}

// FileRevision computes a stable content revision tag for configPath ("absent" if missing).
func FileRevision(configPath string) (string, bool, error) {
	if strings.TrimSpace(configPath) == "" {
		return "absent", false, nil
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "absent", false, nil
		}
		return "", false, err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12]), true, nil
}

// Provenance captures effective vs persisted config and per-key override origins.
type Provenance struct {
	ConfigPath   string                 `json:"config_path"`
	FileExists   bool                   `json:"file_exists"`
	Revision     string                 `json:"revision"`
	Default      Config                 `json:"-"`
	Persisted    Config                 `json:"-"`
	Effective    Config                 `json:"-"`
	FileDefined  map[string]bool        `json:"file_defined"`
	EnvOverrides map[string]string      `json:"env_overrides"` // key -> ENV_VAR name
	CLIOverrides map[string]CLIOverride `json:"cli_overrides"`
}

// LoadWithProvenance reads config.toml (if present), applies env and optional CLI overrides,
// and returns full per-key provenance without mutating disk state.
func LoadWithProvenance(workspace, configPath string, env func(string) string, cliOverrides map[string]CLIOverride) (Provenance, error) {
	if env == nil {
		env = func(string) string { return "" }
	}
	defCfg := Default()
	envWorkspace := env(EnvPrefix + "WORKSPACE_ROOT")
	root := workspace
	if root == "" {
		root = envWorkspace
	}
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return Provenance{}, err
		}
		root = defaultWorkspace(cwd)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return Provenance{}, err
	}
	defCfg.WorkspaceRoot = root
	if configPath == "" {
		configPath = filepath.Join(root, ".harness", "config.toml")
	}

	persisted := defCfg
	fileDefined := make(map[string]bool)
	rev, exists, revErr := FileRevision(configPath)
	if revErr != nil {
		return Provenance{}, fmt.Errorf("read config: %w", revErr)
	}
	if exists {
		md, err := toml.DecodeFile(configPath, &persisted)
		if err != nil {
			return Provenance{}, fmt.Errorf("read config: %w", err)
		}
		if undecoded := md.Undecoded(); len(undecoded) > 0 {
			keys := make([]string, len(undecoded))
			for i, k := range undecoded {
				keys[i] = k.String()
			}
			return Provenance{}, fmt.Errorf("read config: unknown key(s): %s", strings.Join(keys, ", "))
		}
		for _, k := range md.Keys() {
			if len(k) == 1 {
				fileDefined[k[0]] = true
			}
		}
	}

	effective := persisted
	envOverrides := make(map[string]string)
	if err := applyConfigEnvTracked(&effective, env, envOverrides); err != nil {
		return Provenance{}, err
	}
	if workspace != "" || envWorkspace != "" {
		effective.WorkspaceRoot = root
	} else if !filepath.IsAbs(effective.WorkspaceRoot) {
		effective.WorkspaceRoot = filepath.Join(root, effective.WorkspaceRoot)
	}
	if resolved, err := filepath.EvalSymlinks(effective.WorkspaceRoot); err == nil {
		effective.WorkspaceRoot = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		return Provenance{}, err
	}

	cliCopy := make(map[string]CLIOverride, len(cliOverrides))
	for k, ov := range cliOverrides {
		cliCopy[k] = ov
		_ = setFieldValue(&effective, k, ov.Value)
	}

	return Provenance{
		ConfigPath:   configPath,
		FileExists:   exists,
		Revision:     rev,
		Default:      defCfg,
		Persisted:    persisted,
		Effective:    effective,
		FileDefined:  fileDefined,
		EnvOverrides: envOverrides,
		CLIOverrides: cliCopy,
	}, nil
}

func applyConfigEnvTracked(cfg *Config, env func(string) string, tracked map[string]string) error {
	fields := reflect.ValueOf(cfg).Elem()
	for i := 0; i < fields.NumField(); i++ {
		name, _, _ := strings.Cut(fields.Type().Field(i).Tag.Get("toml"), ",")
		if name == "" || name == "-" {
			continue
		}
		key := EnvPrefix + strings.ToUpper(name)
		raw := env(key)
		if raw == "" {
			continue
		}
		field := fields.Field(i)
		switch field.Kind() {
		case reflect.String:
			field.SetString(raw)
			tracked[name] = key
		case reflect.Slice:
			if strings.TrimSpace(raw) == "" {
				continue
			}
			parts := strings.Split(raw, ",")
			values := make([]string, 0, len(parts))
			for _, part := range parts {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					values = append(values, trimmed)
				}
			}
			if len(values) == 0 {
				continue
			}
			field.Set(reflect.ValueOf(values))
			tracked[name] = key
		case reflect.Int:
			value, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil {
				return fmt.Errorf("%s must be an integer", key)
			}
			field.SetInt(int64(value))
			tracked[name] = key
		case reflect.Bool:
			v, ok := parseEnvBool(raw)
			if !ok {
				return fmt.Errorf("%s must be a boolean", key)
			}
			field.SetBool(v)
			tracked[name] = key
		case reflect.Pointer:
			if field.Type().Elem().Kind() == reflect.Bool {
				v, ok := parseEnvBool(raw)
				if !ok {
					return fmt.Errorf("%s must be a boolean", key)
				}
				field.Set(reflect.ValueOf(&v))
				tracked[name] = key
			}
		}
	}
	return applyTrustedProxyTokenEnv(cfg, env)
}

// FieldView combines canonical schema metadata with current runtime/persisted values and provenance.
type FieldView struct {
	FieldSpec
	PersistedValue     any         `json:"persisted_value"`
	EffectiveValue     any         `json:"effective_value"`
	Source             ValueSource `json:"source"`
	InFile             bool        `json:"in_file"`
	OverriddenByEnv    bool        `json:"overridden_by_env,omitempty"`
	OverriddenByCLI    bool        `json:"overridden_by_cli,omitempty"`
	CLIFlag            string      `json:"cli_flag,omitempty"`
	DiffersFromDefault bool        `json:"differs_from_default,omitempty"`
	PendingRestart     bool        `json:"pending_restart,omitempty"`
}

// SettingsSnapshot is the structured payload served to the Control Center Settings page.
type SettingsSnapshot struct {
	ConfigPath         string         `json:"config_path"`
	FileExists         bool           `json:"file_exists"`
	Revision           string         `json:"revision"`
	Groups             []GroupSpec    `json:"groups"`
	Fields             []FieldView    `json:"fields"`
	KeyCount           int            `json:"key_count"`
	PendingRestartKeys []string       `json:"pending_restart_keys,omitempty"`
	LaunchScope        map[string]any `json:"launch_scope,omitempty"`
}

// BuildSnapshot constructs a SettingsSnapshot comparing persisted, live effective, and default values.
func BuildSnapshot(prov Provenance, liveEffective Config, launchScope map[string]any) SettingsSnapshot {
	defMap := ConfigMap(prov.Default)
	persMap := ConfigMap(prov.Persisted)
	liveMap := ConfigMap(liveEffective)
	specs := Schema()
	fields := make([]FieldView, 0, len(specs))
	var pendingRestart []string
	desktopUnused := !liveEffective.IsHostMode() || (liveEffective.DisableDesktop && prov.Persisted.DisableDesktop)
	visibleGroups := make(map[string]bool, len(SettingsGroups))

	for _, spec := range specs {
		defVal := defMap[spec.Key]
		persVal := persMap[spec.Key]
		effVal := liveMap[spec.Key]

		source := SourceDefault
		if prov.FileDefined[spec.Key] {
			source = SourceFile
		}
		_, envOverridden := prov.EnvOverrides[spec.Key]
		if envOverridden {
			source = SourceEnv
		}
		cliOv, cliOverridden := prov.CLIOverrides[spec.Key]
		if cliOverridden {
			source = SourceCLI
		}

		// Hide the 6 legacy desktop/CUA keys when desktop mode is unused and the key is not overridden or customized.
		if desktopUnused && spec.Group == "desktop" && spec.Deprecated &&
			!envOverridden && !cliOverridden && valuesEqual(effVal, defVal) && valuesEqual(persVal, defVal) {
			continue
		}

		// A key has a pending restart when persisted != live effective AND it is not masked by env/CLI.
		pending := !spec.LiveReloadable && !envOverridden && !cliOverridden && !valuesEqual(persVal, effVal)
		if pending {
			pendingRestart = append(pendingRestart, spec.Key)
		}

		visibleGroups[spec.Group] = true
		fields = append(fields, FieldView{
			FieldSpec:          spec,
			PersistedValue:     persVal,
			EffectiveValue:     effVal,
			Source:             source,
			InFile:             prov.FileDefined[spec.Key],
			OverriddenByEnv:    envOverridden,
			OverriddenByCLI:    cliOverridden,
			CLIFlag:            cliOv.Flag,
			DiffersFromDefault: !valuesEqual(effVal, defVal),
			PendingRestart:     pending,
		})
	}

	groups := make([]GroupSpec, 0, len(SettingsGroups))
	for _, g := range SettingsGroups {
		if visibleGroups[g.ID] {
			groups = append(groups, g)
		}
	}

	return SettingsSnapshot{
		ConfigPath:         prov.ConfigPath,
		FileExists:         prov.FileExists,
		Revision:           prov.Revision,
		Groups:             groups,
		Fields:             fields,
		KeyCount:           len(fields),
		PendingRestartKeys: pendingRestart,
		LaunchScope:        launchScope,
	}
}

// ValidationResult reports per-field and cross-field validation errors.
type ValidationResult struct {
	Valid       bool              `json:"valid"`
	FieldErrors map[string]string `json:"field_errors,omitempty"`
	CrossErrors []string          `json:"cross_errors,omitempty"`
}

// Error returns a concise error string if validation failed, or nil if valid.
func (v ValidationResult) Error() error {
	if v.Valid {
		return nil
	}
	var parts []string
	keys := make([]string, 0, len(v.FieldErrors))
	for k := range v.FieldErrors {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s: %s", k, v.FieldErrors[k]))
	}
	parts = append(parts, v.CrossErrors...)
	return errors.New(strings.Join(parts, "; "))
}

// ValidateDetailed checks every configuration invariant and returns structured per-field errors.
func (cfg Config) ValidateDetailed() ValidationResult {
	res := ValidationResult{
		Valid:       true,
		FieldErrors: make(map[string]string),
	}
	addField := func(key, msg string) {
		res.Valid = false
		res.FieldErrors[key] = msg
	}
	addCross := func(msg string) {
		res.Valid = false
		res.CrossErrors = append(res.CrossErrors, msg)
	}

	if strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		addField("workspace_root", "must not be empty")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		addField("port", "must be between 1 and 65535")
	}
	if cfg.DashboardPort < 0 || cfg.DashboardPort > 65535 {
		addField("dashboard_port", "must be between 0 and 65535")
	}
	if cfg.Host == "" || (net.ParseIP(cfg.Host) == nil && strings.ContainsAny(cfg.Host, ":/\\[] \t\r\n")) {
		addField("host", "must be a valid hostname or IP address")
	}
	if cfg.TrustCloudflare && cfg.Host != "" && !IsLoopback(cfg.Host) {
		addCross("trust_cloudflare requires a loopback gateway host (127.0.0.1, ::1, or localhost)")
	}
	public, err := url.Parse(cfg.PublicURL)
	if err != nil || public.Hostname() == "" || public.User != nil || public.RawQuery != "" || public.ForceQuery || public.Fragment != "" ||
		(public.Path != "" && public.Path != "/") || (public.Scheme != "https" && !(public.Scheme == "http" && IsLoopback(public.Hostname()))) {
		addField("public_url", "must be an HTTPS origin or a loopback HTTP origin without path, query, or fragment")
	}
	for _, uri := range cfg.StaticRedirectURIs {
		u, uErr := url.Parse(uri)
		if uErr != nil || u == nil {
			addField("static_redirect_uris", fmt.Sprintf("invalid redirect URI %q", uri))
			break
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme == "" || u.Opaque != "" || u.Host == "" || scheme == "javascript" || scheme == "data" {
			addField("static_redirect_uris", fmt.Sprintf("invalid redirect URI %q", uri))
			break
		}
	}
	if cfg.ToolMode != "compact" && cfg.ToolMode != "legacy" && cfg.ToolMode != "antigravity" {
		addField("tool_mode", "must be compact, legacy, or antigravity")
	}
	if cfg.ToolProfile != "" && cfg.ToolProfile != "lean" && cfg.ToolProfile != "standard" && cfg.ToolProfile != "full" {
		addField("tool_profile", "must be lean, standard, or full")
	}
	if !cfg.ExecutionMode.Valid() {
		addField("execution_mode", "must be sandbox or host")
	}
	if cfg.DefaultTimeoutSec < 1 || cfg.DefaultTimeoutSec > 86400 {
		addField("default_timeout_sec", "must be between 1 and 86400 seconds")
	}
	if cfg.MaxTimeoutSec < 1 || cfg.MaxTimeoutSec > 604800 {
		addField("max_timeout_sec", "must be between 1 and 604800 seconds")
	} else if cfg.DefaultTimeoutSec >= 1 && cfg.MaxTimeoutSec < cfg.DefaultTimeoutSec {
		addCross("max_timeout_sec must be greater than or equal to default_timeout_sec")
	}
	if cfg.MaxOutputChars < 1 {
		addField("max_output_chars", "must be at least 1")
	}
	if cfg.AuditMaxBytes < 1 {
		addField("audit_max_bytes", "must be at least 1 byte")
	}
	if cfg.MaxRunningJobs < 0 || cfg.MaxRunningJobs > 256 {
		addField("max_running_jobs", "must be between 0 and 256")
	}
	if cfg.MaxQueuedJobs < 0 || cfg.MaxQueuedJobs > 4096 {
		addField("max_queued_jobs", "must be between 0 and 4096")
	}
	for _, root := range cfg.RepositoryRoots {
		if !filepath.IsLocal(root) {
			addField("repository_roots", fmt.Sprintf("entry %q must be workspace-relative", root))
			break
		}
	}
	if cfg.CuaImageMode != "multimodal" && cfg.CuaImageMode != "text_only" {
		addField("cua_image_mode", "must be multimodal or text_only")
	}
	if cfg.CuaJPEGQuality < 1 || cfg.CuaJPEGQuality > 100 {
		addField("cua_jpeg_quality", "must be between 1 and 100")
	}
	if cfg.CuaMaxImageWidth < 1 || cfg.CuaMaxImageWidth > 7680 {
		addField("cua_max_image_width", "must be between 1 and 7680 pixels")
	}
	if cfg.CDPURL != "" {
		if err := cdp.ValidateLoopbackURL(cfg.CDPURL); err != nil {
			addField("cdp_url", err.Error())
		}
	}
	if cfg.TeamBoardMaxMessages < 50 || cfg.TeamBoardMaxMessages > 5000 {
		addField("team_board_max_messages", "must be between 50 and 5000")
	}
	if cfg.TeamBoardDefaultLeaseSec < 30 || cfg.TeamBoardDefaultLeaseSec > 86400 {
		addField("team_board_default_lease_sec", "must be between 30 and 86400 seconds")
	}
	if len(res.FieldErrors) == 0 {
		res.FieldErrors = nil
	}
	return res
}

// ChangeEntry describes a single configuration key modification.
type ChangeEntry struct {
	Key            string `json:"key"`
	Label          string `json:"label"`
	OldValue       any    `json:"old_value"`
	NewValue       any    `json:"new_value"`
	LiveReloadable bool   `json:"live_reloadable"`
	MaskedByEnv    bool   `json:"masked_by_env,omitempty"`
	MaskedByCLI    bool   `json:"masked_by_cli,omitempty"`
}

// PatchResult is returned by ApplyPatch (for both dry-run preview and atomic save).
type PatchResult struct {
	Valid           bool             `json:"valid"`
	Validation      ValidationResult `json:"validation"`
	Changes         []ChangeEntry    `json:"changes"`
	LiveChanged     []string         `json:"live_changed,omitempty"`
	RestartRequired []string         `json:"restart_required,omitempty"`
	NewRevision     string           `json:"new_revision,omitempty"`
	Persisted       Config           `json:"-"`
	Effective       Config           `json:"-"`
}

// ApplyPatch validates and optionally persists a partial map of TOML key updates onto configPath.
// It preserves existing file permissions, enforces revision conflict detection when expectedRevision
// is non-empty, and never inadvertently writes environment or CLI overrides into config.toml.
func ApplyPatch(workspace, configPath, expectedRevision string, patch map[string]any, env func(string) string, cliOverrides map[string]CLIOverride, dryRun bool) (PatchResult, error) {
	prov, err := LoadWithProvenance(workspace, configPath, env, cliOverrides)
	if err != nil {
		return PatchResult{}, err
	}
	if expectedRevision != "" && prov.Revision != expectedRevision {
		return PatchResult{}, ErrRevisionConflict
	}

	schema := SchemaByKey()
	nextPersisted := prov.Persisted
	fieldErrs := make(map[string]string)

	for key, raw := range patch {
		spec, ok := schema[key]
		if !ok {
			fieldErrs[key] = "unknown configuration key"
			continue
		}
		if spec.ReadOnly {
			curVal := ConfigMap(prov.Persisted)[key]
			if !valuesEqual(curVal, raw) {
				fieldErrs[key] = "deprecated read-only field cannot be modified"
			}
			continue
		}
		if err := setFieldValue(&nextPersisted, key, raw); err != nil {
			fieldErrs[key] = err.Error()
		}
	}

	valRes := nextPersisted.ValidateDetailed()
	for k, msg := range fieldErrs {
		valRes.Valid = false
		if valRes.FieldErrors == nil {
			valRes.FieldErrors = make(map[string]string)
		}
		valRes.FieldErrors[k] = msg
	}

	// Compute effective config with env + CLI overrides applied on top of nextPersisted.
	nextEffective := nextPersisted
	if env != nil {
		if envErr := applyConfigEnv(&nextEffective, env); envErr != nil {
			valRes.Valid = false
			valRes.CrossErrors = append(valRes.CrossErrors, envErr.Error())
		}
	}
	for k, ov := range cliOverrides {
		_ = setFieldValue(&nextEffective, k, ov.Value)
	}
	if effVal := nextEffective.ValidateDetailed(); !effVal.Valid {
		valRes.Valid = false
		for k, msg := range effVal.FieldErrors {
			if valRes.FieldErrors == nil {
				valRes.FieldErrors = make(map[string]string)
			}
			if _, exists := valRes.FieldErrors[k]; !exists {
				valRes.FieldErrors[k] = msg
			}
		}
		valRes.CrossErrors = append(valRes.CrossErrors, effVal.CrossErrors...)
	}

	oldMap := ConfigMap(prov.Persisted)
	newMap := ConfigMap(nextPersisted)
	var changes []ChangeEntry
	var liveChanged, restartReq []string
	for _, spec := range Schema() {
		oldV, newV := oldMap[spec.Key], newMap[spec.Key]
		if valuesEqual(oldV, newV) {
			continue
		}
		_, envMasked := prov.EnvOverrides[spec.Key]
		_, cliMasked := prov.CLIOverrides[spec.Key]
		isLive := spec.LiveReloadable
		// Empty cdp_url cannot be cleared live via cdp.SetURL (only nonempty loopback applies live).
		if spec.Key == "cdp_url" {
			if s, _ := newV.(string); strings.TrimSpace(s) == "" {
				isLive = false
			}
		}
		changes = append(changes, ChangeEntry{
			Key:            spec.Key,
			Label:          spec.Label,
			OldValue:       oldV,
			NewValue:       newV,
			LiveReloadable: isLive,
			MaskedByEnv:    envMasked,
			MaskedByCLI:    cliMasked,
		})
		if isLive && !envMasked && !cliMasked {
			liveChanged = append(liveChanged, spec.Key)
		} else if !envMasked && !cliMasked {
			restartReq = append(restartReq, spec.Key)
		}
	}

	res := PatchResult{
		Valid:           valRes.Valid,
		Validation:      valRes,
		Changes:         changes,
		LiveChanged:     liveChanged,
		RestartRequired: restartReq,
		NewRevision:     prov.Revision,
		Persisted:       nextPersisted,
		Effective:       nextEffective,
	}
	if !valRes.Valid || dryRun {
		return res, nil
	}
	if err := WritePreservingMode(nextPersisted, prov.ConfigPath); err != nil {
		return res, err
	}
	newRev, _, _ := FileRevision(prov.ConfigPath)
	res.NewRevision = newRev
	return res, nil
}

// WritePreservingMode atomically writes cfg to path while preserving existing file mode (default 0600).
func WritePreservingMode(cfg Config, path string) error {
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return err
	}
	tmpName := file.Name()
	defer os.Remove(tmpName)
	if _, err := file.Write(buf.Bytes()); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return safefs.SyncDir(filepath.Dir(path))
}

func setFieldValue(cfg *Config, key string, raw any) error {
	v := reflect.ValueOf(cfg).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("toml"), ",")
		if name != key {
			continue
		}
		field := v.Field(i)
		switch field.Kind() {
		case reflect.String:
			if raw == nil {
				field.SetString("")
				return nil
			}
			s, ok := raw.(string)
			if !ok {
				return errors.New("must be a string")
			}
			field.SetString(strings.TrimSpace(s))
			return nil
		case reflect.Int:
			n, ok := coerceInt(raw)
			if !ok {
				return errors.New("must be an integer")
			}
			field.SetInt(int64(n))
			return nil
		case reflect.Bool:
			b, ok := coerceBool(raw)
			if !ok {
				return errors.New("must be a boolean")
			}
			field.SetBool(b)
			return nil
		case reflect.Pointer:
			if field.Type().Elem().Kind() == reflect.Bool {
				if raw == nil {
					field.Set(reflect.Zero(field.Type()))
					return nil
				}
				if s, ok := raw.(string); ok {
					trimmed := strings.ToLower(strings.TrimSpace(s))
					if trimmed == "" || trimmed == "unset" || trimmed == "default" || trimmed == "null" {
						field.Set(reflect.Zero(field.Type()))
						return nil
					}
				}
				b, ok := coerceBool(raw)
				if !ok {
					return errors.New("must be unset, true, or false")
				}
				field.Set(reflect.ValueOf(&b))
				return nil
			}
		case reflect.Slice:
			list, ok := coerceStringList(raw)
			if !ok {
				return errors.New("must be a list of strings")
			}
			if len(list) == 0 {
				field.Set(reflect.Zero(field.Type()))
			} else {
				field.Set(reflect.ValueOf(list))
			}
			return nil
		}
	}
	return fmt.Errorf("unknown configuration key %q", key)
}

func coerceInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil && f == float64(int(f)) {
			return int(f), true
		}
		return 0, false
	case float64:
		if v != float64(int(v)) {
			return 0, false
		}
		return int(v), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	default:
		return 0, false
	}
}

func coerceBool(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case string:
		return parseEnvBool(v)
	default:
		return false, false
	}
}

func coerceStringList(raw any) ([]string, bool) {
	if raw == nil {
		return nil, true
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out, true
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, true
	case string:
		var out []string
		for _, line := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == ',' }) {
			if t := strings.TrimSpace(line); t != "" {
				out = append(out, t)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	switch av := a.(type) {
	case []string:
		bv, ok := b.([]string)
		if !ok {
			return false
		}
		return slices.Equal(av, bv)
	default:
		return reflect.DeepEqual(a, b)
	}
}
