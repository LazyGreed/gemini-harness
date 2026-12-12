package piext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const maxCompatSourceBytes = 2 << 20

// CapabilityStatus classifies how a Pi package capability is handled by the harness.
type CapabilityStatus string

const (
	// CapabilitySupported indicates the harness implements this capability natively.
	CapabilitySupported CapabilityStatus = "supported"
	// CapabilityUnsupported indicates the harness does not support this capability and will reject it.
	CapabilityUnsupported CapabilityStatus = "unsupported"
	// CapabilityDegraded indicates the capability runs with reduced fidelity, warnings, or extra requirements.
	CapabilityDegraded CapabilityStatus = "degraded"
)

// CapabilityCheck records the compatibility verdict for a single package capability.
type CapabilityCheck struct {
	Category string           `json:"category"`
	Name     string           `json:"name"`
	Status   CapabilityStatus `json:"status"`
	Tier     int              `json:"tier,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

// CompatReport summarizes the static and manifest compatibility audit of a Pi package directory.
type CompatReport struct {
	PackageDir       string            `json:"package_dir"`
	PackageName      string            `json:"package_name,omitempty"`
	Version          string            `json:"version,omitempty"`
	Entrypoints      []string          `json:"entrypoints,omitempty"`
	Compatible       bool              `json:"compatible"`
	Category         PackageCategory   `json:"category,omitempty"`
	AutoSkipped      bool              `json:"auto_skipped,omitempty"`
	AutoSkipReason   string            `json:"auto_skip_reason,omitempty"`
	SupportedCount   int               `json:"supported_count"`
	DegradedCount    int               `json:"degraded_count"`
	UnsupportedCount int               `json:"unsupported_count"`
	Checks           []CapabilityCheck `json:"checks"`
}

// SupportedHooks lists the Tier 2 lifecycle and tool interception hooks supported by the harness.
var SupportedHooks = map[string]struct{}{
	"tool_execution_start":  {},
	"tool_call":             {},
	"tool_execution_update": {},
	"tool_result":           {},
	"tool_execution_end":    {},
	"session_start":         {},
	"session_shutdown":      {},
}

// SupportedRPCActions lists the extension-to-harness RPC actions implemented by Manager.HandleRPC.
var SupportedRPCActions = map[string]struct{}{
	"exec":     {},
	"fs_read":  {},
	"fs_write": {},
	"fs_list":  {},
	"notify":   {},
	"log":      {},
	"event":    {},
}

var unsupportedTier3Methods = []string{
	"registerTuiComponent",
	"registerComponent",
	"registerEntryRenderer",
	"registerMessageRenderer",
	"registerTheme",
	"registerWidget",
	"setEditorComponent",
	"registerProvider",
	"registerModel",
	"registerPanel",
	"registerCommandPalette",
}

var unsupportedUIMethods = []string{
	"ui.confirm",
	"ui.select",
	"ui.input",
	"ui.editor",
}

type compatManifest struct {
	Name         string            `json:"name"`
	Version      string            `json:"version"`
	Main         string            `json:"main"`
	Extensions   []string          `json:"extensions"`
	Gypfile      bool              `json:"gypfile"`
	Dependencies map[string]string `json:"dependencies"`
	Pi           struct {
		Extensions  []string     `json:"extensions"`
		Skills      []string     `json:"skills"`
		Hooks       []string     `json:"hooks"`
		Tools       []string     `json:"tools"`
		RPC         []string     `json:"rpc"`
		APIs        []string     `json:"apis"`
		Permissions *Permissions `json:"permissions"`
	} `json:"pi"`
}

var (
	reHookCall   = regexp.MustCompile(`(?:\bpi\.on|\bon)\s*\(\s*['"]([a-zA-Z0-9_.:-]+)['"]`)
	reRPCCall    = regexp.MustCompile(`\brpc\s*\(\s*['"]([a-zA-Z0-9_.:-]+)['"]`)
	reImportSpec = regexp.MustCompile(`(?:\bfrom\s*|\brequire\s*\(\s*|\bimport\s*\(\s*)['"]([^'"]+)['"]`)
	reExecCall   = regexp.MustCompile(`(?:\bpi\.exec|\bexec)\s*\(`)
	reEventCall  = regexp.MustCompile(`\bevents\.(?:on|once|off|emit)\s*\(`)
)

// VerifyPackageCompat inspects a Pi package directory's manifest, entrypoints,
// permissions, and requested APIs against the harness's supported runtime
// capabilities, returning an explicit report of every supported, degraded, and
// unsupported capability.
func VerifyPackageCompat(ctx context.Context, pkgDir string) (*CompatReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("piext compat: %w", err)
	}
	trimmed := strings.TrimSpace(pkgDir)
	if trimmed == "" {
		return nil, errors.New("piext compat: package directory is required")
	}
	absDir, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("piext compat: resolve path: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("piext compat: stat package dir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("piext compat: %q is not a directory", absDir)
	}

	report := &CompatReport{
		PackageDir:  absDir,
		PackageName: sanitizeName(filepath.Base(absDir)),
	}
	acc := newCheckAccumulator()

	manifestPath := filepath.Join(absDir, "package.json")
	var manifest compatManifest
	hasManifest := false
	if fi, statErr := os.Stat(manifestPath); statErr == nil && fi.Mode().IsRegular() {
		if fi.Size() > maxManifestBytes {
			acc.add(CapabilityCheck{
				Category: "manifest",
				Name:     "package.json",
				Status:   CapabilityUnsupported,
				Reason:   fmt.Sprintf("manifest exceeds size limit (%d bytes)", maxManifestBytes),
			})
		} else {
			data, readErr := safefs.ReadFileNoFollow(manifestPath, maxManifestBytes)
			if readErr != nil {
				return nil, fmt.Errorf("piext compat: read manifest: %w", readErr)
			}
			if err := json.Unmarshal(data, &manifest); err != nil {
				acc.add(CapabilityCheck{
					Category: "manifest",
					Name:     "package.json",
					Status:   CapabilityUnsupported,
					Reason:   fmt.Sprintf("invalid JSON manifest: %v", err),
				})
			} else {
				hasManifest = true
				if strings.TrimSpace(manifest.Name) != "" {
					report.PackageName = strings.TrimSpace(manifest.Name)
				}
				report.Version = strings.TrimSpace(manifest.Version)
				acc.add(CapabilityCheck{
					Category: "manifest",
					Name:     "package.json",
					Status:   CapabilitySupported,
					Tier:     1,
					Reason:   "valid package manifest",
				})
			}
		}
	} else {
		acc.add(CapabilityCheck{
			Category: "manifest",
			Name:     "package.json",
			Status:   CapabilityDegraded,
			Reason:   "no package.json manifest; scanning directory for standalone extension files",
		})
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("piext compat: %w", err)
	}

	var perms *Permissions
	if hasManifest {
		perms = manifest.Pi.Permissions
		inspectManifestDeclarations(&manifest, acc)
	}

	entrypoints := collectCompatEntrypoints(absDir, hasManifest, &manifest, acc)
	report.Entrypoints = entrypoints

	for _, entry := range entrypoints {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("piext compat: %w", err)
		}
		inspectEntrypointFile(absDir, entry, perms, acc)
	}

	cls := ClassifyPackageDir(absDir)
	report.Category = cls.Category
	if cls.AutoSkip {
		report.AutoSkipped = true
		report.AutoSkipReason = cls.Reason
		acc.add(CapabilityCheck{
			Category: "policy",
			Name:     string(cls.Category),
			Status:   CapabilityUnsupported,
			Tier:     3,
			Reason:   cls.Reason,
		})
	}

	report.Checks = acc.sorted()
	for _, check := range report.Checks {
		switch check.Status {
		case CapabilitySupported:
			report.SupportedCount++
		case CapabilityDegraded:
			report.DegradedCount++
		case CapabilityUnsupported:
			report.UnsupportedCount++
		}
	}
	report.Compatible = report.UnsupportedCount == 0 && len(report.Entrypoints) > 0 && !report.AutoSkipped
	return report, nil
}

