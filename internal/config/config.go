// Package config loads, validates, and persists Gemini Harness configuration.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/cdp"
)

// EnvPrefix is the environment variable prefix for configuration overrides.
const EnvPrefix = "GEMINI_HARNESS_"

// ExecutionMode controls whether tools run inside the Bubblewrap sandbox or directly on the host.
type ExecutionMode string

const (
	// ModeSandbox isolates execution inside Bubblewrap and confines file paths to the workspace.
	ModeSandbox ExecutionMode = "sandbox"
	// ModeHost runs commands directly on the host and allows paths outside the workspace.
	ModeHost ExecutionMode = "host"
)

// Normalize returns ModeSandbox when m is empty, otherwise m.
func (m ExecutionMode) Normalize() ExecutionMode {
	if m == "" {
		return ModeSandbox
	}
	return m
}

// IsHost reports whether m selects direct host execution.
func (m ExecutionMode) IsHost() bool {
	return m == ModeHost
}

// Valid reports whether m is empty, ModeSandbox, or ModeHost.
func (m ExecutionMode) Valid() bool {
	return m == "" || m == ModeSandbox || m == ModeHost
}

// Config holds the runtime, gateway, sandbox, and subsystem configuration.
type Config struct {
	WorkspaceRoot          string        `toml:"workspace_root"`
	Host                   string        `toml:"host"`
	Port                   int           `toml:"port"`
	PublicURL              string        `toml:"public_url"`
	StaticRedirectURIs     []string      `toml:"static_redirect_uris,omitempty"`
	TrustCloudflare        bool          `toml:"trust_cloudflare"`
	TunnelName             string        `toml:"tunnel_name"`
	DashboardPort          int           `toml:"dashboard_port"`
	ToolMode               string        `toml:"tool_mode"`
	StructuredOutput       bool          `toml:"structured_output"`
	ExecutionMode          ExecutionMode `toml:"execution_mode,omitempty"`
	DefaultTimeoutSec      int           `toml:"default_timeout_sec"`
	MaxTimeoutSec          int           `toml:"max_timeout_sec"`
	MemoryMax              string        `toml:"memory_max"`
	TmpSize                string        `toml:"tmp_size,omitempty"`
	TmpHostPath            string        `toml:"tmp_host_path,omitempty"`
	CPUQuota               string        `toml:"cpu_quota"`
	TasksMax               int           `toml:"tasks_max"`
	RequireAggregateLimits bool          `toml:"require_aggregate_limits"`
	RepositoryRoots        []string      `toml:"repository_roots,omitempty"`
	MaxOutputChars         int           `toml:"max_output_chars"`
	AllowGPU               bool          `toml:"allow_gpu"`
	AllowNetwork           bool          `toml:"allow_network"`
	AllowGit               bool          `toml:"allow_git"`
	DisableDesktop         bool          `toml:"disable_desktop,omitempty"`
	EnableWorkflowV2       *bool         `toml:"enable_workflow_v2,omitempty"`
	EnablePiExtensions     bool          `toml:"enable_pi_extensions,omitempty"`
	PiExtensionPaths       []string      `toml:"pi_extension_paths,omitempty"`
	DesktopDisplay         string        `toml:"desktop_display"`
	DesktopResolution      string        `toml:"desktop_resolution"`
	CuaImageMode           string        `toml:"cua_image_mode"`
	CuaJPEGQuality         int           `toml:"cua_jpeg_quality"`
	CuaMaxImageWidth       int           `toml:"cua_max_image_width"`
	CuaSocketPath          string        `toml:"cua_socket_path,omitempty"`
	CDPURL                 string        `toml:"cdp_url,omitempty"`
	AuditMaxBytes          int           `toml:"audit_max_bytes"`
	MaxRunningJobs         int           `toml:"max_running_jobs,omitempty"`
	MaxQueuedJobs          int           `toml:"max_queued_jobs,omitempty"`
	UnixSocket             string        `toml:"-"`
	TrustedProxy           bool          `toml:"-"`
}

