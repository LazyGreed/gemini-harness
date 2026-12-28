package piext_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestPackageInstallListUpdateRemoveAndHotReload(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()

	// Create a local source package with an extension + command + skill.
	srcDir := filepath.Join(t.TempDir(), "demo-src")
	testutil.WriteFile(t, filepath.Join(srcDir, "package.json"), `{
  "name": "demo-pkg",
  "pi": {
    "extensions": ["index.js"]
  }
}`)
	testutil.WriteFile(t, filepath.Join(srcDir, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "pkg_greet",
      description: "Greet from package",
      parameters: { type: "object", properties: { name: { type: "string" } } },
      async execute(_id, params) { return "v1:" + (params.name || "world"); },
    });
    pi.registerCommand({
      name: "pkg_ping",
      description: "Ping from package",
      handler() { return { ver: 1 }; },
    });
  },
};
`)
	testutil.WriteFile(t, filepath.Join(srcDir, "skills", "demo-skill", "SKILL.md"), `---
name: demo-skill
description: Demo bundled skill
---
# Demo Skill
`)

	// Also create a read-only global package under ~/.pi/agent/packages/.
	globalPkg := filepath.Join(home, ".pi", "agent", "packages", "global-pkg")
	testutil.WriteFile(t, filepath.Join(globalPkg, "package.json"), `{
  "name": "global-pkg",
  "pi": { "extensions": ["ext.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(globalPkg, "ext.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "global_echo",
      async execute() { return "global-ok"; },
    });
  },
};
`)
	testutil.WriteFile(t, filepath.Join(globalPkg, "SKILL.md"), `---