func inspectManifestDeclarations(manifest *compatManifest, acc *checkAccumulator) {
	if manifest.Gypfile {
		acc.add(CapabilityCheck{
			Category: "runtime",
			Name:     "native-addon",
			Status:   CapabilityDegraded,
			Reason:   "package declares gypfile native addon; requires host Node/Bun ABI compatibility",
		})
	}
	for dep := range manifest.Dependencies {
		if dep == "node-gyp" || dep == "bindings" || dep == "prebuild-install" {
			acc.add(CapabilityCheck{
				Category: "runtime",
				Name:     "native-addon:" + dep,
				Status:   CapabilityDegraded,
				Reason:   "native addon loader dependency requires host ABI match",
			})
		}
	}
	if manifest.Pi.Permissions != nil {
		p := manifest.Pi.Permissions
		if p.FS {
			acc.add(CapabilityCheck{
				Category: "permission",
				Name:     "fs",
				Status:   CapabilitySupported,
				Tier:     1,
				Reason:   "workspace filesystem access confined via safefs",
			})
		}
		if p.Exec {
			acc.add(CapabilityCheck{
				Category: "permission",
				Name:     "exec",
				Status:   CapabilitySupported,
				Tier:     1,
				Reason:   "native Linux process-group exec with scoped environment",
			})
		}
		if p.ToolOverride {
			acc.add(CapabilityCheck{
				Category: "permission",
				Name:     "tool_override",
				Status:   CapabilitySupported,
				Tier:     2,
				Reason:   "Tier 2 tool_call and tool_result interception supported",
			})
		}
		if p.Network {
			acc.add(CapabilityCheck{
				Category: "permission",
				Name:     "network",
				Status:   CapabilityDegraded,
				Reason:   "network permission is denied by default unless granted by harness PermissionOverrides",
			})
		}
	}
	for _, skill := range manifest.Pi.Skills {
		if strings.TrimSpace(skill) != "" {
			acc.add(CapabilityCheck{
				Category: "skill",
				Name:     strings.TrimSpace(skill),
				Status:   CapabilitySupported,
				Tier:     1,
				Reason:   "Pi skill discovery supported",
			})
		}
	}
	for _, hook := range manifest.Pi.Hooks {
		classifyHook(strings.TrimSpace(hook), acc)
	}
	for _, tool := range manifest.Pi.Tools {
		if strings.TrimSpace(tool) != "" {
			acc.add(CapabilityCheck{
				Category: "tool",
				Name:     strings.TrimSpace(tool),
				Status:   CapabilitySupported,
				Tier:     1,
				Reason:   "Tier 1 custom tool registration supported",
			})
		}
	}
	for _, action := range manifest.Pi.RPC {
		classifyRPCAction(strings.TrimSpace(action), manifest.Pi.Permissions, acc)
	}
	for _, apiName := range manifest.Pi.APIs {
		classifyRequestedAPI(strings.TrimSpace(apiName), acc)
	}
}

