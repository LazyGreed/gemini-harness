package piext

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// PackageKindLocal identifies a package installed from a local directory.
	PackageKindLocal = "local"
	// PackageKindGit identifies a package installed from a Git repository URL.
	PackageKindGit = "git"
	// PackageKindNPM identifies a package installed from npm.
	PackageKindNPM = "npm"

	// PackageScopeWorkspace identifies packages managed under <workspaceRoot>/.pi/packages/.
	PackageScopeWorkspace = "workspace"
	// PackageScopeGlobal identifies read-only packages discovered under ~/.pi/agent/packages/.
	PackageScopeGlobal = "global"

	packageManifestFilename = ".manifest.json"
	// DefaultPackageOpTimeout is the default timeout applied to git/npm package operations.
	DefaultPackageOpTimeout = 2 * time.Minute
)

// WithDefaultPackageTimeout applies DefaultPackageOpTimeout when ctx has no deadline.
func WithDefaultPackageTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, DefaultPackageOpTimeout)
}

// PackageManifestEntry tracks an installed workspace package in .pi/packages/.manifest.json.
type PackageManifestEntry struct {
	Name        string    `json:"name"`
	Source      string    `json:"source"`
	Kind        string    `json:"kind"`
	CommitSHA   string    `json:"commit_sha,omitempty"`
	Integrity   string    `json:"integrity,omitempty"`
	InstalledAt time.Time `json:"installed_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PackageManifestFile represents the on-disk .pi/packages/.manifest.json document.
type PackageManifestFile struct {
	Packages []PackageManifestEntry `json:"packages"`
}

// PackageInstaller provides package source detection, naming, and staging operations.
type PackageInstaller struct {
	WorkspaceRoot string
	HomeDir       string
}

// PackageInstaller returns a PackageInstaller configured for the manager's workspace and home directory.
func (m *Manager) PackageInstaller() PackageInstaller {
	return PackageInstaller{
		WorkspaceRoot: m.cfg.WorkspaceRoot,
		HomeDir:       m.cfg.HomeDir,
	}
}

// DetectSource classifies a package source string into local, git, or npm.
func (p PackageInstaller) DetectSource(source string) (kind string, normalized string, err error) {
	m := &Manager{cfg: Config{WorkspaceRoot: p.WorkspaceRoot, HomeDir: p.HomeDir}}
	return m.detectPackageSource(source)
}

// InferName derives a package name from its kind and normalized source.
func (PackageInstaller) InferName(kind, source string) string {
	return inferPackageName(kind, source)
}

// InstallGit clones repoURL into a staging directory and swaps it into destDir.
func (PackageInstaller) InstallGit(ctx context.Context, repoURL, destDir, packagesRoot string) error {
	return installGit(ctx, repoURL, destDir, packagesRoot)
}

// SwapStagingDir atomically swaps stagingDir into destDir using a backup directory so
// an existing package is restored if the rename fails.
func (PackageInstaller) SwapStagingDir(stagingDir, destDir string) error {
	return swapStagingDir(stagingDir, destDir)
}

// PackageInfo describes an installed Pi package along with its manifest metadata
// and discovered extensions/skills counts.
type PackageInfo struct {
	Name           string          `json:"name"`
	Source         string          `json:"source,omitempty"`
	Kind           string          `json:"kind,omitempty"`
	Scope          string          `json:"scope"`
	Path           string          `json:"path"`
	ReadOnly       bool            `json:"read_only,omitempty"`
	CommitSHA      string          `json:"commit_sha,omitempty"`
	Integrity      string          `json:"integrity,omitempty"`
	InstalledAt    time.Time       `json:"installed_at,omitempty"`
	UpdatedAt      time.Time       `json:"updated_at,omitempty"`
	Category       PackageCategory `json:"category,omitempty"`
	AutoSkipped    bool            `json:"auto_skipped,omitempty"`
	AutoSkipReason string          `json:"auto_skip_reason,omitempty"`
	ExtensionCount int             `json:"extension_count"`
	SkillCount     int             `json:"skill_count"`
	Extensions     []string        `json:"extensions,omitempty"`
	Skills         []string        `json:"skills,omitempty"`
}

func (m *Manager) workspacePackagesRoot() string {
	return filepath.Join(m.cfg.WorkspaceRoot, ".pi", "packages")
}

// InstallPackage installs a Pi package from a local directory, git URL, or npm
// package spec into <workspaceRoot>/.pi/packages/<name>, records it in
// .pi/packages/.manifest.json, and calls m.Reload(ctx) to hot-load extensions
// and skills immediately.
func (m *Manager) InstallPackage(ctx context.Context, source, name string) (PackageInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.pkgMu.Lock()
	defer m.pkgMu.Unlock()

	kind, normalizedSource, err := m.detectPackageSource(source)
	if err != nil {
		return PackageInfo{}, err
	}
	root := m.workspacePackagesRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return PackageInfo{}, fmt.Errorf("piext: create packages directory: %w", err)
	}

	pkgName := name
	var destDir string
	var existed bool
	var commitSHA string
	var integrity string
	if pkgName != "" {
		if err := validatePackageName(pkgName); err != nil {
			return PackageInfo{}, err
		}
		destDir, err = confinePackagePath(root, pkgName)
		if err != nil {
			return PackageInfo{}, err
		}
		_, statErr := os.Lstat(destDir)
		existed = statErr == nil
		commitSHA, integrity, err = installByKindWithProvenance(ctx, m.cfg.WorkspaceRoot, kind, normalizedSource, destDir, root)
		if err != nil {
			return PackageInfo{}, err
		}
	} else {
		stagingDir, stageCommit, stageIntegrity, err := stageByKindWithProvenance(ctx, m.cfg.WorkspaceRoot, kind, normalizedSource, root)
		if err != nil {
			return PackageInfo{}, err
		}
		defer func() { _ = os.RemoveAll(stagingDir) }()
		commitSHA = stageCommit
		integrity = stageIntegrity

		pkgName = readPackageJSONName(stagingDir)
		if pkgName == "" {
			pkgName = inferPackageName(kind, normalizedSource)
		}
		if err := validatePackageName(pkgName); err != nil {
			return PackageInfo{}, err
		}
		destDir, err = confinePackagePath(root, pkgName)
		if err != nil {
			return PackageInfo{}, err
		}
		if kind == PackageKindLocal {
			if srcAbs, absErr := filepath.Abs(normalizedSource); absErr == nil && withinRoot(srcAbs, destDir) {
				return PackageInfo{}, fmt.Errorf("piext: cannot install local package into itself: %s", srcAbs)
			}
		}
		_, statErr := os.Lstat(destDir)
		existed = statErr == nil
		if err := swapStagingDir(stagingDir, destDir); err != nil {
			return PackageInfo{}, err
		}
	}

	rollback := func() {
		if !existed && destDir != "" {
			_ = os.RemoveAll(destDir)
		}
	}

	manifest, err := readPackageManifest(root)
	if err != nil {
		rollback()
		return PackageInfo{}, err
	}
	now := time.Now().UTC()
	entry := PackageManifestEntry{
		Name:        pkgName,
		Source:      normalizedSource,
		Kind:        kind,
		CommitSHA:   commitSHA,
		Integrity:   integrity,
		InstalledAt: now,
		UpdatedAt:   now,
	}
	updated := false
	for i := range manifest.Packages {
		if manifest.Packages[i].Name == pkgName {
			if !manifest.Packages[i].InstalledAt.IsZero() {
				entry.InstalledAt = manifest.Packages[i].InstalledAt
			}
			manifest.Packages[i] = entry
			updated = true
			break
		}
	}
	if !updated {
		manifest.Packages = append(manifest.Packages, entry)
	}
	sort.Slice(manifest.Packages, func(i, j int) bool {
		return manifest.Packages[i].Name < manifest.Packages[j].Name
	})
	if err := writePackageManifest(root, manifest); err != nil {
		rollback()
		return PackageInfo{}, err
	}

	if err := m.Reload(ctx); err != nil {
		return PackageInfo{}, fmt.Errorf("piext: package %q installed but reload failed: %w", pkgName, err)
	}
	return inspectPackageDir(pkgName, destDir, PackageScopeWorkspace, false, &entry), nil
}

// RemovePackage safely removes <workspaceRoot>/.pi/packages/<name>, updates
// .manifest.json, and calls m.Reload(ctx).
func (m *Manager) RemovePackage(ctx context.Context, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.pkgMu.Lock()
	defer m.pkgMu.Unlock()

	if err := validatePackageName(name); err != nil {
		return err
	}
	root := m.workspacePackagesRoot()
	destDir, err := confinePackagePath(root, name)
	if err != nil {
		return err
	}

	manifest, err := readPackageManifest(root)
	if err != nil {
		return err
	}
	inManifest := false
	filtered := make([]PackageManifestEntry, 0, len(manifest.Packages))
	for _, entry := range manifest.Packages {
		if entry.Name == name {
			inManifest = true
			continue
		}
		filtered = append(filtered, entry)
	}

	_, statErr := os.Lstat(destDir)
	dirExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("piext: stat package %q: %w", name, statErr)
	}
	if !dirExists && !inManifest {
		return fmt.Errorf("piext: package %q is not installed", name)
	}

	if dirExists {
		if err := os.RemoveAll(destDir); err != nil {
			return fmt.Errorf("piext: remove package %q: %w", name, err)
		}
		// Clean up empty @scope parent directory if this was a scoped package.
		if strings.Contains(name, "/") {
			parent := filepath.Dir(destDir)
			if parent != root && withinRoot(root, parent) {
				if entries, err := os.ReadDir(parent); err == nil && len(entries) == 0 {
					_ = os.Remove(parent)
				}
			}
		}
	}

	if inManifest {
		manifest.Packages = filtered
		if err := writePackageManifest(root, manifest); err != nil {
			return err
		}
	}

	if err := m.Reload(ctx); err != nil {
		return fmt.Errorf("piext: package %q removed but reload failed: %w", name, err)
	}
	return nil
}

// ListPackages returns installed workspace packages from <workspaceRoot>/.pi/packages/
// merged with .manifest.json metadata, plus read-only global packages from
// ~/.pi/agent/packages/ if present.
func (m *Manager) ListPackages() ([]PackageInfo, error) {
	m.pkgMu.Lock()
	defer m.pkgMu.Unlock()

	root := m.workspacePackagesRoot()
	manifest, err := readPackageManifest(root)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]PackageManifestEntry, len(manifest.Packages))
	for _, entry := range manifest.Packages {
		byName[entry.Name] = entry
	}

	var out []PackageInfo
	for _, dir := range listPackageDirs(root, nil) {
		var meta *PackageManifestEntry
		if entry, ok := byName[dir.name]; ok {
			e := entry
			meta = &e
		}
		out = append(out, inspectPackageDir(dir.name, dir.path, PackageScopeWorkspace, false, meta))
	}

	if home, err := m.userHome(); err == nil && home != "" {
		seenGlobal := map[string]bool{}
		globalRoot := filepath.Join(home, ".pi", "agent", "packages")
		for _, dir := range listPackageDirs(globalRoot, nil) {
			seenGlobal[dir.name] = true
			out = append(out, inspectPackageDir(dir.name, dir.path, PackageScopeGlobal, true, nil))
		}
		for _, dir := range discoverAgentNPMPackages(home, nil) {
			if seenGlobal[dir.name] {
				continue
			}
			seenGlobal[dir.name] = true
			meta := &PackageManifestEntry{
				Name:   dir.name,
				Source: "npm:" + dir.name,
				Kind:   PackageKindNPM,
			}
			out = append(out, inspectPackageDir(dir.name, dir.path, PackageScopeGlobal, true, meta))
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			if out[i].Scope == PackageScopeWorkspace {
				return true
			}
			if out[j].Scope == PackageScopeWorkspace {
				return false
			}
			return out[i].Scope < out[j].Scope
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// UpdatePackage updates a single installed workspace package (or all installed
// workspace packages when name == ""), updates .manifest.json timestamps, and
// calls m.Reload(ctx).
func (m *Manager) UpdatePackage(ctx context.Context, name string) ([]PackageInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.pkgMu.Lock()
	defer m.pkgMu.Unlock()

	root := m.workspacePackagesRoot()
	manifest, err := readPackageManifest(root)
	if err != nil {
		return nil, err
	}

	var targets []int
	if strings.TrimSpace(name) != "" {
		if err := validatePackageName(name); err != nil {
			return nil, err
		}
		found := -1
		for i := range manifest.Packages {
			if manifest.Packages[i].Name == name {
				found = i
				break
			}
		}
		if found < 0 {
			// Support updating an unmanaged git checkout in .pi/packages/<name>.
			destDir, err := confinePackagePath(root, name)
			if err != nil {
				return nil, err
			}
			if isGitDir(destDir) {
				if err := updateGit(ctx, destDir); err != nil {
					return nil, err
				}
				commitSHA, err := resolveGitCommitSHA(ctx, destDir)
				if err != nil {
					return nil, err
				}
				if err := m.Reload(ctx); err != nil {
					return nil, fmt.Errorf("piext: package %q updated but reload failed: %w", name, err)
				}
				info := inspectPackageDir(name, destDir, PackageScopeWorkspace, false, nil)
				info.CommitSHA = commitSHA
				return []PackageInfo{info}, nil
			}
			return nil, fmt.Errorf("piext: package %q is not installed in workspace manifest", name)
		}
		targets = append(targets, found)
	} else {
		for i := range manifest.Packages {
			targets = append(targets, i)
		}
	}

	if len(targets) == 0 {
		return []PackageInfo{}, nil
	}

	updated := make([]PackageInfo, 0, len(targets))
	for _, idx := range targets {
		entry := manifest.Packages[idx]
		if err := validatePackageName(entry.Name); err != nil {
			return nil, err
		}
		destDir, err := confinePackagePath(root, entry.Name)
		if err != nil {
			return nil, err
		}
		switch entry.Kind {
		case PackageKindGit:
			if isGitDir(destDir) {
				if err := updateGit(ctx, destDir); err != nil {
					return nil, fmt.Errorf("piext: update git package %q: %w", entry.Name, err)
				}
				commitSHA, err := resolveGitCommitSHA(ctx, destDir)
				if err != nil {
					return nil, fmt.Errorf("piext: resolve git commit for %q: %w", entry.Name, err)
				}
				manifest.Packages[idx].CommitSHA = commitSHA
			} else {
				commitSHA, _, err := installGitWithCommit(ctx, entry.Source, destDir, root)
				if err != nil {
					return nil, fmt.Errorf("piext: reinstall git package %q: %w", entry.Name, err)
				}
				manifest.Packages[idx].CommitSHA = commitSHA
			}
			manifest.Packages[idx].Integrity = ""
		case PackageKindNPM:
			integrity, err := installNPMWithIntegrity(ctx, m.cfg.WorkspaceRoot, entry.Source, destDir, root)
			if err != nil {
				return nil, fmt.Errorf("piext: update npm package %q: %w", entry.Name, err)
			}
			manifest.Packages[idx].Integrity = integrity
			manifest.Packages[idx].CommitSHA = ""
		case PackageKindLocal:
			if err := installLocal(entry.Source, destDir, root); err != nil {
				return nil, fmt.Errorf("piext: update local package %q: %w", entry.Name, err)
			}
			manifest.Packages[idx].CommitSHA = ""
			manifest.Packages[idx].Integrity = ""
		default:
			return nil, fmt.Errorf("piext: unsupported package kind %q for %q", entry.Kind, entry.Name)
		}
		manifest.Packages[idx].UpdatedAt = time.Now().UTC()
		updatedEntry := manifest.Packages[idx]
		updated = append(updated, inspectPackageDir(updatedEntry.Name, destDir, PackageScopeWorkspace, false, &updatedEntry))
	}

	if err := writePackageManifest(root, manifest); err != nil {
		return nil, err
	}
	if err := m.Reload(ctx); err != nil {
		return nil, fmt.Errorf("piext: packages updated but reload failed: %w", err)
	}
	return updated, nil
}

func validatePackageName(name string) error {
	if name == "" {
		return errors.New("piext: package name is required")
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("piext: invalid package name %q: leading or trailing whitespace", name)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("piext: invalid package name %q: path traversal is not allowed", name)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("piext: invalid package name %q: invalid path separator", name)
	}
	segments := strings.Split(name, "/")
	if len(segments) > 2 {
		return fmt.Errorf("piext: invalid package name %q: at most one '/' scope separator is allowed", name)
	}
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return fmt.Errorf("piext: invalid package name %q: invalid path segment %q", name, seg)
		}
		for _, r := range seg {
			ok := (r >= 'a' && r <= 'z') ||
				(r >= 'A' && r <= 'Z') ||
				(r >= '0' && r <= '9') ||
				r == '-' || r == '_' || r == '@' || r == '.'
			if !ok {
				return fmt.Errorf("piext: invalid package name %q: disallowed character %q", name, r)
			}
		}
	}
	return nil
}

func confinePackagePath(root, name string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("piext: resolve packages root: %w", err)
	}
	dest := filepath.Join(absRoot, filepath.FromSlash(name))
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return "", fmt.Errorf("piext: resolve package path: %w", err)
	}
	if absDest == absRoot || !withinRoot(absRoot, absDest) {
		return "", fmt.Errorf("piext: package path escapes packages root: %s", name)
	}
	// If the packages root exists on disk, verify no existing parent symlink escapes it.
	if canonicalRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		parent := filepath.Dir(absDest)
		if canonicalParent, err := filepath.EvalSymlinks(parent); err == nil {
			if !withinRoot(canonicalRoot, canonicalParent) {
				return "", fmt.Errorf("piext: package parent symlink escapes packages root: %s", name)
			}
		}
	}
	return absDest, nil
}

func (m *Manager) detectPackageSource(source string) (kind string, normalized string, err error) {
	raw := strings.TrimSpace(source)
	if raw == "" {
		return "", "", errors.New("piext: package source is required")
	}
	lower := strings.ToLower(raw)

	if strings.HasPrefix(lower, "npm:") {
		spec := strings.TrimSpace(raw[4:])
		if spec == "" {
			return "", "", errors.New("piext: empty npm package spec")
		}
		return PackageKindNPM, spec, nil
	}

	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "git://") {
		return "", "", errors.New("piext: insecure git transport scheme not allowed; use https://, ssh://, or git@")
	}
	if strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "git@") ||
		strings.HasPrefix(lower, "ssh://") ||
		strings.HasSuffix(lower, ".git") {
		return PackageKindGit, raw, nil
	}

	// Check local filesystem paths (explicit path prefix or existing path on disk).
	localCandidate := raw
	isExplicitPath := strings.HasPrefix(raw, "/") ||
		strings.HasPrefix(raw, "./") ||
		strings.HasPrefix(raw, "../") ||
		strings.HasPrefix(raw, "~/") ||
		raw == "."
	if strings.HasPrefix(localCandidate, "~/") {
		home, err := m.userHome()
		if err != nil {
			return "", "", fmt.Errorf("piext: resolve home directory: %w", err)
		}
		localCandidate = filepath.Join(home, localCandidate[2:])
	}
	if !filepath.IsAbs(localCandidate) {
		localCandidate = filepath.Join(m.cfg.WorkspaceRoot, localCandidate)
	}
	if absLocal, absErr := filepath.Abs(localCandidate); absErr == nil {
		if _, statErr := os.Stat(absLocal); statErr == nil {
			return PackageKindLocal, absLocal, nil
		} else if isExplicitPath {
			return "", "", fmt.Errorf("piext: local package source not found: %s", raw)
		}
	}

	// Bare package spec (e.g. "pi-ext-foo" or "@scope/pkg@1.2.3") defaults to npm.
	return PackageKindNPM, raw, nil
}

func inferPackageName(kind, source string) string {
	switch kind {
	case PackageKindLocal:
		return filepath.Base(filepath.Clean(source))
	case PackageKindGit:
		s := strings.TrimRight(source, "/")
		s = strings.TrimSuffix(s, ".git")
		if idx := strings.LastIndexAny(s, "/:"); idx >= 0 && idx+1 < len(s) {
			return s[idx+1:]
		}
		return s
	case PackageKindNPM:
		s := strings.TrimPrefix(source, "npm:")
		if strings.HasPrefix(s, "@") {
			// Preserve @scope/name while stripping trailing @version.
			if slash := strings.IndexByte(s, '/'); slash > 0 {
				rest := s[slash+1:]
				if at := strings.IndexByte(rest, '@'); at > 0 {
					return s[:slash+1+at]
				}
			}
			return s
		}
		if at := strings.IndexByte(s, '@'); at > 0 {
			return s[:at]
		}
		return s
	default:
		return filepath.Base(source)
	}
}

func readPackageJSONName(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return ""
	}
	var pkg struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return ""
	}
	candidate := strings.TrimSpace(pkg.Name)
	if candidate == "" {
		return ""
	}
	if err := validatePackageName(candidate); err != nil {
		return ""
	}
	return candidate
}

func stageByKindWithProvenance(ctx context.Context, workspaceRoot, kind, source, packagesRoot string) (stagingDir, commitSHA, integrity string, err error) {
	switch kind {
	case PackageKindLocal:
		dir, err := stageLocal(source, packagesRoot)
		return dir, "", "", err
	case PackageKindGit:
		dir, sha, err := stageGitWithCommit(ctx, source, packagesRoot)
		return dir, sha, "", err
	case PackageKindNPM:
		dir, sum, err := stageNPMWithIntegrity(ctx, workspaceRoot, source, packagesRoot)
		return dir, "", sum, err
	default:
		return "", "", "", fmt.Errorf("piext: unknown package kind %q", kind)
	}
}

func installByKindWithProvenance(ctx context.Context, workspaceRoot, kind, source, destDir, packagesRoot string) (commitSHA, integrity string, err error) {
	switch kind {
	case PackageKindLocal:
		return "", "", installLocal(source, destDir, packagesRoot)
	case PackageKindGit:
		sha, _, err := installGitWithCommit(ctx, source, destDir, packagesRoot)
		return sha, "", err
	case PackageKindNPM:
		sum, err := installNPMWithIntegrity(ctx, workspaceRoot, source, destDir, packagesRoot)
		return "", sum, err
	default:
		return "", "", fmt.Errorf("piext: unknown package kind %q", kind)
	}
}

func stageLocal(srcPath, packagesRoot string) (string, error) {
	srcAbs, err := filepath.Abs(srcPath)
	if err != nil {
		return "", fmt.Errorf("piext: resolve local source: %w", err)
	}
	info, err := os.Stat(srcAbs)
	if err != nil {
		return "", fmt.Errorf("piext: local package source: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("piext: local package source must be a directory: %s", srcAbs)
	}

	stagingDir, err := os.MkdirTemp(packagesRoot, ".staging-*")
	if err != nil {
		return "", fmt.Errorf("piext: create staging directory: %w", err)
	}
	if err := copyDirConfined(srcAbs, stagingDir); err != nil {
		_ = os.RemoveAll(stagingDir)
		return "", fmt.Errorf("piext: copy local package: %w", err)
	}
	return stagingDir, nil
}

func installLocal(srcPath, destDir, packagesRoot string) error {
	srcAbs, err := filepath.Abs(srcPath)
	if err != nil {
		return fmt.Errorf("piext: resolve local source: %w", err)
	}
	if withinRoot(srcAbs, destDir) {
		return fmt.Errorf("piext: cannot install local package into itself: %s", srcAbs)
	}
	stagingDir, err := stageLocal(srcAbs, packagesRoot)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()
	return swapStagingDir(stagingDir, destDir)
}

func stageGitWithCommit(ctx context.Context, repoURL, packagesRoot string) (string, string, error) {
	ctx, cancel := WithDefaultPackageTimeout(ctx)
	defer cancel()
	if strings.HasPrefix(repoURL, "-") || strings.HasPrefix(strings.ToLower(strings.TrimSpace(repoURL)), "ext::") {
		return "", "", fmt.Errorf("piext: invalid git url %q", repoURL)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return "", "", fmt.Errorf("piext: git binary not found: %w", err)
	}
	stagingDir, err := os.MkdirTemp(packagesRoot, ".staging-*")
	if err != nil {
		return "", "", fmt.Errorf("piext: create staging directory: %w", err)
	}

	// git clone requires either a non-existent or empty target directory.
	// Disable git hooks, fsmonitor, prompts, and ext:: transport to limit supply-chain execution.
	cmd := exec.CommandContext(ctx, gitPath, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.ext.allow=never", "clone", "--depth", "1", "--", repoURL, stagingDir)
	cmd.Env = packageCmdEnv("GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:http:ssh:git:file")
	out, err := runCappedOutput(cmd, maxPackageCmdOutputBytes)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return "", "", fmt.Errorf("piext: git clone %q failed: %w: %s", repoURL, err, strings.TrimSpace(out))
	}
	commitSHA, err := resolveGitCommitSHA(ctx, stagingDir)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return "", "", fmt.Errorf("piext: resolve git commit for %q: %w", repoURL, err)
	}
	return stagingDir, commitSHA, nil
}

func installGitWithCommit(ctx context.Context, repoURL, destDir, packagesRoot string) (string, string, error) {
	stagingDir, commitSHA, err := stageGitWithCommit(ctx, repoURL, packagesRoot)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()
	if err := swapStagingDir(stagingDir, destDir); err != nil {
		return "", "", err
	}
	return commitSHA, "", nil
}

func installGit(ctx context.Context, repoURL, destDir, packagesRoot string) error {
	_, _, err := installGitWithCommit(ctx, repoURL, destDir, packagesRoot)
	return err
}

func resolveGitCommitSHA(ctx context.Context, dir string) (string, error) {
	ctx, cancel := WithDefaultPackageTimeout(ctx)
	defer cancel()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("piext: git binary not found: %w", err)
	}
	cmd := exec.CommandContext(ctx, gitPath, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.ext.allow=never", "-C", dir, "rev-parse", "HEAD")
	cmd.Env = packageCmdEnv("GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:http:ssh:git:file")
	out, err := runCappedOutput(cmd, 4096)
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD failed: %w: %s", err, strings.TrimSpace(out))
	}
	sha := strings.TrimSpace(out)
	if !isValidGitSHA(sha) {
		return "", fmt.Errorf("piext: unexpected git commit sha %q", sha)
	}
	return sha, nil
}

func isValidGitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func updateGit(ctx context.Context, destDir string) error {
	ctx, cancel := WithDefaultPackageTimeout(ctx)
	defer cancel()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return fmt.Errorf("piext: git binary not found: %w", err)
	}
	cmd := exec.CommandContext(ctx, gitPath, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.ext.allow=never", "-C", destDir, "pull", "--ff-only")
	cmd.Env = packageCmdEnv("GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:http:ssh:git:file")
	out, err := runCappedOutput(cmd, maxPackageCmdOutputBytes)
	if err != nil {
		return fmt.Errorf("git pull --ff-only failed: %w: %s", err, strings.TrimSpace(out))
	}
	return nil
}

const (
	maxPackageLockBytes = 4 << 20
	maxTarballHashBytes = 64 << 20
)

func stageNPMWithIntegrity(ctx context.Context, workspaceRoot, pkgSpec, packagesRoot string) (string, string, error) {
	ctx, cancel := WithDefaultPackageTimeout(ctx)
	defer cancel()
	pkgSpec = strings.TrimSpace(pkgSpec)
	if pkgSpec == "" || strings.HasPrefix(pkgSpec, "-") || strings.ContainsAny(pkgSpec, " \t\r\n") {
		return "", "", fmt.Errorf("piext: invalid npm package spec %q", pkgSpec)
	}
	npmPath, err := exec.LookPath("npm")
	if err != nil {
		return "", "", fmt.Errorf("piext: npm binary not found: %w", err)
	}
	stagingDir, err := os.MkdirTemp(packagesRoot, ".staging-*")
	if err != nil {
		return "", "", fmt.Errorf("piext: create staging directory: %w", err)
	}

	// Always pass --ignore-scripts so untrusted npm packages cannot execute arbitrary
	// preinstall/postinstall hooks on the host during installation.
	cmd := exec.CommandContext(ctx, npmPath, "install", "--ignore-scripts", "--prefix", stagingDir, "--no-audit", "--no-fund", "--omit=dev", "--", pkgSpec)
	cmd.Env = packageCmdEnv()
	out, err := runCappedOutput(cmd, maxPackageCmdOutputBytes)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return "", "", fmt.Errorf("piext: npm install %q failed: %w: %s", pkgSpec, err, strings.TrimSpace(out))
	}

	pkgName := inferPackageName(PackageKindNPM, pkgSpec)
	installedPkgDir := filepath.Join(stagingDir, "node_modules", filepath.FromSlash(pkgName))
	if _, statErr := os.Stat(installedPkgDir); statErr != nil {
		if detected := detectSingleInstalledNPMPackage(stagingDir); detected != "" {
			pkgName = detected
			installedPkgDir = filepath.Join(stagingDir, "node_modules", filepath.FromSlash(pkgName))
		}
	}

	integrity, err := computeNPMIntegrity(workspaceRoot, stagingDir, pkgSpec, pkgName)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return "", "", err
	}

	// Promote the installed npm package's files to the staging root so discovery
	// finds package.json, extensions, and skills while keeping node_modules intact.
	if info, err := os.Stat(installedPkgDir); err == nil && info.IsDir() {
		if err := promoteNPMPackage(installedPkgDir, stagingDir); err != nil {
			_ = os.RemoveAll(stagingDir)
			return "", "", fmt.Errorf("piext: promote npm package %q: %w", pkgSpec, err)
		}
	}
	return stagingDir, integrity, nil
}

func installNPMWithIntegrity(ctx context.Context, workspaceRoot, pkgSpec, destDir, packagesRoot string) (string, error) {
	stagingDir, integrity, err := stageNPMWithIntegrity(ctx, workspaceRoot, pkgSpec, packagesRoot)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()
	if err := swapStagingDir(stagingDir, destDir); err != nil {
		return "", err
	}
	return integrity, nil
}

func detectSingleInstalledNPMPackage(stagingDir string) string {
	nmDir := filepath.Join(stagingDir, "node_modules")
	entries, err := os.ReadDir(nmDir)
	if err != nil {
		return ""
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if strings.HasPrefix(name, "@") && entry.IsDir() {
			scoped, err := os.ReadDir(filepath.Join(nmDir, name))
			if err != nil {
				continue
			}
			for _, sub := range scoped {
				if sub.IsDir() && !strings.HasPrefix(sub.Name(), ".") {
					names = append(names, name+"/"+sub.Name())
				}
			}
			continue
		}
		if entry.IsDir() {
			names = append(names, name)
		}
	}
	if len(names) == 1 {
		return names[0]
	}
	return ""
}

func computeNPMIntegrity(workspaceRoot, stagingDir, pkgSpec, pkgName string) (string, error) {
	if sum, ok, err := hashLocalTarballSHA256(workspaceRoot, pkgSpec); err != nil {
		return "", err
	} else if ok {
		return sum, nil
	}
	return readPackageLockIntegrity(stagingDir, pkgName)
}

func hashLocalTarballSHA256(workspaceRoot, pkgSpec string) (string, bool, error) {
	candidate := strings.TrimSpace(pkgSpec)
	if strings.HasPrefix(strings.ToLower(candidate), "file://") {
		candidate = candidate[len("file://"):]
	}
	lower := strings.ToLower(candidate)
	if !strings.HasSuffix(lower, ".tgz") && !strings.HasSuffix(lower, ".tar.gz") && !strings.HasSuffix(lower, ".tar") {
		return "", false, nil
	}
	if !filepath.IsAbs(candidate) {
		if strings.TrimSpace(workspaceRoot) == "" {
			return "", false, nil
		}
		candidate = filepath.Join(workspaceRoot, candidate)
	}
	cleaned := filepath.Clean(candidate)
	dir, err := os.Open(filepath.Dir(cleaned))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("piext: open tarball directory: %w", err)
	}
	defer dir.Close()
	f, err := safefs.OpenAtNoFollow(dir, filepath.Base(cleaned), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("piext: open tarball %q: %w", pkgSpec, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, fmt.Errorf("piext: stat tarball %q: %w", pkgSpec, err)
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("piext: tarball %q is not a regular file", pkgSpec)
	}
	if info.Size() > maxTarballHashBytes {
		return "", false, fmt.Errorf("piext: tarball %q exceeds %d bytes", pkgSpec, maxTarballHashBytes)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxTarballHashBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("piext: hash tarball %q: %w", pkgSpec, err)
	}
	if n > maxTarballHashBytes {
		return "", false, fmt.Errorf("piext: tarball %q exceeds %d bytes", pkgSpec, maxTarballHashBytes)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), true, nil
}

func readPackageLockIntegrity(stagingDir, pkgName string) (string, error) {
	lockPath := filepath.Join(stagingDir, "package-lock.json")
	data, err := safefs.ReadFileNoFollow(lockPath, maxPackageLockBytes)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("piext: read package-lock.json: %w", err)
	}
	var lock struct {
		Packages map[string]struct {
			Integrity string `json:"integrity"`
		} `json:"packages"`
		Dependencies map[string]struct {
			Integrity string `json:"integrity"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		return "", fmt.Errorf("piext: parse package-lock.json: %w", err)
	}
	if pkgName != "" {
		if entry, ok := lock.Packages["node_modules/"+pkgName]; ok && strings.TrimSpace(entry.Integrity) != "" {
			return strings.TrimSpace(entry.Integrity), nil
		}
		if entry, ok := lock.Dependencies[pkgName]; ok && strings.TrimSpace(entry.Integrity) != "" {
			return strings.TrimSpace(entry.Integrity), nil
		}
	}
	if len(lock.Packages) == 2 {
		for k, v := range lock.Packages {
			if k != "" && strings.TrimSpace(v.Integrity) != "" {
				return strings.TrimSpace(v.Integrity), nil
			}
		}
	}
	return "", nil
}

