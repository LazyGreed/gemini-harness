package workflow_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func writeSkill(t *testing.T, baseDir, name, desc, body string) {
	t.Helper()
	content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n" + body + "\n"
	testutil.WriteFile(t, filepath.Join(baseDir, name, "SKILL.md"), content)
}

func skillMapByDir(t *testing.T, resp map[string]any) map[string]map[string]any {
	t.Helper()
	raw, ok := resp["skills"].([]any)
	if !ok {
		t.Fatalf("expected skills array, got %T: %v", resp["skills"], resp)
	}
	out := make(map[string]map[string]any, len(raw))
	for _, item := range raw {
		row := item.(map[string]any)
		out[strField(row, "dir_name")] = row
	}
	return out
}

func TestUnifiedSkillDiscoveryAndPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	projSkills := filepath.Join(repo, "skills")
	projPiSkills := filepath.Join(repo, ".pi", "skills")
	wsSkills := filepath.Join(root, "skills")
	wsPiSkills := filepath.Join(root, ".pi", "skills")
	userPiSkills := filepath.Join(home, ".pi", "agent", "skills")
	userAgentsSkills := filepath.Join(home, ".agents", "skills")
	userClaudeSkills := filepath.Join(home, ".claude", "skills")

	// Unique skills across all 7 roots.
	writeSkill(t, projSkills, "only-proj", "project explicit", "BODY_PROJ")
	writeSkill(t, projPiSkills, "pi-local-canary", "project pi skill", "PI_LOCAL_CANARY_5519")
	writeSkill(t, wsSkills, "only-ws", "workspace explicit", "BODY_WS")
	writeSkill(t, wsPiSkills, "only-ws-pi", "workspace pi", "BODY_WS_PI")
	writeSkill(t, userPiSkills, "verification", "user pi skill", "BODY_USER_PI")
	testutil.WriteFile(t, filepath.Join(userPiSkills, "verification", "references", "rubric.md"), "RUBRIC_USER_PI")
	writeSkill(t, userAgentsSkills, "only-agents", "user agents skill", "BODY_USER_AGENTS")
	testutil.WriteFile(t, filepath.Join(userAgentsSkills, "only-agents", "references", "guide.md"), "GUIDE_AGENTS")
	writeSkill(t, userClaudeSkills, "only-claude", "user claude skill", "BODY_USER_CLAUDE")
	testutil.WriteFile(t, filepath.Join(userClaudeSkills, "only-claude", "references", "notes.md"), "NOTES_CLAUDE")

	// Symlinked top-level skill directory in ~/.claude/skills pointing to an external directory.
	extTarget := filepath.Join(home, ".external-skills", "linked-skill")
	writeSkill(t, filepath.Dir(extTarget), "linked-skill", "symlinked user skill", "BODY_LINKED")
	testutil.WriteFile(t, filepath.Join(extTarget, "references", "extra.md"), "EXTRA_LINKED")
	if err := os.Symlink(extTarget, filepath.Join(userClaudeSkills, "linked-skill")); err != nil {
		t.Fatal(err)
	}

	// Overlapping skills to verify deterministic precedence:
	// project/skills > project/.pi/skills > workspace/skills > workspace/.pi/skills >
	// ~/.pi/agent/skills > ~/.agents/skills > ~/.claude/skills.
	for _, dir := range []string{userClaudeSkills, userAgentsSkills, userPiSkills, wsPiSkills, wsSkills, projPiSkills, projSkills} {
		writeSkill(t, dir, "tie-all", filepath.Base(filepath.Dir(dir))+"/"+filepath.Base(dir), "from "+dir)
	}
	for _, dir := range []string{userClaudeSkills, userAgentsSkills, userPiSkills, wsPiSkills, wsSkills, projPiSkills} {
		writeSkill(t, dir, "tie-proj-pi", "tier", "from "+dir)
	}
	for _, dir := range []string{userClaudeSkills, userAgentsSkills, userPiSkills, wsPiSkills, wsSkills} {
		writeSkill(t, dir, "tie-ws", "tier", "from "+dir)
	}
	for _, dir := range []string{userClaudeSkills, userAgentsSkills, userPiSkills, wsPiSkills} {
		writeSkill(t, dir, "tie-ws-pi", "tier", "from "+dir)
	}
	for _, dir := range []string{userClaudeSkills, userAgentsSkills, userPiSkills} {
		writeSkill(t, dir, "tie-user-pi", "tier", "from "+dir)
	}
	for _, dir := range []string{userClaudeSkills, userAgentsSkills} {
		writeSkill(t, dir, "tie-user-agents", "tier", "from "+dir)
	}

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})

	list := call(t, m, "skill_list", map[string]any{"project_id": "p"})
	byDir := skillMapByDir(t, list)

	wantSources := map[string][2]string{
		"only-proj":       {"project", "project_skills"},
		"pi-local-canary": {"project", "project_pi_skills"},
		"only-ws":         {"workspace", "workspace_skills"},
		"only-ws-pi":      {"workspace", "workspace_pi_skills"},
		"verification":    {"user", "user_pi_skills"},
		"only-agents":     {"user", "user_agents_skills"},
		"only-claude":     {"user", "user_claude_skills"},
		"linked-skill":    {"user", "user_claude_skills"},
		"tie-all":         {"project", "project_skills"},
		"tie-proj-pi":     {"project", "project_pi_skills"},
		"tie-ws":          {"workspace", "workspace_skills"},
		"tie-ws-pi":       {"workspace", "workspace_pi_skills"},
		"tie-user-pi":     {"user", "user_pi_skills"},
		"tie-user-agents": {"user", "user_agents_skills"},
	}
	for name, want := range wantSources {
		row, ok := byDir[name]
		if !ok {
			t.Fatalf("missing skill %q in skill_list: %v", name, byDir)
		}
		if gotScope := strField(row, "scope"); gotScope != want[0] {
			t.Fatalf("skill %q: scope=%q, want %q", name, gotScope, want[0])
		}
		if gotSource := strField(row, "source"); gotSource != want[1] {
			t.Fatalf("skill %q: source=%q, want %q", name, gotSource, want[1])
		}
	}
	if list["user_count"].(float64) != 6 {
		t.Fatalf("expected user_count=6, got %v", list["user_count"])
	}
	if byDir["tie-all"]["overrides_workspace"] != true || byDir["tie-proj-pi"]["overrides_workspace"] != true {
		t.Fatalf("expected project skills overriding workspace to set overrides_workspace=true: %v / %v", byDir["tie-all"], byDir["tie-proj-pi"])
	}

	// Verify skill_manage(read) and skill_manage(read_file) across project/.pi, workspace/.pi, and all 3 user roots.
	piLocal := call(t, m, "skill_manage", map[string]any{"action": "read", "project_id": "p", "name": "pi-local-canary"})
	if !strings.Contains(strField(piLocal, "content"), "PI_LOCAL_CANARY_5519") || strField(piLocal, "source") != "project_pi_skills" {
		t.Fatalf("bad project .pi skill read: %v", piLocal)
	}

	userPi := call(t, m, "skill_manage", map[string]any{"action": "read", "project_id": "p", "name": "verification"})
	if !strings.Contains(strField(userPi, "content"), "BODY_USER_PI") || len(userPi["references"].([]any)) != 1 {
		t.Fatalf("bad user pi skill read: %v", userPi)
	}
	userPiRef := call(t, m, "skill_manage", map[string]any{"action": "read_file", "project_id": "p", "name": "verification", "path": "references/rubric.md"})
	if strField(userPiRef, "content") != "RUBRIC_USER_PI" {
		t.Fatalf("bad user pi read_file: %v", userPiRef)
	}

	agentsRef := call(t, m, "skill_manage", map[string]any{"action": "read_file", "name": "only-agents", "path": "references/guide.md"})
	if strField(agentsRef, "content") != "GUIDE_AGENTS" || strField(agentsRef, "source") != "user_agents_skills" {
		t.Fatalf("bad user agents read_file: %v", agentsRef)
	}

	claudeRef := call(t, m, "skill_manage", map[string]any{"action": "read_file", "name": "only-claude", "path": "references/notes.md"})
	if strField(claudeRef, "content") != "NOTES_CLAUDE" || strField(claudeRef, "source") != "user_claude_skills" {
		t.Fatalf("bad user claude read_file: %v", claudeRef)
	}

	linked := call(t, m, "skill_manage", map[string]any{"action": "read", "name": "linked-skill"})
	if !strings.Contains(strField(linked, "content"), "BODY_LINKED") || len(linked["references"].([]any)) != 1 {
		t.Fatalf("bad symlinked user skill read: %v", linked)
	}
	linkedRef := call(t, m, "skill_manage", map[string]any{"action": "read_file", "name": "linked-skill", "path": "references/extra.md"})
	if strField(linkedRef, "content") != "EXTRA_LINKED" {
		t.Fatalf("bad symlinked user skill read_file: %v", linkedRef)
	}

	// Symlinked file inside a user skill directory must still be rejected.
	if err := os.Symlink(filepath.Join(root, ".harness/state/workflow-go-v1/state.json"), filepath.Join(userPiSkills, "verification", "references", "leak.md")); err != nil {
		t.Fatal(err)
	}
	rejected(t, m, "skill_manage", map[string]any{"action": "read_file", "name": "verification", "path": "references/leak.md"}, "symlink")

	// Missing reference in a higher-precedence skill must not fall through to lower-precedence roots.
	testutil.WriteFile(t, filepath.Join(userClaudeSkills, "tie-all", "references", "only-in-claude.md"), "LEAK")
	rejected(t, m, "skill_manage", map[string]any{"action": "read_file", "project_id": "p", "name": "tie-all", "path": "references/only-in-claude.md"}, "skill file not found")

	// Verify WithHomeDir option overrides HOME env var.
	customHome := t.TempDir()
	writeSkill(t, filepath.Join(customHome, ".pi", "agent", "skills"), "custom-home-skill", "from option", "CUSTOM_HOME_BODY")
	root2, _, _ := fixture(t)
	m2 := startWithOptions(t, root2, nil, workflow.WithHomeDir(customHome))
	customRead := call(t, m2, "skill_manage", map[string]any{"action": "read", "name": "custom-home-skill"})
	if !strings.Contains(strField(customRead, "content"), "CUSTOM_HOME_BODY") {
		t.Fatalf("WithHomeDir did not resolve skill: %v", customRead)
	}
}

