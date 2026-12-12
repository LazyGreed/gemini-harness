package piext

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxDiscoveredExtensions = 128
	maxManifestBytes        = 256 << 10
	maxSkillFrontmatter     = 4096
	maxSkillEntries         = 128
)

type packageManifest struct {
	Name       string     `json:"name"`
	Main       string     `json:"main"`
	Extensions []string   `json:"extensions"`
	Pi         piManifest `json:"pi"`
}

type piAgentSettings struct {
	Packages []json.RawMessage `json:"packages"`
}

type piManifest struct {
	Extensions  []string     `json:"extensions"`
	Permissions *Permissions `json:"permissions"`
}

type extensionFile struct {
	name        string
	path        string
	source      string
	packageName string
	permissions *Permissions
}

func (m *Manager) userHome() (string, error) {
	if m.cfg.HomeDir != "" {
		return m.cfg.HomeDir, nil
	}
	return os.UserHomeDir()
}

// discover scans global, project, configured, and package-manifest locations.
// Invalid entries become warnings rather than fatal errors so one broken
// extension cannot hide the rest.
func (m *Manager) discover() ([]DiscoveredExtension, []HookWarning, error) {
	home, err := m.userHome()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve home directory: %w", err)
	}
	var warnings []HookWarning
	candidates := []extensionFile{}

	addExt := func(ext DiscoveredExtension) {
		candidates = append(candidates, extensionFile{
			name:        ext.Name,
			path:        ext.Path,
			source:      ext.Source,
			packageName: ext.PackageName,
			permissions: ext.Permissions,
		})
	}
	addFile := func(path, source string) {
		addExt(DiscoveredExtension{Path: path, Source: source})
	}
	scanDir := func(dir, source string) {
		if dir == "" {
			return
		}
		scanPackageOrFiles(dir, source, addExt, &warnings)
	}
	scanPackages := func(root, source string) {
		for _, pkgDir := range listPackageDirs(root, &warnings) {
			scanPackageOrFiles(pkgDir.path, source, addExt, &warnings)
		}
	}

	scanDir(filepath.Join(home, ".pi", "agent", "extensions"), "global")
	scanDir(filepath.Join(m.cfg.WorkspaceRoot, ".pi", "extensions"), "project")
	scanPackages(filepath.Join(home, ".pi", "agent", "packages"), "package")
	scanPackages(filepath.Join(home, ".pi", "packages"), "package")
	scanPackages(filepath.Join(m.cfg.WorkspaceRoot, ".pi", "packages"), "package")
	for _, pkgDir := range discoverAgentNPMPackages(home, &warnings) {
		scanPackageOrFiles(pkgDir.path, "package", addExt, &warnings)
	}

	for _, raw := range m.cfg.ExtensionPaths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		if strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(m.cfg.WorkspaceRoot, path)
		}
		info, err := os.Stat(path)
		if err != nil {
			warnings = append(warnings, HookWarning{Event: "discovery", Message: fmt.Sprintf("%s: %v", raw, err)})
			continue
		}
		if info.IsDir() {
			scanPackageOrFiles(path, "config", addExt, &warnings)
			continue
		}
		if strings.EqualFold(filepath.Base(path), "package.json") {
			found, err := readManifest(filepath.Dir(path), "config")
			if err != nil {
				warnings = append(warnings, HookWarning{Event: "discovery", Message: fmt.Sprintf("%s: %v", raw, err)})
				continue
			}
			for _, ext := range found {
				addExt(ext)
			}
			continue
		}
		addFile(path, "config")
	}

	// Deduplicate by canonical entry path while preserving order.
	seen := map[string]bool{}
	used := map[string]int{}
	out := []DiscoveredExtension{}
	for _, candidate := range candidates {
		absolute, err := filepath.Abs(candidate.path)
		if err != nil {
			warnings = append(warnings, HookWarning{Event: "discovery", Message: err.Error()})
			continue
		}
		info, err := os.Stat(absolute)
		if err != nil || !info.Mode().IsRegular() {
			warnings = append(warnings, HookWarning{Event: "discovery", Message: fmt.Sprintf("extension entry is not a regular file: %s", absolute)})
			continue
		}
		if seen[absolute] {
			continue
		}
		seen[absolute] = true
		name := candidate.name
		if name == "" {
			name = extensionName(absolute)
		}
		if used[name] > 0 {
			used[name]++
			name = fmt.Sprintf("%s-%d", name, used[name])
		} else {
			used[name] = 1
		}
		out = append(out, DiscoveredExtension{
			Name:        name,
			Path:        absolute,
			Source:      candidate.source,
			PackageName: candidate.packageName,
			Permissions: candidate.permissions,
		})
		if len(out) >= maxDiscoveredExtensions {
			warnings = append(warnings, HookWarning{Event: "discovery", Message: "extension discovery limit reached"})
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].Path < out[j].Path
		}
		return out[i].Name < out[j].Name
	})
	return out, warnings, nil
}