func promoteNPMPackage(pkgDir, stagingDir string) error {
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "node_modules" {
			continue
		}
		src := filepath.Join(pkgDir, entry.Name())
		dst := filepath.Join(stagingDir, entry.Name())
		if entry.IsDir() {
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			if err := copyDirConfined(src, dst); err != nil {
				return err
			}
			continue
		}
		info, err := os.Stat(src)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := copyRegularFile(src, dst, info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func swapStagingDir(stagingDir, destDir string) error {
	parent := filepath.Dir(destDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("piext: create package parent directory: %w", err)
	}
	var backupDir string
	if _, err := os.Lstat(destDir); err == nil {
		tmpBackup, err := os.MkdirTemp(parent, ".backup-*")
		if err != nil {
			return fmt.Errorf("piext: create package backup path: %w", err)
		}
		if err := os.Remove(tmpBackup); err != nil {
			return fmt.Errorf("piext: prepare package backup path: %w", err)
		}
		if err := os.Rename(destDir, tmpBackup); err != nil {
			return fmt.Errorf("piext: backup existing package directory: %w", err)
		}
		backupDir = tmpBackup
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("piext: stat existing package directory: %w", err)
	}

	if err := os.Rename(stagingDir, destDir); err != nil {
		if backupDir != "" {
			if restoreErr := os.Rename(backupDir, destDir); restoreErr != nil {
				return fmt.Errorf("piext: move staged package into place: %w (rollback failed: %v)", err, restoreErr)
			}
		}
		return fmt.Errorf("piext: move staged package into place: %w", err)
	}
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func copyDirConfined(srcRoot, dstRoot string) error {
	canonicalSrc, err := filepath.EvalSymlinks(srcRoot)
	if err != nil {
		return err
	}
	visited := map[string]bool{canonicalSrc: true}
	return copyDirConfinedVisited(srcRoot, dstRoot, canonicalSrc, visited)
}

func copyDirConfinedVisited(srcRoot, dstRoot, confinementRoot string, visited map[string]bool) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstRoot, rel)
		if d.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return fmt.Errorf("broken symlink %s: %w", rel, err)
			}
			if !withinRoot(confinementRoot, resolved) {
				return fmt.Errorf("symlink %s escapes package source directory", rel)
			}
			info, err := os.Stat(resolved)
			if err != nil {
				return err
			}
			if info.IsDir() {
				parentCanonical, pErr := filepath.EvalSymlinks(filepath.Dir(path))
				if visited[resolved] || (pErr == nil && withinRoot(resolved, parentCanonical)) {
					return fmt.Errorf("symlink cycle detected at %s", rel)
				}
				visited[resolved] = true
				defer delete(visited, resolved)
				return copyDirConfinedVisited(resolved, target, confinementRoot, visited)
			}
			return copyRegularFile(resolved, target, info.Mode().Perm())
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyRegularFile(path, target, info.Mode().Perm())
	})
}