name: global-skill
description: Global package skill
---
`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())

	// 1. Install local package -> hot-reloads immediately.
	installed, err := m.InstallPackage(ctx, srcDir, "demo-pkg")
	if err != nil {
		t.Fatalf("InstallPackage failed: %v", err)
	}
	if installed.Name != "demo-pkg" || installed.Kind != piext.PackageKindLocal || installed.Scope != piext.PackageScopeWorkspace || installed.ReadOnly {
		t.Fatalf("unexpected installed PackageInfo: %+v", installed)
	}
	if installed.ExtensionCount != 1 || installed.SkillCount != 1 {
		t.Fatalf("expected 1 extension and 1 skill, got %+v", installed)
	}
	if installed.InstalledAt.IsZero() || installed.UpdatedAt.IsZero() {
		t.Fatalf("expected non-zero timestamps: %+v", installed)
	}

	// Verify .manifest.json was written with expected fields.
	manifestBytes, err := os.ReadFile(filepath.Join(workspace, ".pi", "packages", ".manifest.json"))
	if err != nil {
		t.Fatalf("read .manifest.json: %v", err)
	}
	var mf piext.PackageManifestFile
	if err := json.Unmarshal(manifestBytes, &mf); err != nil {
		t.Fatalf("parse .manifest.json: %v", err)
	}
	if len(mf.Packages) != 1 || mf.Packages[0].Name != "demo-pkg" || mf.Packages[0].Kind != piext.PackageKindLocal {
		t.Fatalf("unexpected manifest contents: %+v", mf)
	}
	// Local packages omit optional commit_sha and integrity fields.
	if strings.Contains(string(manifestBytes), `"commit_sha"`) || strings.Contains(string(manifestBytes), `"integrity"`) {
		t.Fatalf("local package manifest should omit commit_sha and integrity: %s", manifestBytes)
	}

	// Verify hot-loaded tool, command, and skill are immediately callable/visible.
	out, err := m.CallTool(ctx, "pkg_greet", map[string]any{"name": "alice"})
	if err != nil {
		t.Fatalf("CallTool pkg_greet failed: %v", err)
	}
	if out != "v1:alice" {
		t.Fatalf("expected v1:alice, got %#v", out)
	}
	cmdOut, err := m.CallCommand(ctx, "pkg_ping", map[string]any{})
	if err != nil {
		t.Fatalf("CallCommand pkg_ping failed: %v", err)
	}
	if cm, ok := cmdOut.(map[string]any); !ok || cm["ver"] != float64(1) {
		t.Fatalf("unexpected pkg_ping output: %#v", cmdOut)
	}
	status := m.Status()
	foundSkill := false
	for _, s := range status.Skills {
		if s.Name == "demo-skill" {
			foundSkill = true
			break
		}
	}
	if !foundSkill {
		t.Fatalf("expected hot-loaded package skill demo-skill in Status().Skills, got %+v", status.Skills)
	}

	// 2. ListPackages returns both workspace and read-only global packages.
	listed, err := m.ListPackages()
	if err != nil {
		t.Fatalf("ListPackages failed: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 packages (workspace + global), got %+v", listed)
	}
	if listed[0].Name != "demo-pkg" || listed[0].Scope != piext.PackageScopeWorkspace || listed[0].ReadOnly {
		t.Fatalf("expected workspace demo-pkg first, got %+v", listed[0])
	}
	if listed[1].Name != "global-pkg" || listed[1].Scope != piext.PackageScopeGlobal || !listed[1].ReadOnly || listed[1].ExtensionCount != 1 || listed[1].SkillCount != 1 {
		t.Fatalf("expected read-only global-pkg second, got %+v", listed[1])
	}

	// 3. Update local source and call UpdatePackage -> hot-reloads v2.
	testutil.WaitUntil(t, time.Second, "clock tick past InstalledAt", func() bool {
		return time.Now().UTC().After(installed.InstalledAt)
	})
	testutil.WriteFile(t, filepath.Join(srcDir, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "pkg_greet",
      description: "Greet from package v2",
      parameters: { type: "object", properties: { name: { type: "string" } } },
      async execute(_id, params) { return "v2:" + (params.name || "world"); },
    });
  },
};
`)
	updated, err := m.UpdatePackage(ctx, "demo-pkg")
	if err != nil {
		t.Fatalf("UpdatePackage failed: %v", err)
	}
	if len(updated) != 1 || !updated[0].UpdatedAt.After(installed.InstalledAt) {
		t.Fatalf("unexpected UpdatePackage result: %+v (installed_at=%v)", updated, installed.InstalledAt)
	}
	out2, err := m.CallTool(ctx, "pkg_greet", map[string]any{"name": "bob"})
	if err != nil {
		t.Fatalf("CallTool after update failed: %v", err)
	}
	if out2 != "v2:bob" {
		t.Fatalf("expected v2:bob after hot-reload update, got %#v", out2)
	}

	// UpdatePackage("") updates all workspace packages.
	updatedAll, err := m.UpdatePackage(ctx, "")
	if err != nil {
		t.Fatalf("UpdatePackage all failed: %v", err)
	}
	if len(updatedAll) != 1 || updatedAll[0].Name != "demo-pkg" {
		t.Fatalf("unexpected UpdatePackage('') result: %+v", updatedAll)
	}

	// 4. RemovePackage deletes files, updates manifest, and hot-unloads tool.
	if err := m.RemovePackage(ctx, "demo-pkg"); err != nil {
		t.Fatalf("RemovePackage failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".pi", "packages", "demo-pkg")); !os.IsNotExist(err) {
		t.Fatalf("expected package directory to be removed, stat err=%v", err)
	}
	if _, err := m.CallTool(ctx, "pkg_greet", map[string]any{"name": "carol"}); err == nil {
		t.Fatalf("expected pkg_greet to be unloaded after RemovePackage")
	}
	listedAfter, err := m.ListPackages()
	if err != nil {
		t.Fatalf("ListPackages after remove failed: %v", err)
	}
	if len(listedAfter) != 1 || listedAfter[0].Name != "global-pkg" {
		t.Fatalf("expected only global-pkg remaining, got %+v", listedAfter)
	}
}