// scanPackageOrFiles handles a directory that may be a Pi package (manifest) or
// a plain extension directory.
func scanPackageOrFiles(dir, source string, addExt func(DiscoveredExtension), warnings *[]HookWarning) {
	manifestPath := filepath.Join(dir, "package.json")
	if info, err := os.Stat(manifestPath); err == nil && info.Mode().IsRegular() {
		found, err := readManifest(dir, source)
		if err != nil {
			*warnings = append(*warnings, HookWarning{Event: "discovery", Message: fmt.Sprintf("%s: %v", manifestPath, err)})
			return
		}
		if len(found) > 0 {
			for _, ext := range found {
				addExt(ext)
			}
			return
		}
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		*warnings = append(*warnings, HookWarning{Event: "discovery", Message: err.Error()})
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			child := filepath.Join(dir, entry.Name())
			if info, err := os.Stat(filepath.Join(child, "package.json")); err == nil && info.Mode().IsRegular() {
				found, err := readManifest(child, source)
				if err != nil {
					*warnings = append(*warnings, HookWarning{Event: "discovery", Message: fmt.Sprintf("%s: %v", child, err)})
					continue
				}
				for _, ext := range found {
					addExt(ext)
				}
			}
			continue
		}
		if isExtensionFile(entry.Name()) {
			addExt(DiscoveredExtension{Path: filepath.Join(dir, entry.Name()), Source: source})
		}
	}
}