// Default returns the baseline configuration with safe sandbox defaults.
func Default() Config {
	return Config{
		Host: "127.0.0.1", Port: 8765, PublicURL: "https://mcp.example.com", TunnelName: "gemini-mcp",
		DashboardPort: 8766, ToolMode: "compact", ExecutionMode: ModeSandbox, DefaultTimeoutSec: 60, MaxTimeoutSec: 1800,
		MemoryMax: "8G", TmpSize: "1G", CPUQuota: "800%", TasksMax: 512, MaxOutputChars: 12000, AllowGPU: true,
		DesktopDisplay: ":99", DesktopResolution: "1280x800", CuaImageMode: "multimodal",
		CuaJPEGQuality: 75, CuaMaxImageWidth: 1280, CDPURL: "http://127.0.0.1:9222", AuditMaxBytes: 10 << 20,
		MaxRunningJobs: 16, MaxQueuedJobs: 64,
	}
}

// Load reads configuration from TOML (if present), applies environment overrides, and validates it.
func Load(workspace, configPath string, env func(string) string) (Config, string, error) {
	if env == nil {
		env = func(string) string { return "" }
	}
	cfg := Default()
	envWorkspace := env(EnvPrefix + "WORKSPACE_ROOT")
	root := workspace
	if root == "" {
		root = envWorkspace
	}
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return cfg, "", err
		}
		root = defaultWorkspace(cwd)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return cfg, "", err
	}
	cfg.WorkspaceRoot = root
	if configPath == "" {
		configPath = filepath.Join(root, ".harness", "config.toml")
	}
	md, err := toml.DecodeFile(configPath, &cfg)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, configPath, fmt.Errorf("read config: %w", err)
	}
	if err == nil {
		if undecoded := md.Undecoded(); len(undecoded) > 0 {
			keys := make([]string, len(undecoded))
			for i, k := range undecoded {
				keys[i] = k.String()
			}
			return cfg, configPath, fmt.Errorf("read config: unknown key(s): %s", strings.Join(keys, ", "))
		}
	}
	if err := applyConfigEnv(&cfg, env); err != nil {
		return cfg, configPath, err
	}
	if workspace != "" || envWorkspace != "" {
		cfg.WorkspaceRoot = root
	} else if !filepath.IsAbs(cfg.WorkspaceRoot) {
		cfg.WorkspaceRoot = filepath.Join(root, cfg.WorkspaceRoot)
	}
	if resolved, err := filepath.EvalSymlinks(cfg.WorkspaceRoot); err == nil {
		cfg.WorkspaceRoot = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		return cfg, configPath, err
	}
	if err := cfg.Validate(); err != nil {
		return cfg, configPath, err
	}
	return cfg, configPath, nil
}

func defaultWorkspace(cwd string) string {
	for path := cwd; ; path = filepath.Dir(path) {
		for _, marker := range []string{filepath.Join(".harness", "config.toml"), ".git"} {
			if _, err := os.Stat(filepath.Join(path, marker)); err == nil {
				return path
			}
		}
		if filepath.Dir(path) == path {
			return cwd
		}
	}
}

func applyConfigEnv(cfg *Config, env func(string) string) error {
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
		case reflect.Int:
			value, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil {
				return fmt.Errorf("%s must be an integer", key)
			}
			field.SetInt(int64(value))
		case reflect.Bool:
			v, ok := parseEnvBool(raw)
			if !ok {
				return fmt.Errorf("%s must be a boolean", key)
			}
			field.SetBool(v)
		case reflect.Pointer:
			if field.Type().Elem().Kind() == reflect.Bool {
				v, ok := parseEnvBool(raw)
				if !ok {
					return fmt.Errorf("%s must be a boolean", key)
				}
				field.Set(reflect.ValueOf(&v))
			}
		}
	}
	return nil
}

func parseEnvBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// Validate verifies configuration invariants and network/path constraints.
func (cfg Config) Validate() error {
	if cfg.Port < 1 || cfg.Port > 65535 || cfg.DashboardPort < 0 || cfg.DashboardPort > 65535 {
		return errors.New("invalid gateway or dashboard port")
	}
	if cfg.Host == "" || (net.ParseIP(cfg.Host) == nil && strings.ContainsAny(cfg.Host, ":/\\[] \t\r\n")) {
		return errors.New("host must be a hostname or IP address")
	}
	public, err := url.Parse(cfg.PublicURL)
	if err != nil || public.Hostname() == "" || public.User != nil || public.RawQuery != "" || public.ForceQuery || public.Fragment != "" ||
		(public.Path != "" && public.Path != "/") || (public.Scheme != "https" && !(public.Scheme == "http" && IsLoopback(public.Hostname()))) {
		return errors.New("public_url must be an HTTPS origin or a loopback HTTP origin")
	}
	if cfg.ToolMode != "compact" && cfg.ToolMode != "legacy" && cfg.ToolMode != "antigravity" {
		return errors.New("tool_mode must be compact, legacy or antigravity")
	}
	if !cfg.ExecutionMode.Valid() {
		return errors.New("execution_mode must be sandbox or host")
	}
	if cfg.DefaultTimeoutSec < 1 || cfg.MaxTimeoutSec < cfg.DefaultTimeoutSec || cfg.TasksMax < 1 || cfg.MaxOutputChars < 1 || cfg.AuditMaxBytes < 1 {
		return errors.New("timeouts and runtime limits must be positive, and max_timeout_sec must cover default_timeout_sec")
	}
	for _, root := range cfg.RepositoryRoots {
		if !filepath.IsLocal(root) {
			return fmt.Errorf("repository_roots entry %q must be workspace-relative", root)
		}
	}
	if cfg.TmpHostPath != "" && !filepath.IsAbs(cfg.TmpHostPath) {
		return errors.New("tmp_host_path must be an absolute path")
	}
	if cfg.CuaImageMode != "multimodal" && cfg.CuaImageMode != "text_only" {
		return errors.New("cua_image_mode must be multimodal or text_only")
	}
	if cfg.CuaJPEGQuality < 1 || cfg.CuaJPEGQuality > 100 || cfg.CuaMaxImageWidth < 1 {
		return errors.New("invalid CUA JPEG quality or maximum width")
	}
	if cfg.CDPURL != "" {
		if err := cdp.ValidateLoopbackURL(cfg.CDPURL); err != nil {
			return err
		}
	}
	return nil
}

// IsLoopback reports whether host is localhost or a loopback IP address.
func IsLoopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// IsHostMode reports whether cfg configures direct host execution.
func (cfg Config) IsHostMode() bool {
	return cfg.ExecutionMode.IsHost()
}

// SocketPath returns the resolved Unix socket path for the CUA desktop driver.
func (cfg Config) SocketPath() string {
	if cfg.CuaSocketPath == "" || filepath.IsAbs(cfg.CuaSocketPath) {
		return cfg.CuaSocketPath
	}
	return filepath.Join(cfg.WorkspaceRoot, cfg.CuaSocketPath)
}

// WorkflowV2Enabled reports whether Quintet Workflow v2 operations are enabled.
func (cfg Config) WorkflowV2Enabled() bool {
	return cfg.EnableWorkflowV2 != nil && *cfg.EnableWorkflowV2
}

// AppStateDir returns the path to the harness runtime state directory.
func (cfg Config) AppStateDir() string {
	return filepath.Join(cfg.WorkspaceRoot, ".harness", "go-app")
}

// EnsureStateDir creates and secures the workspace .harness and go-app directories.
func EnsureStateDir(cfg Config) error {
	if err := os.MkdirAll(cfg.WorkspaceRoot, 0o755); err != nil {
		return err
	}
	parent := filepath.Dir(cfg.AppStateDir())
	if err := os.Mkdir(parent, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	if !parentInfo.IsDir() {
		return fmt.Errorf("%s must be a directory", parent)
	}
	path := cfg.AppStateDir()
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s must be a directory", path)
	}
	return os.Chmod(path, 0o700)
}

// Write encodes cfg to path as TOML atomically.
func Write(cfg Config, path string, overwrite bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := toml.NewEncoder(file).Encode(cfg)
	if err := errors.Join(encodeErr, file.Close()); err != nil {
		return err
	}
	if overwrite {
		return os.Rename(file.Name(), path)
	}
	if err := os.Link(file.Name(), path); !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}