func TestSkillListFaultTolerance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	projSkills := filepath.Join(repo, "skills")
	wsSkills := filepath.Join(root, "skills")
	userPiSkills := filepath.Join(home, ".pi", "agent", "skills")

	// 2 valid project skills + 1 malformed (unclosed frontmatter) + 1 invalid UTF-8.
	writeSkill(t, projSkills, "valid-alpha", "alpha", "ALPHA")
	writeSkill(t, projSkills, "valid-beta", "beta", "BETA")
	testutil.WriteFile(t, filepath.Join(projSkills, "malformed-skill", "SKILL.md"), "---\nname: [unclosed yaml\ndescription: broken\n# No closing delimiter\n")
	if err := os.MkdirAll(filepath.Join(projSkills, "bad-utf8"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSkills, "bad-utf8", "SKILL.md"), []byte{0xff, 0xfe, 0xfd}, 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid workspace skill with same name as a malformed project skill: valid workspace skill stays visible.
	writeSkill(t, wsSkills, "overlap-skill", "valid workspace fallback", "WS_FALLBACK")
	testutil.WriteFile(t, filepath.Join(projSkills, "overlap-skill", "SKILL.md"), "---\nname: broken\n# unclosed\n")

	// Valid user skill + malformed user sibling.
	writeSkill(t, userPiSkills, "user-ok", "ok", "USER_OK")
	testutil.WriteFile(t, filepath.Join(userPiSkills, "user-broken", "SKILL.md"), "---\nname: broken-user\n")

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})

	list := call(t, m, "skill_list", map[string]any{"project_id": "p"})
	byDir := skillMapByDir(t, list)

	for _, want := range []string{"valid-alpha", "valid-beta", "overlap-skill", "user-ok"} {
		if _, ok := byDir[want]; !ok {
			t.Fatalf("expected valid skill %q despite malformed siblings, got %v", want, byDir)
		}
	}
	if got := strField(byDir["overlap-skill"], "scope"); got != "workspace" {
		t.Fatalf("expected valid workspace fallback for overlap-skill, got scope=%q", got)
	}

	warnings, ok := list["warnings"].([]any)
	if !ok || len(warnings) < 4 {
		t.Fatalf("expected at least 4 warnings, got %v", list["warnings"])
	}
	invalidRaw, ok := list["invalid_skills"].([]any)
	if !ok || len(invalidRaw) != 4 {
		t.Fatalf("expected 4 invalid_skills entries, got %v", list["invalid_skills"])
	}
	seenInvalid := map[string]string{}
	for _, entry := range invalidRaw {
		row := entry.(map[string]any)
		seenInvalid[strField(row, "dir_name")] = strField(row, "error")
	}
	for _, bad := range []string{"malformed-skill", "bad-utf8", "overlap-skill", "user-broken"} {
		if seenInvalid[bad] == "" {
			t.Fatalf("expected invalid_skills entry with error for %q, got %v", bad, seenInvalid)
		}
	}
}