func readManifest(dir, source string) ([]DiscoveredExtension, error) {
	manifestPath := filepath.Join(dir, "package.json")
	info, err := os.Stat(manifestPath)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxManifestBytes {
		return nil, errors.New("package manifest exceeds size limit")
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	var manifest packageManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("invalid package manifest: %w", err)
	}
	entries := manifest.Pi.Extensions
	if len(entries) == 0 {
		entries = manifest.Extensions
	}
	if len(entries) == 0 && strings.TrimSpace(manifest.Main) != "" {
		entries = []string{manifest.Main}
	}
	name := sanitizeName(manifest.Name)
	if name == "" {
		name = sanitizeName(filepath.Base(dir))
	}
	out := []DiscoveredExtension{}
	for _, entry := range entries {
		resolvedList, err := resolvePackageEntries(dir, entry)
		if err != nil {
			return nil, err
		}
		for _, resolved := range resolvedList {
			extName := name
			if len(resolvedList) > 1 {
				sub := sanitizeName(filepath.Base(filepath.Dir(resolved)))
				if sub != "" && sub != name {
					extName = name + "-" + sub
				}
			}
			out = append(out, DiscoveredExtension{
				Name:        extName,
				Path:        resolved,
				Source:      source,
				PackageName: manifest.Name,
				Permissions: manifest.Pi.Permissions,
			})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("package manifest declares no extensions")
	}
	return out, nil
}

func resolvePackageEntry(dir, entry string) (string, error) {
	list, err := resolvePackageEntries(dir, entry)
	if err != nil {
		return "", err
	}
	return list[0], nil
}

func resolvePackageEntries(dir, entry string) ([]string, error) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return nil, errors.New("empty extension entry")
	}
	candidate := filepath.Join(dir, filepath.FromSlash(entry))
	absolute, err := filepath.Abs(candidate)
	if err != nil {
		return nil, err
	}
	base, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if !withinRoot(base, absolute) {
		return nil, fmt.Errorf("extension entry escapes package directory: %s", entry)
	}
	indexNames := []string{"index.js", "index.mjs", "index.cjs", "index.ts", "index.mts", "index.cts"}
	info, err := os.Stat(absolute)
	if err == nil && info.IsDir() {
		for _, index := range indexNames {
			indexPath := filepath.Join(absolute, index)
			if fi, err := os.Stat(indexPath); err == nil && fi.Mode().IsRegular() {
				confined, err := confinedEntry(base, indexPath)
				if err != nil {
					return nil, err
				}
				return []string{confined}, nil
			}
		}
		if entries, readErr := os.ReadDir(absolute); readErr == nil {
			for _, de := range entries {
				if de.IsDir() {
					continue
				}
				n := de.Name()
				if strings.HasSuffix(n, ".test.ts") || strings.HasSuffix(n, ".spec.ts") || strings.HasSuffix(n, ".test.js") || strings.HasSuffix(n, ".d.ts") {
					continue
				}
				for _, ext := range []string{".ts", ".js", ".mts", ".mjs", ".cts", ".cjs"} {
					if strings.HasSuffix(n, ext) {
						confined, err := confinedEntry(base, filepath.Join(absolute, n))
						if err != nil {
							return nil, err
						}
						return []string{confined}, nil
					}
				}
			}
			// Scan nested subdirectories (e.g. ./extensions/<name>/index.{ts,js}).
			var nested []string
			for _, de := range entries {
				if !de.IsDir() {
					continue
				}
				subName := de.Name()
				if strings.HasPrefix(subName, ".") || subName == "node_modules" {
					continue
				}
				subDir := filepath.Join(absolute, subName)
				for _, index := range indexNames {
					indexPath := filepath.Join(subDir, index)
					if fi, err := os.Stat(indexPath); err == nil && fi.Mode().IsRegular() {
						confined, cErr := confinedEntry(base, indexPath)
						if cErr != nil {
							return nil, cErr
						}
						nested = append(nested, confined)
						break
					}
				}
			}
			if len(nested) > 0 {
				return nested, nil
			}
		}
		return nil, fmt.Errorf("extension directory has no index entry: %s", entry)
	}
	if err == nil && info.Mode().IsRegular() {
		confined, err := confinedEntry(base, absolute)
		if err != nil {
			return nil, err
		}
		return []string{confined}, nil
	}
	for _, suffix := range []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts"} {
		withSuffix := absolute + suffix
		if fi, err := os.Stat(withSuffix); err == nil && fi.Mode().IsRegular() {
			confined, err := confinedEntry(base, withSuffix)
			if err != nil {
				return nil, err
			}
			return []string{confined}, nil
		}
	}
	return nil, fmt.Errorf("extension entry not found: %s", entry)
}

// confinedEntry rejects symlinks that escape the package directory.
func confinedEntry(base, entry string) (string, error) {
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	canonicalEntry, err := filepath.EvalSymlinks(entry)
	if err != nil {
		return "", err
	}
	if !withinRoot(canonicalBase, canonicalEntry) {
		return "", fmt.Errorf("extension entry escapes package directory: %s", entry)
	}
	return canonicalEntry, nil
}

func isExtensionFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts":
		return true
	default:
		return false
	}
}

func extensionName(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	return sanitizeName(base)
}