func TestPackageScopedNameInstallAndRemove(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()

	srcDir := filepath.Join(t.TempDir(), "scoped-src")
	testutil.WriteFile(t, filepath.Join(srcDir, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "scoped_tool",
      async execute() { return "scoped-ok"; },
    });
  },
};
`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	info, err := m.InstallPackage(ctx, srcDir, "@acme/helper")
	if err != nil {
		t.Fatalf("InstallPackage scoped failed: %v", err)
	}
	if info.Name != "@acme/helper" || info.ExtensionCount != 1 {
		t.Fatalf("unexpected scoped PackageInfo: %+v", info)
	}
	out, err := m.CallTool(ctx, "scoped_tool", nil)
	if err != nil || out != "scoped-ok" {
		t.Fatalf("expected scoped_tool to hot-load, out=%#v err=%v", out, err)
	}

	if err := m.RemovePackage(ctx, "@acme/helper"); err != nil {
		t.Fatalf("RemovePackage scoped failed: %v", err)
	}
	// Empty @acme scope directory should be cleaned up.
	if _, err := os.Stat(filepath.Join(workspace, ".pi", "packages", "@acme")); !os.IsNotExist(err) {
		t.Fatalf("expected empty @acme scope directory to be cleaned up, err=%v", err)
	}
}

func TestPackagePathTraversalAndNameValidation(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()

	srcDir := filepath.Join(t.TempDir(), "valid-src")
	testutil.WriteFile(t, filepath.Join(srcDir, "index.js"), `module.exports = { activate() {} };`)

	// Canary file outside .pi/packages/ that must never be touched.
	canary := filepath.Join(workspace, ".pi", "canary.txt")
	testutil.WriteFile(t, canary, "keep-me")

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())

	badNames := []string{
		"..",
		"../canary.txt",
		"../escape",
		"foo/../bar",
		"foo/bar/baz",
		"/abs",
		"trailing/",
		"bad\\slash",
		".hidden",
		".manifest.json",
		"space name",
		"semi;colon",
		" leading",
	}
	for _, bad := range badNames {
		if _, err := m.InstallPackage(ctx, srcDir, bad); err == nil {
			t.Errorf("InstallPackage accepted invalid name %q", bad)
		}
		if err := m.RemovePackage(ctx, bad); err == nil {
			t.Errorf("RemovePackage accepted invalid name %q", bad)
		}
		if _, err := m.UpdatePackage(ctx, bad); err == nil {
			t.Errorf("UpdatePackage accepted invalid name %q", bad)
		}
	}

	if data := testutil.ReadFile(t, canary); data != "keep-me" {
		t.Fatalf("canary file was modified or removed: data=%q", data)
	}
}

func TestPackageGitInstallAndUpdate(t *testing.T) {
	requireRuntime(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary required")
	}
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()

	// Create a bare git repository with a .git suffix so DetectSource treats it as git.
	bareRepo := filepath.Join(t.TempDir(), "git-ext.git")
	if err := os.MkdirAll(bareRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, bareRepo, "init", "--bare")

	workRepo := filepath.Join(t.TempDir(), "work")
	testutil.Git(t, filepath.Dir(workRepo), "clone", bareRepo, workRepo)
	testutil.WriteFile(t, filepath.Join(workRepo, "package.json"), `{
  "name": "git-ext",
  "pi": { "extensions": ["index.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(workRepo, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "git_ver",
      async execute() { return "git-v1"; },
    });
  },
};
`)
	testutil.CommitAll(t, workRepo, "v1")
	testutil.Git(t, workRepo, "push", "origin", "HEAD")

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())

	// Install with empty name -> inferred as "git-ext".
	info, err := m.InstallPackage(ctx, bareRepo, "")
	if err != nil {
		t.Fatalf("InstallPackage git failed: %v", err)
	}
	if info.Name != "git-ext" || info.Kind != piext.PackageKindGit {
		t.Fatalf("unexpected git PackageInfo: %+v", info)
	}
	v1SHA := strings.TrimSpace(testutil.Git(t, workRepo, "rev-parse", "HEAD"))
	if info.CommitSHA != v1SHA {
		t.Fatalf("expected git CommitSHA %q after install, got %q", v1SHA, info.CommitSHA)
	}
	out, err := m.CallTool(ctx, "git_ver", nil)
	if err != nil || out != "git-v1" {
		t.Fatalf("expected git-v1, got out=%#v err=%v", out, err)
	}

	// Verify .manifest.json persisted commit_sha.
	mfRaw, err := os.ReadFile(filepath.Join(workspace, ".pi", "packages", ".manifest.json"))
	if err != nil {
		t.Fatalf("read manifest after git install: %v", err)
	}
	var mfV1 piext.PackageManifestFile
	if err := json.Unmarshal(mfRaw, &mfV1); err != nil {
		t.Fatalf("parse manifest after git install: %v", err)
	}
	if len(mfV1.Packages) != 1 || mfV1.Packages[0].CommitSHA != v1SHA {
		t.Fatalf("expected manifest CommitSHA %q, got %+v", v1SHA, mfV1.Packages)
	}

	// Push v2 commit and update via git pull --ff-only.
	testutil.WriteFile(t, filepath.Join(workRepo, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "git_ver",
      async execute() { return "git-v2"; },
    });
  },
};
`)
	testutil.CommitAll(t, workRepo, "v2")
	testutil.Git(t, workRepo, "push", "origin", "HEAD")
	v2SHA := strings.TrimSpace(testutil.Git(t, workRepo, "rev-parse", "HEAD"))

	updatedGit, err := m.UpdatePackage(ctx, "git-ext")
	if err != nil {
		t.Fatalf("UpdatePackage git failed: %v", err)
	}
	if len(updatedGit) != 1 || updatedGit[0].CommitSHA != v2SHA {
		t.Fatalf("expected updated git CommitSHA %q, got %+v", v2SHA, updatedGit)
	}
	mfRaw2, err := os.ReadFile(filepath.Join(workspace, ".pi", "packages", ".manifest.json"))
	if err != nil {
		t.Fatalf("read manifest after git update: %v", err)
	}
	var mfV2 piext.PackageManifestFile
	if err := json.Unmarshal(mfRaw2, &mfV2); err != nil {
		t.Fatalf("parse manifest after git update: %v", err)
	}
	if len(mfV2.Packages) != 1 || mfV2.Packages[0].CommitSHA != v2SHA {
		t.Fatalf("expected manifest CommitSHA %q after update, got %+v", v2SHA, mfV2.Packages)
	}
	out2, err := m.CallTool(ctx, "git_ver", nil)
	if err != nil || out2 != "git-v2" {
		t.Fatalf("expected git-v2 after git pull --ff-only, got out=%#v err=%v", out2, err)
	}
}