func copyRegularFile(src, dst string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func readPackageManifest(root string) (PackageManifestFile, error) {
	path := filepath.Join(root, packageManifestFilename)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return PackageManifestFile{}, nil
	}
	if err != nil {
		return PackageManifestFile{}, fmt.Errorf("piext: read package manifest: %w", err)
	}
	var manifest PackageManifestFile
	if len(strings.TrimSpace(string(data))) == 0 {
		return manifest, nil
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return PackageManifestFile{}, fmt.Errorf("piext: parse package manifest: %w", err)
	}
	return manifest, nil
}

func writePackageManifest(root string, manifest PackageManifestFile) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("piext: create packages root: %w", err)
	}
	if manifest.Packages == nil {
		manifest.Packages = []PackageManifestEntry{}
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("piext: marshal package manifest: %w", err)
	}
	data = append(data, '\n')
	if err := safefs.WriteFileAtomic(filepath.Join(root, packageManifestFilename), data, 0o600); err != nil {
		return fmt.Errorf("piext: commit package manifest: %w", err)
	}
	return nil
}

func inspectPackageDir(name, dir, scope string, readOnly bool, meta *PackageManifestEntry) PackageInfo {
	info := PackageInfo{
		Name:     name,
		Scope:    scope,
		Path:     dir,
		ReadOnly: readOnly,
	}
	if meta != nil {
		info.Source = meta.Source
		info.Kind = meta.Kind
		info.CommitSHA = meta.CommitSHA
		info.Integrity = meta.Integrity
		info.InstalledAt = meta.InstalledAt
		info.UpdatedAt = meta.UpdatedAt
	} else if isGitDir(dir) {
		info.Kind = PackageKindGit
	} else {
		info.Kind = PackageKindLocal
	}

	cls := ClassifyPackageDir(dir)
	info.Category = cls.Category
	if cls.AutoSkip {
		info.AutoSkipped = true
		info.AutoSkipReason = cls.Reason
	}

	exts, _ := discoverPackageExtensions(dir, "package")
	info.ExtensionCount = len(exts)
	if len(exts) > 0 {
		info.Extensions = make([]string, 0, len(exts))
		for _, ext := range exts {
			extName := ext.Name
			if extName == "" {
				extName = extensionName(ext.Path)
			}
			info.Extensions = append(info.Extensions, extName)
		}
		sort.Strings(info.Extensions)
	}

	skills := discoverPackageSkills(dir, "package")
	info.SkillCount = len(skills)
	if len(skills) > 0 {
		info.Skills = make([]string, 0, len(skills))
		for _, skill := range skills {
			info.Skills = append(info.Skills, skill.Name)
		}
		sort.Strings(info.Skills)
	}
	return info
}

func isGitDir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

const maxPackageCmdOutputBytes = 64 << 10

var allowedPackageEnvKeys = []string{
	"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR", "TERM",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "NPM_CONFIG_CACHE",
}

func packageCmdEnv(extra ...string) []string {
	env := make([]string, 0, len(allowedPackageEnvKeys)+len(extra))
	for _, key := range allowedPackageEnvKeys {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return append(env, extra...)
}

type cappedOutputBuffer struct {
	limit     int
	buf       []byte
	truncated bool
}

func (b *cappedOutputBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(b.buf) >= b.limit {
		b.truncated = true
		return n, nil
	}
	rem := b.limit - len(b.buf)
	if len(p) > rem {
		b.buf = append(b.buf, p[:rem]...)
		b.truncated = true
	} else {
		b.buf = append(b.buf, p...)
	}
	return n, nil
}

func runCappedOutput(cmd *exec.Cmd, limit int) (string, error) {
	buf := &cappedOutputBuffer{limit: limit}
	cmd.Stdout = buf
	cmd.Stderr = buf
	err := cmd.Run()
	out := string(buf.buf)
	if buf.truncated {
		out += "\n... (output truncated)"
	}
	return out, err
}