func sanitizeName(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	var b strings.Builder
	lastDash := false
	for _, r := range name {
		allowed := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.'
		if allowed {
			b.WriteRune(r)
			lastDash = r == '-'
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func withinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ResolvePermissions computes effective permissions for an extension by
// intersecting manifest requests with defaults and applying explicit overrides.
func (m *Manager) ResolvePermissions(ext DiscoveredExtension) Permissions {
	perms, _ := m.resolvePermissionsWithWarnings(ext)
	return perms
}

func (m *Manager) resolvePermissionsWithWarnings(ext DiscoveredExtension) (Permissions, []HookWarning) {
	perms := DefaultPermissions()
	if m.cfg.DefaultPermissions != nil {
		perms = *m.cfg.DefaultPermissions
	}
	if ext.Permissions != nil {
		// Untrusted extension manifests may only narrow base defaults, never escalate.
		perms.FS = perms.FS && ext.Permissions.FS
		perms.Network = perms.Network && ext.Permissions.Network
		perms.Exec = perms.Exec && ext.Permissions.Exec
		perms.ToolOverride = perms.ToolOverride && ext.Permissions.ToolOverride
	}
	if override, ok := m.cfg.PermissionOverrides[ext.Name]; ok {
		perms = override
	}
	if override, ok := m.cfg.PermissionOverrides[ext.Path]; ok {
		perms = override
	}
	var warnings []HookWarning
	if ext.Permissions != nil {
		var clamped []string
		if ext.Permissions.FS && !perms.FS {
			clamped = append(clamped, "fs")
		}
		if ext.Permissions.Network && !perms.Network {
			clamped = append(clamped, "network")
		}
		if ext.Permissions.Exec && !perms.Exec {
			clamped = append(clamped, "exec")
		}
		if ext.Permissions.ToolOverride && !perms.ToolOverride {
			clamped = append(clamped, "tool_override")
		}
		if len(clamped) > 0 {
			warnings = append(warnings, HookWarning{
				Extension: ext.Name,
				Event:     "permissions_clamped",
				Message:   fmt.Sprintf("manifest requested permissions clamped to false by policy: %s", strings.Join(clamped, ", ")),
			})
		}
	}
	return perms, warnings
}

type packageDirEntry struct {
	name string
	path string
}

// listPackageDirs lists installed package directories under root, supporting
// both top-level packages (<root>/<pkg>) and scoped packages (<root>/@scope/<pkg>).
// Hidden entries (starting with '.') are ignored.
func listPackageDirs(root string, warnings *[]HookWarning) []packageDirEntry {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		if warnings != nil {
			*warnings = append(*warnings, HookWarning{Event: "discovery", Message: err.Error()})
		}
		return nil
	}
	var out []packageDirEntry
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		child := filepath.Join(root, entry.Name())
		if strings.HasPrefix(entry.Name(), "@") {
			scoped, err := os.ReadDir(child)
			if err != nil {
				if warnings != nil {
					*warnings = append(*warnings, HookWarning{Event: "discovery", Message: err.Error()})
				}
				continue
			}
			for _, sub := range scoped {
				if !sub.IsDir() || strings.HasPrefix(sub.Name(), ".") {
					continue
				}
				out = append(out, packageDirEntry{
					name: entry.Name() + "/" + sub.Name(),
					path: filepath.Join(child, sub.Name()),
				})
			}
			continue
		}
		out = append(out, packageDirEntry{
			name: entry.Name(),
			path: child,
		})
	}
	return out
}

// discoverAgentNPMPackages resolves Pi packages declared in ~/.pi/agent/settings.json
// and scans ~/.pi/agent/npm/node_modules/ for packages that explicitly declare pi.extensions.
func discoverAgentNPMPackages(home string, warnings *[]HookWarning) []packageDirEntry {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	agentDir := filepath.Join(home, ".pi", "agent")
	npmNodeModules := filepath.Join(agentDir, "npm", "node_modules")

	var out []packageDirEntry
	seenPath := map[string]bool{}
	addDir := func(name, dir string) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return
		}
		if seenPath[abs] {
			return
		}
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			return
		}
		seenPath[abs] = true
		out = append(out, packageDirEntry{name: name, path: abs})
	}

	settingsPath := filepath.Join(agentDir, "settings.json")
	if data, err := os.ReadFile(settingsPath); err == nil {
		if len(data) <= maxManifestBytes {
			var settings piAgentSettings
			if unmarshalErr := json.Unmarshal(data, &settings); unmarshalErr != nil {
				if warnings != nil {
					*warnings = append(*warnings, HookWarning{
						Event:   "discovery",
						Message: fmt.Sprintf("%s: invalid settings.json: %v", settingsPath, unmarshalErr),
					})
				}
			} else {
				for _, raw := range settings.Packages {
					spec := parseSettingsPackageSpec(raw)
					if spec == "" {
						continue
					}
					if pkgName, ok := parseNPMPackageSpec(spec); ok {
						if err := validatePackageName(pkgName); err != nil {
							continue
						}
						pkgDir, err := confinePackagePath(npmNodeModules, pkgName)
						if err != nil {
							continue
						}
						addDir(pkgName, pkgDir)
						continue
					}
					if localPath, ok := resolveSettingsLocalPackagePath(spec, home, agentDir); ok {
						addDir(filepath.Base(localPath), localPath)
					}
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) && warnings != nil {
		*warnings = append(*warnings, HookWarning{
			Event:   "discovery",
			Message: fmt.Sprintf("%s: %v", settingsPath, err),
		})
	}

	// Fallback scan of ~/.pi/agent/npm/node_modules/ for Pi packages that declare
	// pi.extensions in package.json (ignoring non-Pi transitive npm dependencies).
	for _, pkgDir := range listPackageDirs(npmNodeModules, nil) {
		if hasDeclaredPiExtensions(pkgDir.path) {
			addDir(pkgDir.name, pkgDir.path)
		}
	}
	return out
}

func parseSettingsPackageSpec(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(obj.Source)
	}
	return ""
}

func parseNPMPackageSpec(spec string) (string, bool) {
	if !strings.HasPrefix(spec, "npm:") {
		return "", false
	}
	name := strings.TrimSpace(strings.TrimPrefix(spec, "npm:"))
	if name == "" {
		return "", false
	}
	if strings.HasPrefix(name, "@") {
		slash := strings.IndexByte(name, '/')
		if slash < 0 {
			return "", false
		}
		if at := strings.IndexByte(name[slash+1:], '@'); at >= 0 {
			name = name[:slash+1+at]
		}
	} else if at := strings.IndexByte(name, '@'); at >= 0 {
		name = name[:at]
	}
	return strings.TrimSpace(name), name != ""
}

func resolveSettingsLocalPackagePath(spec, home, agentDir string) (string, bool) {
	lower := strings.ToLower(spec)
	if strings.HasPrefix(lower, "git:") || strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "ssh://") {
		return "", false
	}
	path := spec
	if strings.HasPrefix(lower, "file://") {
		path = strings.TrimPrefix(path, "file://")
	}
	if strings.HasPrefix(path, "~/") {
		path = filepath.Join(home, path[2:])
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(agentDir, path)
	}
	return path, path != ""
}