func collectCompatEntrypoints(absDir string, hasManifest bool, manifest *compatManifest, acc *checkAccumulator) []string {
	var rawEntries []string
	if hasManifest {
		rawEntries = manifest.Pi.Extensions
		if len(rawEntries) == 0 {
			rawEntries = manifest.Extensions
		}
		if len(rawEntries) == 0 && strings.TrimSpace(manifest.Main) != "" {
			rawEntries = []string{strings.TrimSpace(manifest.Main)}
		}
	}

	seen := map[string]bool{}
	var entrypoints []string
	if len(rawEntries) > 0 {
		for _, raw := range rawEntries {
			resolvedList, err := resolvePackageEntries(absDir, raw)
			if err != nil {
				acc.add(CapabilityCheck{
					Category: "entrypoint",
					Name:     raw,
					Status:   CapabilityUnsupported,
					Reason:   err.Error(),
				})
				continue
			}
			for _, resolved := range resolvedList {
				rel, _ := filepath.Rel(absDir, resolved)
				if rel == "" {
					rel = resolved
				}
				rel = filepath.ToSlash(rel)
				if seen[resolved] {
					continue
				}
				seen[resolved] = true
				entrypoints = append(entrypoints, resolved)
				acc.add(CapabilityCheck{
					Category: "entrypoint",
					Name:     rel,
					Status:   CapabilitySupported,
					Tier:     1,
					Reason:   "entrypoint resolved and confined within package directory",
				})
			}
		}
		return entrypoints
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		acc.add(CapabilityCheck{
			Category: "entrypoint",
			Name:     ".",
			Status:   CapabilityUnsupported,
			Reason:   fmt.Sprintf("read package directory: %v", err),
		})
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || !isExtensionFile(entry.Name()) {
			continue
		}
		candidate := filepath.Join(absDir, entry.Name())
		resolved, err := confinedEntry(absDir, candidate)
		if err != nil {
			acc.add(CapabilityCheck{
				Category: "entrypoint",
				Name:     entry.Name(),
				Status:   CapabilityUnsupported,
				Reason:   err.Error(),
			})
			continue
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		entrypoints = append(entrypoints, resolved)
		acc.add(CapabilityCheck{
			Category: "entrypoint",
			Name:     entry.Name(),
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "standalone extension file discovered",
		})
	}
	if len(entrypoints) == 0 {
		acc.add(CapabilityCheck{
			Category: "entrypoint",
			Name:     "extensions",
			Status:   CapabilityUnsupported,
			Reason:   "package declares or contains no loadable extension entrypoints",
		})
	}
	return entrypoints
}

func inspectEntrypointFile(absDir, entry string, perms *Permissions, acc *checkAccumulator) {
	ext := strings.ToLower(filepath.Ext(entry))
	if ext == ".ts" || ext == ".mts" || ext == ".cts" {
		acc.add(CapabilityCheck{
			Category: "runtime",
			Name:     "typescript",
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "TypeScript entrypoint supported via host runtime type-stripping",
		})
	}
	data, err := safefs.ReadFileNoFollow(entry, maxCompatSourceBytes)
	if err != nil {
		rel, _ := filepath.Rel(absDir, entry)
		acc.add(CapabilityCheck{
			Category: "entrypoint",
			Name:     filepath.ToSlash(rel),
			Status:   CapabilityUnsupported,
			Reason:   fmt.Sprintf("read entrypoint: %v", err),
		})
		return
	}
	src := string(data)

	for _, match := range reImportSpec.FindAllStringSubmatch(src, -1) {
		spec := match[1]
		switch {
		case spec == "@earendil-works/pi-coding-agent" || strings.HasPrefix(spec, "@earendil-works/pi-coding-agent/") ||
			spec == "@mariozechner/pi-coding-agent" || strings.HasPrefix(spec, "@mariozechner/pi-coding-agent/"):
			acc.add(CapabilityCheck{
				Category: "api",
				Name:     spec,
				Status:   CapabilitySupported,
				Tier:     1,
				Reason:   "Pi SDK import alias bridged by harness shim",
			})
		case strings.HasSuffix(spec, ".node"):
			acc.add(CapabilityCheck{
				Category: "runtime",
				Name:     "native-addon:" + spec,
				Status:   CapabilityDegraded,
				Reason:   "native .node addon requires host Node/Bun ABI compatibility",
			})
		}
	}

	if strings.Contains(src, "registerTool") {
		acc.add(CapabilityCheck{
			Category: "tool",
			Name:     "registerTool",
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "Tier 1 tool registration supported",
		})
	}
	if strings.Contains(src, "registerCommand") {
		acc.add(CapabilityCheck{
			Category: "command",
			Name:     "registerCommand",
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "Tier 1 command registration supported",
		})
	}
	if reEventCall.MatchString(src) {
		acc.add(CapabilityCheck{
			Category: "api",
			Name:     "events",
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "in-sidecar EventEmitter bus supported",
		})
	}
	if strings.Contains(src, "ui.notify") {
		acc.add(CapabilityCheck{
			Category: "api",
			Name:     "ui.notify",
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "ui.notify bridged to harness notification log",
		})
	}
	for _, uiMethod := range unsupportedUIMethods {
		if strings.Contains(src, uiMethod) {
			acc.add(CapabilityCheck{
				Category: "api",
				Name:     uiMethod,
				Status:   CapabilityUnsupported,
				Tier:     3,
				Reason:   "interactive TUI prompt is unsupported (Tier 3)",
			})
		}
	}
	for _, method := range unsupportedTier3Methods {
		if strings.Contains(src, method) {
			acc.add(CapabilityCheck{
				Category: "api",
				Name:     method,
				Status:   CapabilityUnsupported,
				Tier:     3,
				Reason:   "TUI/provider/model registration API is unsupported (Tier 3)",
			})
		}
	}
	for _, match := range reHookCall.FindAllStringSubmatch(src, -1) {
		classifyHook(match[1], acc)
	}
	if reExecCall.MatchString(src) {
		classifyRPCAction("exec", perms, acc)
	}
	for _, fsAction := range []string{"fs_read", "fs_write", "fs_list"} {
		if strings.Contains(src, "'"+fsAction+"'") || strings.Contains(src, `"`+fsAction+`"`) {
			classifyRPCAction(fsAction, perms, acc)
		}
	}
	for _, match := range reRPCCall.FindAllStringSubmatch(src, -1) {
		classifyRPCAction(match[1], perms, acc)
	}
}

func classifyHook(hook string, acc *checkAccumulator) {
	if hook == "" {
		return
	}
	if _, ok := SupportedHooks[hook]; ok {
		acc.add(CapabilityCheck{
			Category: "hook",
			Name:     hook,
			Status:   CapabilitySupported,
			Tier:     2,
			Reason:   "Tier 2 harness hook supported",
		})
		return
	}
	if _, ok := Tier3Hooks[hook]; ok {
		acc.add(CapabilityCheck{
			Category: "hook",
			Name:     hook,
			Status:   CapabilityUnsupported,
			Tier:     3,
			Reason:   "agent-loop/inference/compaction hook is unsupported (Tier 3)",
		})
		return
	}
	if _, ok := agentLoopOnlyHooks[hook]; ok {
		acc.add(CapabilityCheck{
			Category: "hook",
			Name:     hook,
			Status:   CapabilityUnsupported,
			Tier:     3,
			Reason:   "agent-loop lifecycle hook is unsupported and auto-skipped by default (Tier 3)",
		})
		return
	}
	switch hook {
	case "data", "close", "error", "end", "exit", "finish", "drain", "readable", "open", "message", "connect", "disconnect", "timeout", "SIGINT", "SIGTERM":
		// Standard Node EventEmitter/stream/process events, not Pi lifecycle hooks.
		return
	}
	acc.add(CapabilityCheck{
		Category: "hook",
		Name:     hook,
		Status:   CapabilityDegraded,
		Reason:   "unknown hook is registered without an active harness bridge",
	})
}

func classifyRPCAction(action string, perms *Permissions, acc *checkAccumulator) {
	if action == "" {
		return
	}
	if _, ok := SupportedRPCActions[action]; !ok {
		acc.add(CapabilityCheck{
			Category: "rpc",
			Name:     action,
			Status:   CapabilityUnsupported,
			Reason:   "RPC action is not implemented by the harness",
		})
		return
	}
	switch action {
	case "exec":
		if perms != nil && !perms.Exec {
			acc.add(CapabilityCheck{
				Category: "rpc",
				Name:     "exec",
				Status:   CapabilityDegraded,
				Tier:     1,
				Reason:   "exec RPC supported but manifest disables exec permission",
			})
			return
		}
		acc.add(CapabilityCheck{
			Category: "rpc",
			Name:     "exec",
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "native Linux process-group exec RPC supported (requires exec permission)",
		})
	case "fs_read", "fs_write", "fs_list":
		if perms != nil && !perms.FS {
			acc.add(CapabilityCheck{
				Category: "rpc",
				Name:     action,
				Status:   CapabilityDegraded,
				Tier:     1,
				Reason:   "filesystem RPC supported but manifest disables fs permission",
			})
			return
		}
		acc.add(CapabilityCheck{
			Category: "rpc",
			Name:     action,
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "confined workspace filesystem RPC supported via safefs",
		})
	default:
		acc.add(CapabilityCheck{
			Category: "rpc",
			Name:     action,
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "harness RPC action supported",
		})
	}
}

func classifyRequestedAPI(apiName string, acc *checkAccumulator) {
	if apiName == "" {
		return
	}
	for _, unsupported := range unsupportedTier3Methods {
		if apiName == unsupported {
			acc.add(CapabilityCheck{
				Category: "api",
				Name:     apiName,
				Status:   CapabilityUnsupported,
				Tier:     3,
				Reason:   "TUI/provider/model registration API is unsupported (Tier 3)",
			})
			return
		}
	}
	for _, unsupported := range unsupportedUIMethods {
		if apiName == unsupported {
			acc.add(CapabilityCheck{
				Category: "api",
				Name:     apiName,
				Status:   CapabilityUnsupported,
				Tier:     3,
				Reason:   "interactive TUI prompt is unsupported (Tier 3)",
			})
			return
		}
	}
	switch apiName {
	case "registerTool", "registerCommand", "on", "exec", "events", "ui.notify":
		acc.add(CapabilityCheck{
			Category: "api",
			Name:     apiName,
			Status:   CapabilitySupported,
			Tier:     1,
			Reason:   "ExtensionAPI member supported by harness shim",
		})
	default:
		acc.add(CapabilityCheck{
			Category: "api",
			Name:     apiName,
			Status:   CapabilityUnsupported,
			Reason:   "requested ExtensionAPI member is not implemented by harness shim",
		})
	}
}

type checkAccumulator struct {
	items map[string]CapabilityCheck
}

func newCheckAccumulator() *checkAccumulator {
	return &checkAccumulator{items: map[string]CapabilityCheck{}}
}

func statusSeverity(s CapabilityStatus) int {
	switch s {
	case CapabilityUnsupported:
		return 3
	case CapabilityDegraded:
		return 2
	case CapabilitySupported:
		return 1
	default:
		return 0
	}
}

func (a *checkAccumulator) add(check CapabilityCheck) {
	key := check.Category + "\x00" + check.Name
	if existing, ok := a.items[key]; ok {
		if statusSeverity(check.Status) <= statusSeverity(existing.Status) {
			return
		}
	}
	a.items[key] = check
}

func (a *checkAccumulator) sorted() []CapabilityCheck {
	out := make([]CapabilityCheck, 0, len(a.items))
	for _, item := range a.items {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Name < out[j].Name
	})
	return out
}