func TestDetectPackageSourceAndInferName(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	localDir := filepath.Join(workspace, "local-ext")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	installer := m.PackageInstaller()

	cases := []struct {
		source   string
		wantKind string
		wantName string
	}{
		{localDir, piext.PackageKindLocal, "local-ext"},
		{"./local-ext", piext.PackageKindLocal, "local-ext"},
		{"https://github.com/acme/pi-foo.git", piext.PackageKindGit, "pi-foo"},
		{"git@github.com:acme/pi-bar.git", piext.PackageKindGit, "pi-bar"},
		{"ssh://git@github.com/acme/pi-baz", piext.PackageKindGit, "pi-baz"},
		{"npm:pi-ext-hello@1.2.3", piext.PackageKindNPM, "pi-ext-hello"},
		{"npm:@acme/pi-ext@2.0.0", piext.PackageKindNPM, "@acme/pi-ext"},
		{"@acme/pi-bare", piext.PackageKindNPM, "@acme/pi-bare"},
		{"pi-bare-pkg", piext.PackageKindNPM, "pi-bare-pkg"},
	}

	for _, tc := range cases {
		kind, norm, err := installer.DetectSource(tc.source)
		if err != nil {
			t.Errorf("DetectSource(%q) unexpected error: %v", tc.source, err)
			continue
		}
		if kind != tc.wantKind {
			t.Errorf("DetectSource(%q) kind = %q, want %q", tc.source, kind, tc.wantKind)
		}
		gotName := installer.InferName(kind, norm)
		if gotName != tc.wantName {
			t.Errorf("InferName(%q, %q) = %q, want %q", kind, norm, gotName, tc.wantName)
		}
	}
}