func TestSkillFrontmatterBlockScalars(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	projSkills := filepath.Join(repo, "skills")
	userAgentsSkills := filepath.Join(home, ".agents", "skills")

	cases := []struct {
		dir      string
		name     string
		content  string
		wantName string
		wantDesc string
	}{
		{
			dir:  projSkills,
			name: "folded-clip",
			content: "---\n" +
				"name: folded-clip\n" +
				"description: >\n" +
				"  Write, revise, and validate papers.\n" +
				"  Use for planning and audits.\n" +
				"\n" +
				"  Second paragraph here.\n" +
				"license: MIT\n" +
				"---\n# Body\n",
			wantName: "folded-clip",
			wantDesc: "Write, revise, and validate papers. Use for planning and audits.\nSecond paragraph here.\n",
		},
		{
			dir:  projSkills,
			name: "folded-strip",
			content: "---\n" +
				"name: folded-strip\n" +
				"version: 1.0.0\n" +
				"description: >-\n" +
				"  Provides top-level guidance for CLI,\n" +
				"  focusing on authentication and safety.\n" +
				"\n" +
				"category: workspace_productivity\n" +
				"---\n# Body\n",
			wantName: "folded-strip",
			wantDesc: "Provides top-level guidance for CLI, focusing on authentication and safety.",
		},
		{
			dir:  projSkills,
			name: "folded-keep",
			content: "---\n" +
				"name: folded-keep\n" +
				"description: >+\n" +
				"  Folded line one\n" +
				"  folded line two.\n" +
				"\n" +
				"---\n# Body\n",
			wantName: "folded-keep",
			wantDesc: "Folded line one folded line two.\n\n",
		},
		{
			dir:  userAgentsSkills,
			name: "literal-clip",
			content: "---\n" +
				"name: literal-clip\n" +
				"description: |\n" +
				"  Line one.\n" +
				"  Line two: with colon.\n" +
				"  Line three.\n" +
				"---\n# Body\n",
			wantName: "literal-clip",
			wantDesc: "Line one.\nLine two: with colon.\nLine three.\n",
		},
		{
			dir:  projSkills,
			name: "literal-strip",
			content: "---\n" +
				"name: literal-strip\n" +
				"description: |-\n" +
				"  First literal line.\n" +
				"  Second literal line.\n" +
				"\n" +
				"author: team\n" +
				"---\n# Body\n",
			wantName: "literal-strip",
			wantDesc: "First literal line.\nSecond literal line.",
		},
		{
			dir:  projSkills,
			name: "literal-keep",
			content: "---\n" +
				"name: literal-keep\n" +
				"description: |+\n" +
				"  Keep line one.\n" +
				"  Keep line two.\n" +
				"\n" +
				"\n" +
				"---\n# Body\n",
			wantName: "literal-keep",
			wantDesc: "Keep line one.\nKeep line two.\n\n\n",
		},
		{
			dir:  projSkills,
			name: "quoted-marker",
			content: "---\n" +
				"name: \"quoted-marker\"\n" +
				"description: \">-\"\n" +
				"notes: |\n" +
				"  description: decoy\n" +
				"  name: decoy\n" +
				"---\n# Body\n",
			wantName: "quoted-marker",
			wantDesc: ">-",
		},
		{
			dir:  projSkills,
			name: "indented-folded",
			content: "---\n" +
				"name: indented-folded\n" +
				"description: >-2 # folded with explicit indent and comment\n" +
				"  Line one\n" +
				"    indented item\n" +
				"  Line three\n" +
				"---\n# Body\n",
			wantName: "indented-folded",
			wantDesc: "Line one\n  indented item\nLine three",
		},
	}

	for _, tc := range cases {
		testutil.WriteFile(t, filepath.Join(tc.dir, tc.name, "SKILL.md"), tc.content)
	}

	// Unclosed frontmatter using a block scalar must still isolate into warnings/invalid_skills.
	testutil.WriteFile(t, filepath.Join(projSkills, "unclosed-block", "SKILL.md"),
		"---\nname: unclosed-block\ndescription: >-\n  Missing closing delimiter\n  keeps going\n")

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})

	list := call(t, m, "skill_list", map[string]any{"project_id": "p"})
	byDir := skillMapByDir(t, list)

	for _, tc := range cases {
		row, ok := byDir[tc.name]
		if !ok {
			t.Fatalf("missing skill %q in skill_list: %v", tc.name, byDir)
		}
		if gotName := strField(row, "name"); gotName != tc.wantName {
			t.Fatalf("skill_list %q: name=%q, want %q", tc.name, gotName, tc.wantName)
		}
		if gotDesc := strField(row, "description"); gotDesc != tc.wantDesc {
			t.Fatalf("skill_list %q: description=%q, want %q", tc.name, gotDesc, tc.wantDesc)
		}

		detail := call(t, m, "skill_manage", map[string]any{"action": "read", "project_id": "p", "name": tc.name})
		if gotDesc := strField(detail, "description"); gotDesc != tc.wantDesc {
			t.Fatalf("skill_manage(read) %q: description=%q, want %q", tc.name, gotDesc, tc.wantDesc)
		}
		fm := getRow(detail, "frontmatter")
		if gotFMDesc := strField(fm, "description"); gotFMDesc != tc.wantDesc {
			t.Fatalf("skill_manage(read) %q: frontmatter.description=%q, want %q", tc.name, gotFMDesc, tc.wantDesc)
		}
	}

	invalidRaw, ok := list["invalid_skills"].([]any)
	if !ok || len(invalidRaw) != 1 {
		t.Fatalf("expected 1 invalid_skills entry for unclosed-block, got %v", list["invalid_skills"])
	}
	if got := strField(invalidRaw[0].(map[string]any), "dir_name"); got != "unclosed-block" {
		t.Fatalf("expected invalid skill unclosed-block, got %q", got)
	}
	warnings, ok := list["warnings"].([]any)
	if !ok || len(warnings) != 1 {
		t.Fatalf("expected 1 warning for unclosed-block, got %v", list["warnings"])
	}
}

func TestGuidanceClaudeFallbackAndNestedDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, repo, _ := fixture(t)

	// Workspace-level CLAUDE.md fallback.
	testutil.WriteFile(t, filepath.Join(root, "CLAUDE.md"), "# Workspace CLAUDE.md\n")

	// Project p (guidance_repo style): AGENTS.md + GEMINI.md + CLAUDE.md + src/nested/AGENTS.md + src/nested/CLAUDE.md.
	testutil.WriteFile(t, filepath.Join(repo, "AGENTS.md"), "# Project AGENTS.md\n")
	testutil.WriteFile(t, filepath.Join(repo, "GEMINI.md"), "# Project GEMINI.md\n")
	testutil.WriteFile(t, filepath.Join(repo, "CLAUDE.md"), "# Project CLAUDE.md\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "AGENTS.md"), "# NESTED-SCOPE-RULE\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "CLAUDE.md"), "# NESTED-CLAUDE-RULE\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "helper.py"), "print('hi')\n")

	// Ignored directories that must NOT be scanned for nested guidance.
	testutil.WriteFile(t, filepath.Join(repo, "node_modules", "pkg", "AGENTS.md"), "IGNORED_NODE_MODULES\n")
	testutil.WriteFile(t, filepath.Join(repo, ".hidden", "AGENTS.md"), "IGNORED_HIDDEN\n")
	outside := t.TempDir()
	testutil.WriteFile(t, filepath.Join(outside, "AGENTS.md"), "IGNORED_SYMLINK\n")
	if err := os.Symlink(outside, filepath.Join(repo, "src", "symdir")); err != nil {
		t.Fatal(err)
	}

	// Second project with ONLY CLAUDE.md (Claude Code user fallback) and no nested AGENTS.md.
	projB := filepath.Join(root, "project_b")
	testutil.WriteFile(t, filepath.Join(projB, "CLAUDE.md"), "# Project B CLAUDE-ONLY\n")

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "guidance", "name": "Guidance", "root_path": "p"})
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "project_b", "name": "ProjectB", "root_path": "project_b"})

	// 1. Guidance project bootstrap: AGENTS.md, GEMINI.md, CLAUDE.md + nested src/nested guidance.
	boot := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance"})
	eff := getRow(boot, "effective_context")
	if got := strField(getRow(eff, "CLAUDE.md"), "content"); !strings.Contains(got, "Project CLAUDE.md") {
		t.Fatalf("expected project CLAUDE.md override, got %v", eff)
	}
	if got := strField(getRow(eff, "AGENTS.md"), "content"); !strings.Contains(got, "Project AGENTS.md") {
		t.Fatalf("expected project AGENTS.md, got %v", eff)
	}
	if got := strField(getRow(eff, "GEMINI.md"), "content"); !strings.Contains(got, "Project GEMINI.md") {
		t.Fatalf("expected project GEMINI.md, got %v", eff)
	}

	nestedRaw, ok := boot["nested_guidance"].([]any)
	if !ok || len(nestedRaw) != 2 {
		t.Fatalf("expected 2 nested_guidance docs (src/nested AGENTS.md & CLAUDE.md), got %v", boot["nested_guidance"])
	}
	firstNested := nestedRaw[0].(map[string]any)
	secondNested := nestedRaw[1].(map[string]any)
	if strField(firstNested, "dir") != "src/nested" || strField(firstNested, "name") != "AGENTS.md" || !strings.Contains(strField(firstNested, "content"), "NESTED-SCOPE-RULE") {
		t.Fatalf("unexpected first nested guidance: %v", firstNested)
	}
	if strField(secondNested, "dir") != "src/nested" || strField(secondNested, "name") != "CLAUDE.md" || !strings.Contains(strField(secondNested, "content"), "NESTED-CLAUDE-RULE") {
		t.Fatalf("unexpected second nested guidance: %v", secondNested)
	}

	// 2. Project B: CLAUDE.md-only fallback and zero nested leakage from guidance project.
	bootB := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "project_b"})
	effB := getRow(bootB, "effective_context")
	if got := strField(getRow(effB, "CLAUDE.md"), "content"); !strings.Contains(got, "Project B CLAUDE-ONLY") {
		t.Fatalf("expected project_b CLAUDE.md fallback, got %v", effB)
	}
	if _, exists := effB["AGENTS.md"]; exists {
		t.Fatalf("project_b should not have AGENTS.md: %v", effB)
	}
	if bootB["nested_guidance"] != nil {
		t.Fatalf("expected no nested_guidance leakage into project_b, got %v", bootB["nested_guidance"])
	}

	// 3. Directory-scoped path guidance via workspace_bootstrap(path=...) and Manager.GuidanceForPath.
	scoped := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance", "path": "src/nested/helper.py"})
	pathDocs, ok := scoped["path_guidance"].([]any)
	if !ok || len(pathDocs) != 5 {
		t.Fatalf("expected 5 ancestor guidance docs (3 root + 2 nested), got %v", scoped["path_guidance"])
	}
	// Root docs come first (dir == "."), nested docs come last (dir == "src/nested").
	if strField(pathDocs[0].(map[string]any), "dir") != "." || strField(pathDocs[3].(map[string]any), "dir") != "src/nested" {
		t.Fatalf("unexpected ancestor ordering in path_guidance: %v", pathDocs)
	}

	directDocs, err := m.GuidanceForPath("guidance", "src/nested")
	if err != nil {
		t.Fatalf("GuidanceForPath: %v", err)
	}
	if len(directDocs) != 5 || directDocs[3].Name != "AGENTS.md" || directDocs[4].Name != "CLAUDE.md" {
		t.Fatalf("unexpected GuidanceForPath result: %+v", directDocs)
	}

	// 4. Reject path traversal and protected segments.
	rejected(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance", "path": "../project_b"}, "outside")
	rejected(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance", "path": ".harness/state"}, "restricted")
}