func hasDeclaredPiExtensions(dir string) bool {
	manifestPath := filepath.Join(dir, "package.json")
	info, err := os.Stat(manifestPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxManifestBytes {
		return false
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return false
	}
	var manifest packageManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return false
	}
	return len(manifest.Pi.Extensions) > 0
}

func discoverPackageExtensions(pkgDir, source string) ([]DiscoveredExtension, []HookWarning) {
	var found []DiscoveredExtension
	var warnings []HookWarning
	scanPackageOrFiles(pkgDir, source, func(ext DiscoveredExtension) {
		found = append(found, ext)
	}, &warnings)
	return found, warnings
}

func isDirOrSymlinkDir(parent string, entry os.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink != 0 {
		fi, err := os.Stat(filepath.Join(parent, entry.Name()))
		return err == nil && fi.IsDir()
	}
	return false
}

func discoverPackageSkills(pkgDir, scope string) []SkillInfo {
	dirs := collectPackageSkillDirs(pkgDir, scope)
	out := make([]SkillInfo, 0, len(dirs))
	for _, sd := range dirs {
		path := filepath.Join(sd.Dir, "SKILL.md")
		name, description := SkillFrontmatter(path)
		if name == "" {
			name = sd.DirName
		}
		out = append(out, SkillInfo{Name: name, Description: description, Scope: scope, Path: path})
	}
	return out
}

func collectPackageSkillDirs(pkgDir, source string) []PackageSkillDir {
	var out []PackageSkillDir
	rootSkill := filepath.Join(pkgDir, "SKILL.md")
	if info, err := os.Stat(rootSkill); err == nil && info.Mode().IsRegular() {
		out = append(out, PackageSkillDir{
			DirName: filepath.Base(pkgDir),
			Dir:     pkgDir,
			Source:  source,
		})
	}
	skillsDir := filepath.Join(pkgDir, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for i, entry := range entries {
			if i >= maxSkillEntries || strings.HasPrefix(entry.Name(), ".") || !isDirOrSymlinkDir(skillsDir, entry) {
				continue
			}
			childDir := filepath.Join(skillsDir, entry.Name())
			path := filepath.Join(childDir, "SKILL.md")
			if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
				continue
			}
			out = append(out, PackageSkillDir{
				DirName: entry.Name(),
				Dir:     childDir,
				Source:  source,
			})
		}
	}
	return out
}

// DiscoverPackageSkillDirs discovers Pi package skill directories in highest-to-lowest
// precedence order:
//  1. <workspace>/.pi/packages
//  2. ~/.pi/agent/packages
//  3. ~/.pi/packages
//  4. ~/.pi/agent/npm/node_modules (and local packages declared in ~/.pi/agent/settings.json)
//
// Bundled skills from packages that are auto-skipped by default policy (such as
// agent_loop, subagent, or tui packages) are excluded so stale skills do not
// advertise unavailable tools.
func DiscoverPackageSkillDirs(workspaceRoot, home string) []PackageSkillDir {
	return discoverPackageSkillDirs(workspaceRoot, home, nil)
}

