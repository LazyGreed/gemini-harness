package piext

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func TestPackageInstallListUpdateRemoveAndHotReload(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()

	// Create a local source package with an extension + command + skill.
	srcDir := filepath.Join(t.TempDir(), "demo-src")
	writeFile(t, filepath.Join(srcDir, "package.json"), `{
  "name": "demo-pkg",
  "pi": {
    "extensions": ["index.js"]
  }
}`)
	writeFile(t, filepath.Join(srcDir, "index.js"), `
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
	writeFile(t, filepath.Join(srcDir, "skills", "demo-skill", "SKILL.md"), `---
name: demo-skill
description: Demo bundled skill
---
# Demo Skill
`)

	// Also create a read-only global package under ~/.pi/agent/packages/.
	globalPkg := filepath.Join(home, ".pi", "agent", "packages", "global-pkg")
	writeFile(t, filepath.Join(globalPkg, "package.json"), `{
  "name": "global-pkg",
  "pi": { "extensions": ["ext.js"] }
}`)
	writeFile(t, filepath.Join(globalPkg, "ext.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "global_echo",
      async execute() { return "global-ok"; },
    });
  },
};
`)
	writeFile(t, filepath.Join(globalPkg, "SKILL.md"), `---
name: global-skill
description: Global package skill
---
`)

	m := newTestManager(t, workspace, home, DefaultPermissions())

	// 1. Install local package -> hot-reloads immediately.
	installed, err := m.InstallPackage(ctx, srcDir, "demo-pkg")
	if err != nil {
		t.Fatalf("InstallPackage failed: %v", err)
	}
	if installed.Name != "demo-pkg" || installed.Kind != PackageKindLocal || installed.Scope != PackageScopeWorkspace || installed.ReadOnly {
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
	var mf packageManifestFile
	if err := json.Unmarshal(manifestBytes, &mf); err != nil {
		t.Fatalf("parse .manifest.json: %v", err)
	}
	if len(mf.Packages) != 1 || mf.Packages[0].Name != "demo-pkg" || mf.Packages[0].Kind != PackageKindLocal {
		t.Fatalf("unexpected manifest contents: %+v", mf)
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
	if listed[0].Name != "demo-pkg" || listed[0].Scope != PackageScopeWorkspace || listed[0].ReadOnly {
		t.Fatalf("expected workspace demo-pkg first, got %+v", listed[0])
	}
	if listed[1].Name != "global-pkg" || listed[1].Scope != PackageScopeGlobal || !listed[1].ReadOnly || listed[1].ExtensionCount != 1 || listed[1].SkillCount != 1 {
		t.Fatalf("expected read-only global-pkg second, got %+v", listed[1])
	}

	// 3. Update local source and call UpdatePackage -> hot-reloads v2.
	time.Sleep(5 * time.Millisecond)
	writeFile(t, filepath.Join(srcDir, "index.js"), `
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
	writeFile(t, filepath.Join(srcDir, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "scoped_tool",
      async execute() { return "scoped-ok"; },
    });
  },
};
`)

	m := newTestManager(t, workspace, home, DefaultPermissions())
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
	writeFile(t, filepath.Join(srcDir, "index.js"), `module.exports = { activate() {} };`)

	// Canary file outside .pi/packages/ that must never be touched.
	canary := filepath.Join(workspace, ".pi", "canary.txt")
	writeFile(t, canary, "keep-me")

	m := newTestManager(t, workspace, home, DefaultPermissions())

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

	if data, err := os.ReadFile(canary); err != nil || string(data) != "keep-me" {
		t.Fatalf("canary file was modified or removed: data=%q err=%v", string(data), err)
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

	// Create a bare git repository with a .git suffix so detectPackageSource treats it as git.
	bareRepo := filepath.Join(t.TempDir(), "git-ext.git")
	if err := os.MkdirAll(bareRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, bareRepo, "init", "--bare")

	workRepo := filepath.Join(t.TempDir(), "work")
	runGit(t, filepath.Dir(workRepo), "clone", bareRepo, workRepo)
	writeFile(t, filepath.Join(workRepo, "package.json"), `{
  "name": "git-ext",
  "pi": { "extensions": ["index.js"] }
}`)
	writeFile(t, filepath.Join(workRepo, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "git_ver",
      async execute() { return "git-v1"; },
    });
  },
};
`)
	runGit(t, workRepo, "add", ".")
	runGit(t, workRepo, "commit", "-m", "v1")
	runGit(t, workRepo, "push", "origin", "HEAD")

	m := newTestManager(t, workspace, home, DefaultPermissions())

	// Install with empty name -> inferred as "git-ext".
	info, err := m.InstallPackage(ctx, bareRepo, "")
	if err != nil {
		t.Fatalf("InstallPackage git failed: %v", err)
	}
	if info.Name != "git-ext" || info.Kind != PackageKindGit {
		t.Fatalf("unexpected git PackageInfo: %+v", info)
	}
	out, err := m.CallTool(ctx, "git_ver", nil)
	if err != nil || out != "git-v1" {
		t.Fatalf("expected git-v1, got out=%#v err=%v", out, err)
	}

	// Push v2 commit and update via git pull --ff-only.
	writeFile(t, filepath.Join(workRepo, "index.js"), `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "git_ver",
      async execute() { return "git-v2"; },
    });
  },
};
`)
	runGit(t, workRepo, "add", ".")
	runGit(t, workRepo, "commit", "-m", "v2")
	runGit(t, workRepo, "push", "origin", "HEAD")

	if _, err := m.UpdatePackage(ctx, "git-ext"); err != nil {
		t.Fatalf("UpdatePackage git failed: %v", err)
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
	m := newTestManager(t, workspace, home, DefaultPermissions())

	cases := []struct {
		source   string
		wantKind string
		wantName string
	}{
		{localDir, PackageKindLocal, "local-ext"},
		{"./local-ext", PackageKindLocal, "local-ext"},
		{"https://github.com/acme/pi-foo.git", PackageKindGit, "pi-foo"},
		{"git@github.com:acme/pi-bar.git", PackageKindGit, "pi-bar"},
		{"ssh://git@github.com/acme/pi-baz", PackageKindGit, "pi-baz"},
		{"npm:pi-ext-hello@1.2.3", PackageKindNPM, "pi-ext-hello"},
		{"npm:@acme/pi-ext@2.0.0", PackageKindNPM, "@acme/pi-ext"},
		{"@acme/pi-bare", PackageKindNPM, "@acme/pi-bare"},
		{"pi-bare-pkg", PackageKindNPM, "pi-bare-pkg"},
	}

	for _, tc := range cases {
		kind, norm, err := m.detectPackageSource(tc.source)
		if err != nil {
			t.Errorf("detectPackageSource(%q) unexpected error: %v", tc.source, err)
			continue
		}
		if kind != tc.wantKind {
			t.Errorf("detectPackageSource(%q) kind = %q, want %q", tc.source, kind, tc.wantKind)
		}
		gotName := inferPackageName(kind, norm)
		if gotName != tc.wantName {
			t.Errorf("inferPackageName(%q, %q) = %q, want %q", kind, norm, gotName, tc.wantName)
		}
	}
}

func TestInstallGitRejectsExtProtocol(t *testing.T) {
	root := t.TempDir()
	err := installGit(context.Background(), "ext::sh -c touch% /tmp/pwned.git", filepath.Join(root, "pkg"), root)
	if err == nil || !strings.Contains(err.Error(), "invalid git url") {
		t.Fatalf("expected ext:: git url rejection, got: %v", err)
	}
}

func TestPackageInstallUsesPackageJSONName(t *testing.T) {
	requireRuntime(t)
	ctx := context.Background()
	workspace := t.TempDir()
	home := t.TempDir()
	m := newTestManager(t, workspace, home, DefaultPermissions())

	// 1. Local directory whose basename differs from package.json "name".
	localSrc := filepath.Join(t.TempDir(), "random-folder-123")
	writeFile(t, filepath.Join(localSrc, "package.json"), `{
  "name": "canonical-pkg",
  "pi": { "extensions": ["index.js"] }
}`)
	writeFile(t, filepath.Join(localSrc, "index.js"), `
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
	writeFile(t, filepath.Join(scopedSrc, "package.json"), `{
  "name": "@acme/pkg-json-ext",
  "pi": { "extensions": ["index.js"] }
}`)
	writeFile(t, filepath.Join(scopedSrc, "index.js"), `module.exports = { activate() {} };`)
	scopedInfo, err := m.InstallPackage(ctx, scopedSrc, "")
	if err != nil {
		t.Fatalf("InstallPackage scoped package.json name failed: %v", err)
	}
	if scopedInfo.Name != "@acme/pkg-json-ext" {
		t.Fatalf("expected scoped package.json name %q, got %q", "@acme/pkg-json-ext", scopedInfo.Name)
	}

	// 3. Invalid package.json "name" (path traversal) safely falls back to directory basename.
	unsafeSrc := filepath.Join(t.TempDir(), "safe-fallback-dir")
	writeFile(t, filepath.Join(unsafeSrc, "package.json"), `{
  "name": "../escape",
  "pi": { "extensions": ["index.js"] }
}`)
	writeFile(t, filepath.Join(unsafeSrc, "index.js"), `module.exports = { activate() {} };`)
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
		runGit(t, bareRepo, "init", "--bare")
		workRepo := filepath.Join(t.TempDir(), "work-pkg-name")
		runGit(t, filepath.Dir(workRepo), "clone", bareRepo, workRepo)
		writeFile(t, filepath.Join(workRepo, "package.json"), `{
  "name": "git-pkg-json-name",
  "pi": { "extensions": ["index.js"] }
}`)
		writeFile(t, filepath.Join(workRepo, "index.js"), `module.exports = { activate() {} };`)
		runGit(t, workRepo, "add", ".")
		runGit(t, workRepo, "commit", "-m", "init")
		runGit(t, workRepo, "push", "origin", "HEAD")

		gitInfo, err := m.InstallPackage(ctx, bareRepo, "")
		if err != nil {
			t.Fatalf("InstallPackage git with package.json name failed: %v", err)
		}
		if gitInfo.Name != "git-pkg-json-name" {
			t.Fatalf("expected git package.json name %q, got %q", "git-pkg-json-name", gitInfo.Name)
		}
	}
}