func TestInstallGitRejectsExtProtocol(t *testing.T) {
	root := t.TempDir()
	var installer piext.PackageInstaller
	err := installer.InstallGit(context.Background(), "ext::sh -c touch% /tmp/pwned.git", filepath.Join(root, "pkg"), root)
	if err == nil || !strings.Contains(err.Error(), "invalid git url") {
		t.Fatalf("expected ext:: git url rejection, got: %v", err)
	}
}

func TestPackageInstallUsesPackageJSONName(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	m := newTestManager(t, workspace, home, piext.DefaultPermissions())

	// 1. Local directory whose basename differs from package.json "name".
	localSrc := filepath.Join(t.TempDir(), "random-folder-123")
	testutil.WriteFile(t, filepath.Join(localSrc, "package.json"), `{
  "name": "canonical-pkg",
  "pi": { "extensions": ["index.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(localSrc, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({ name: "canon_tool", async execute() { return "ok"; } });
  },
};
`)
	info, err := m.InstallPackage(ctx, localSrc, "")
	if err != nil {
		t.Fatalf("InstallPackage local with package.json name failed: %v", err)
	}
	if info.Name != "canonical-pkg" {
		t.Fatalf("expected package.json name %q, got %q", "canonical-pkg", info.Name)
	}

	// 2. Scoped package.json "name".
	scopedSrc := filepath.Join(t.TempDir(), "scoped-folder-456")
	testutil.WriteFile(t, filepath.Join(scopedSrc, "package.json"), `{
  "name": "@acme/pkg-json-ext",
  "pi": { "extensions": ["index.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(scopedSrc, "index.js"), `module.exports = { activate() {} };`)
	scopedInfo, err := m.InstallPackage(ctx, scopedSrc, "")
	if err != nil {
		t.Fatalf("InstallPackage scoped package.json name failed: %v", err)
	}
	if scopedInfo.Name != "@acme/pkg-json-ext" {
		t.Fatalf("expected scoped package.json name %q, got %q", "@acme/pkg-json-ext", scopedInfo.Name)
	}

	// 3. Invalid package.json "name" (path traversal) safely falls back to directory basename.
	unsafeSrc := filepath.Join(t.TempDir(), "safe-fallback-dir")
	testutil.WriteFile(t, filepath.Join(unsafeSrc, "package.json"), `{
  "name": "../escape",
  "pi": { "extensions": ["index.js"] }
}`)
	testutil.WriteFile(t, filepath.Join(unsafeSrc, "index.js"), `module.exports = { activate() {} };`)
	fallbackInfo, err := m.InstallPackage(ctx, unsafeSrc, "")
	if err != nil {
		t.Fatalf("InstallPackage with unsafe package.json name failed: %v", err)
	}
	if fallbackInfo.Name != "safe-fallback-dir" {
		t.Fatalf("expected fallback to directory basename %q, got %q", "safe-fallback-dir", fallbackInfo.Name)
	}

	// 4. Git repository whose slug differs from package.json "name".
	if _, err := exec.LookPath("git"); err == nil {
		bareRepo := filepath.Join(t.TempDir(), "arbitrary-repo-slug.git")
		if err := os.MkdirAll(bareRepo, 0o755); err != nil {
			t.Fatal(err)
		}
		testutil.Git(t, bareRepo, "init", "--bare")
		workRepo := filepath.Join(t.TempDir(), "work-pkg-name")
		testutil.Git(t, filepath.Dir(workRepo), "clone", bareRepo, workRepo)
		testutil.WriteFile(t, filepath.Join(workRepo, "package.json"), `{
  "name": "git-pkg-json-name",
  "pi": { "extensions": ["index.js"] }
}`)
		testutil.WriteFile(t, filepath.Join(workRepo, "index.js"), `module.exports = { activate() {} };`)
		testutil.CommitAll(t, workRepo, "init")
		testutil.Git(t, workRepo, "push", "origin", "HEAD")

		gitInfo, err := m.InstallPackage(ctx, bareRepo, "")
		if err != nil {
			t.Fatalf("InstallPackage git with package.json name failed: %v", err)
		}
		if gitInfo.Name != "git-pkg-json-name" {
			t.Fatalf("expected git package.json name %q, got %q", "git-pkg-json-name", gitInfo.Name)
		}
	}
}

func TestPackageSymlinkCycleRejectedAndSwapPreservesExistingOnFailure(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	m := newTestManager(t, workspace, home, piext.DefaultPermissions())

	// 1. Symlink cycle inside local package directory must be rejected cleanly.
	cycleSrc := filepath.Join(t.TempDir(), "cycle-pkg")
	testutil.WriteFile(t, filepath.Join(cycleSrc, "sub", "index.js"), `module.exports = { activate() {} };`)
	if err := os.Symlink(cycleSrc, filepath.Join(cycleSrc, "sub", "loop")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InstallPackage(ctx, cycleSrc, "cycle-pkg"); err == nil || !strings.Contains(err.Error(), "symlink cycle") {
		t.Fatalf("expected symlink cycle error, got %v", err)
	}

	// 2. SwapStagingDir must restore existing destDir if rename of stagingDir fails.
	destDir := filepath.Join(t.TempDir(), "existing-pkg")
	marker := filepath.Join(destDir, "keep.txt")
	testutil.WriteFile(t, marker, "intact-v1")
	var installer piext.PackageInstaller
	missingStaging := filepath.Join(t.TempDir(), "does-not-exist")
	if err := installer.SwapStagingDir(missingStaging, destDir); err == nil {
		t.Fatal("expected SwapStagingDir to fail when stagingDir is missing")
	}
	if got := testutil.ReadFile(t, marker); got != "intact-v1" {
		t.Fatalf("existing package was lost after failed swap: got %q", got)
	}
}

func TestPackageManifestBackwardsCompatAndNPMIntegrity(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()

	// 1. Legacy .manifest.json without commit_sha/integrity parses cleanly.
	pkgsRoot := filepath.Join(workspace, ".pi", "packages")
	legacyPkg := filepath.Join(pkgsRoot, "legacy-pkg")
	testutil.WriteFile(t, filepath.Join(legacyPkg, "package.json"), `{"name":"legacy-pkg","pi":{"extensions":["index.js"]}}`)
	testutil.WriteFile(t, filepath.Join(legacyPkg, "index.js"), `module.exports = { activate() {} };`)
	testutil.WriteFile(t, filepath.Join(pkgsRoot, ".manifest.json"), `{
  "packages": [
    {
      "name": "legacy-pkg",
      "source": "/old/legacy-pkg",
      "kind": "local",
      "installed_at": "2025-01-01T00:00:00Z",
      "updated_at": "2025-01-01T00:00:00Z"
    }
  ]
}`)

	m := newTestManager(t, workspace, home, piext.DefaultPermissions())
	defer func() { _ = m.Close() }()
	listed, err := m.ListPackages()
	if err != nil {
		t.Fatalf("ListPackages with legacy manifest: %v", err)
	}
	if len(listed) != 1 || listed[0].Name != "legacy-pkg" || listed[0].CommitSHA != "" || listed[0].Integrity != "" {
		t.Fatalf("unexpected legacy PackageInfo: %+v", listed)
	}

	// 2. Local tarball npm:<path.tgz> records SHA-256 tarball integrity hash.
	tarballPath := filepath.Join(t.TempDir(), "tarball-pkg-1.0.0.tgz")
	writeSimplePackageTarball(t, tarballPath, "tarball-pkg", `module.exports = { activate() {} };`)
	tbBytes, err := os.ReadFile(tarballPath)
	if err != nil {
		t.Fatalf("read tarball: %v", err)
	}
	tbSum := sha256.Sum256(tbBytes)
	wantTarballIntegrity := "sha256:" + hex.EncodeToString(tbSum[:])

	// Fake npm binary handles offline local tarball and lockfile SRI tests.
	binDir := t.TempDir()
	fakeNPM := filepath.Join(binDir, "npm")
	script := `#!/bin/sh
prefix=""
spec=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--prefix" ]; then
    prefix="$arg"
    prev=""
    continue
  fi
  prev="$arg"
  spec="$arg"
done
case "$spec" in
  *.tgz)
    mkdir -p "$prefix/node_modules/tarball-pkg"
    tar -xzf "$spec" -C "$prefix/node_modules/tarball-pkg"
    ;;
  lock-pkg*)
    mkdir -p "$prefix/node_modules/lock-pkg"
    printf '{"name":"lock-pkg","pi":{"extensions":["index.js"]}}' > "$prefix/node_modules/lock-pkg/package.json"
    printf 'module.exports = { activate() {} };' > "$prefix/node_modules/lock-pkg/index.js"
    printf '{"name":"tmp","lockfileVersion":3,"packages":{"":{},"node_modules/lock-pkg":{"version":"1.0.0","integrity":"sha512-abcDEF123=="}}}' > "$prefix/package-lock.json"
    ;;
  *)
    exit 1
    ;;