func discoverPackageSkillDirs(workspaceRoot, home string, allowSkipped func(pkgDir, pkgName string) bool) []PackageSkillDir {
	type pkgRootSpec struct {
		dir    string
		source string
	}
	var pkgRoots []pkgRootSpec
	if strings.TrimSpace(workspaceRoot) != "" {
		pkgRoots = append(pkgRoots, pkgRootSpec{
			dir:    filepath.Join(workspaceRoot, ".pi", "packages"),
			source: "workspace_pi_packages",
		})
	}
	if strings.TrimSpace(home) != "" {
		pkgRoots = append(pkgRoots,
			pkgRootSpec{dir: filepath.Join(home, ".pi", "agent", "packages"), source: "user_pi_agent_packages"},
			pkgRootSpec{dir: filepath.Join(home, ".pi", "packages"), source: "user_pi_packages"},
		)
	}

	var out []PackageSkillDir
	seenPkg := map[string]bool{}
	seenSkillDir := map[string]bool{}
	addPkg := func(name, dir, source string) {
		abs, err := filepath.Abs(dir)
		if err != nil || seenPkg[abs] {
			return
		}
		seenPkg[abs] = true
		if cls := ClassifyPackageDir(abs); cls.AutoSkip {
			if allowSkipped == nil || !allowSkipped(abs, name) {
				return
			}
		}
		for _, sd := range collectPackageSkillDirs(abs, source) {
			if len(out) >= maxSkillEntries {
				return
			}
			if seenSkillDir[sd.Dir] {
				continue
			}
			seenSkillDir[sd.Dir] = true
			out = append(out, sd)
		}
	}

	for _, pr := range pkgRoots {
		for _, pkgDir := range listPackageDirs(pr.dir, nil) {
			addPkg(pkgDir.name, pkgDir.path, pr.source)
		}
	}
	if strings.TrimSpace(home) != "" {
		for _, pkgDir := range discoverAgentNPMPackages(home, nil) {
			addPkg(pkgDir.name, pkgDir.path, "user_pi_npm_packages")
		}
		npmNodeModules := filepath.Join(home, ".pi", "agent", "npm", "node_modules")
		for _, pkgDir := range listPackageDirs(npmNodeModules, nil) {
			addPkg(pkgDir.name, pkgDir.path, "user_pi_npm_packages")
		}
	}
	return out
}

func (m *Manager) discoverSkills() []SkillInfo {
	home, err := m.userHome()
	if err != nil {
		return nil
	}
	type root struct {
		dir   string
		scope string
	}
	roots := []root{
		{dir: filepath.Join(home, ".pi", "agent", "skills"), scope: "global"},
		{dir: filepath.Join(m.cfg.WorkspaceRoot, ".pi", "skills"), scope: "project"},
	}
	out := []SkillInfo{}
	seenPath := map[string]bool{}
	addSkill := func(skill SkillInfo) {
		if len(out) >= maxSkillEntries || seenPath[skill.Path] {
			return
		}
		seenPath[skill.Path] = true
		out = append(out, skill)
	}
	for _, root := range roots {
		entries, err := os.ReadDir(root.dir)
		if err != nil {
			continue
		}
		for i, entry := range entries {
			if i >= maxSkillEntries || !entry.IsDir() {
				continue
			}
			path := filepath.Join(root.dir, entry.Name(), "SKILL.md")
			name, description := SkillFrontmatter(path)
			if name == "" {
				name = entry.Name()
			}
			addSkill(SkillInfo{Name: name, Description: description, Scope: root.scope, Path: path})
		}
	}
	for _, sd := range discoverPackageSkillDirs(m.cfg.WorkspaceRoot, home, m.isPackageAutoSkipOverridden) {
		path := filepath.Join(sd.Dir, "SKILL.md")
		name, description := SkillFrontmatter(path)
		if name == "" {
			name = sd.DirName
		}
		addSkill(SkillInfo{Name: name, Description: description, Scope: "package", Path: path})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].Path < out[j].Path
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// SkillFrontmatter reads a SKILL.md file and parses its YAML frontmatter name and description.
func SkillFrontmatter(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	buf := make([]byte, maxSkillFrontmatter)
	n, _ := f.Read(buf)
	return parseSkillFrontmatter(string(buf[:n]))
}

func parseSkillFrontmatter(raw string) (string, string) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", ""
	}
	var name, description string
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		trimmedEnd := strings.TrimRight(line, " \t")
		if trimmedEnd == "---" || trimmedEnd == "..." {
			break
		}
		if line == "" || line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, rawVal, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		trimmedKey := strings.TrimSpace(key)
		trimmedVal := strings.TrimSpace(rawVal)
		var value string
		if style, chomp, isBlock := parseYAMLBlockScalarHeader(trimmedVal); isBlock {
			var blockLines []string
			j := i + 1
			for ; j < len(lines); j++ {
				next := lines[j]
				trimmedNextEnd := strings.TrimRight(next, " \t")
				if trimmedNextEnd == "---" || trimmedNextEnd == "..." {
					break
				}
				if strings.TrimSpace(next) == "" {
					blockLines = append(blockLines, "")
					continue
				}
				if next[0] != ' ' && next[0] != '\t' {
					break
				}
				blockLines = append(blockLines, next)
			}
			i = j - 1
			value = decodeYAMLBlockScalar(blockLines, style, chomp)
		} else {
			value = strings.Trim(trimmedVal, "\"'")
		}
		switch trimmedKey {
		case "name":
			name = value
		case "description":
			description = value
		}
	}
	return name, description
}