esac
`
	if err := os.WriteFile(fakeNPM, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake npm: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	tbInfo, err := m.InstallPackage(ctx, "npm:"+tarballPath, "tarball-pkg")
	if err != nil {
		t.Fatalf("InstallPackage tarball: %v", err)
	}
	if tbInfo.Integrity != wantTarballIntegrity {
		t.Fatalf("expected tarball integrity %q, got %q", wantTarballIntegrity, tbInfo.Integrity)
	}

	// 3. Registry-style npm spec records package-lock.json SRI integrity.
	lockInfo, err := m.InstallPackage(ctx, "npm:lock-pkg@1.0.0", "lock-pkg")
	if err != nil {
		t.Fatalf("InstallPackage lock-pkg: %v", err)
	}
	if lockInfo.Integrity != "sha512-abcDEF123==" {
		t.Fatalf("expected lockfile integrity %q, got %q", "sha512-abcDEF123==", lockInfo.Integrity)
	}

	mfBytes, err := os.ReadFile(filepath.Join(pkgsRoot, ".manifest.json"))
	if err != nil {
		t.Fatalf("read .manifest.json: %v", err)
	}
	var mf piext.PackageManifestFile
	if err := json.Unmarshal(mfBytes, &mf); err != nil {
		t.Fatalf("parse .manifest.json: %v", err)
	}
	byName := map[string]piext.PackageManifestEntry{}
	for _, entry := range mf.Packages {
		byName[entry.Name] = entry
	}
	if byName["tarball-pkg"].Integrity != wantTarballIntegrity {
		t.Fatalf("manifest missing tarball integrity: %+v", byName["tarball-pkg"])
	}
	if byName["lock-pkg"].Integrity != "sha512-abcDEF123==" {
		t.Fatalf("manifest missing lockfile integrity: %+v", byName["lock-pkg"])
	}
}

func writeSimplePackageTarball(t *testing.T, path, pkgName, indexJS string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create tarball: %v", err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	files := map[string]string{
		"package.json": `{"name":"` + pkgName + `","pi":{"extensions":["index.js"]}}`,
		"index.js":     indexJS,
	}
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
}