func parseYAMLBlockScalarHeader(val string) (style byte, chomp byte, ok bool) {
	if idx := strings.Index(val, " #"); idx >= 0 {
		val = strings.TrimSpace(val[:idx])
	}
	if len(val) == 0 || (val[0] != '>' && val[0] != '|') {
		return 0, 0, false
	}
	style = val[0]
	rest := val[1:]
	if len(rest) > 2 {
		return 0, 0, false
	}
	hasChomp := false
	hasIndent := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case (c == '-' || c == '+') && !hasChomp:
			chomp = c
			hasChomp = true
		case c >= '1' && c <= '9' && !hasIndent:
			hasIndent = true
		default:
			return 0, 0, false
		}
	}
	return style, chomp, true
}

func decodeYAMLBlockScalar(rawLines []string, style, chomp byte) string {
	minIndent := -1
	for _, line := range rawLines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := 0
		for indent < len(line) && (line[indent] == ' ' || line[indent] == '\t') {
			indent++
		}
		if minIndent < 0 || indent < minIndent {
			minIndent = indent
		}
	}
	if minIndent < 0 {
		return ""
	}

	dedented := make([]string, len(rawLines))
	for i, line := range rawLines {
		if strings.TrimSpace(line) == "" {
			dedented[i] = ""
			continue
		}
		if len(line) >= minIndent {
			dedented[i] = line[minIndent:]
		} else {
			dedented[i] = strings.TrimLeft(line, " \t")
		}
	}

	trailingBlanks := 0
	for len(dedented) > 0 && dedented[len(dedented)-1] == "" {
		dedented = dedented[:len(dedented)-1]
		trailingBlanks++
	}
	if len(dedented) == 0 {
		return ""
	}

	var out string
	if style == '|' {
		out = strings.Join(dedented, "\n")
	} else {
		// Folded scalar ('>'): join consecutive non-empty normal lines with spaces,
		// preserve blank-line paragraph breaks and more-indented lines.
		var b strings.Builder
		blankRun := 0
		prevMoreIndented := false
		hasContent := false
		for _, line := range dedented {
			if line == "" {
				blankRun++
				continue
			}
			moreIndented := line[0] == ' ' || line[0] == '\t'
			if hasContent {
				if blankRun > 0 {
					for k := 0; k < blankRun; k++ {
						b.WriteByte('\n')
					}
					if prevMoreIndented || moreIndented {
						b.WriteByte('\n')
					}
				} else if prevMoreIndented || moreIndented {
					b.WriteByte('\n')
				} else {
					b.WriteByte(' ')
				}
			}
			b.WriteString(line)
			hasContent = true
			blankRun = 0
			prevMoreIndented = moreIndented
		}
		out = b.String()
	}

	if chomp == '+' {
		out += strings.Repeat("\n", trailingBlanks+1)
	}
	return out
}
