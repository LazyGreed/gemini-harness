package workflow_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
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

	compactList := call(t, m, "skill_list", map[string]any{"project_id": "p"})
	compactByDir := skillMapByDir(t, compactList)
	for _, tc := range cases {
		row := compactByDir[tc.name]
		if _, hasFM := row["frontmatter"]; hasFM {
			t.Fatalf("default compact skill_list %q must omit frontmatter, got %v", tc.name, row)
		}
	}

	list := call(t, m, "skill_list", map[string]any{"project_id": "p", "full": true})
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
	merged := strField(eff, "merged_content")
	if !strings.Contains(merged, "Project CLAUDE.md") {
		t.Fatalf("expected project CLAUDE.md override in merged_content, got %v", eff)
	}
	if !strings.Contains(merged, "Project AGENTS.md") {
		t.Fatalf("expected project AGENTS.md in merged_content, got %v", eff)
	}
	if !strings.Contains(merged, "Project GEMINI.md") {
		t.Fatalf("expected project GEMINI.md in merged_content, got %v", eff)
	}
	for _, docName := range []string{"AGENTS.md", "GEMINI.md", "CLAUDE.md"} {
		docRow := getRow(eff, docName)
		if strField(docRow, "source") != "project" {
			t.Fatalf("expected %s source=project, got %v", docName, docRow)
		}
		if _, hasContent := docRow["content"]; hasContent {
			t.Fatalf("expected deduplicated %s content omitted when merged_content is populated, got %v", docName, docRow)
		}
	}

	nestedRaw, ok := boot["nested_guidance"].([]any)
	if !ok || len(nestedRaw) != 2 {
		t.Fatalf("expected 2 nested_guidance docs (src/nested AGENTS.md & CLAUDE.md), got %v", boot["nested_guidance"])
	}
	firstNested := nestedRaw[0].(map[string]any)
	secondNested := nestedRaw[1].(map[string]any)
	if strField(firstNested, "dir") != "src/nested" || strField(firstNested, "name") != "AGENTS.md" || strField(firstNested, "scope") != "project" {
		t.Fatalf("unexpected first nested guidance metadata: %v", firstNested)
	}
	if _, hasContent := firstNested["content"]; hasContent {
		t.Fatalf("default workspace_bootstrap must omit nested_guidance content, got %v", firstNested)
	}
	if sz, _ := firstNested["size_bytes"].(float64); sz <= 0 {
		t.Fatalf("expected positive size_bytes on first nested guidance, got %v", firstNested)
	}
	if strField(secondNested, "dir") != "src/nested" || strField(secondNested, "name") != "CLAUDE.md" || strField(secondNested, "scope") != "project" {
		t.Fatalf("unexpected second nested guidance metadata: %v", secondNested)
	}
	if _, hasContent := secondNested["content"]; hasContent {
		t.Fatalf("default workspace_bootstrap must omit nested_guidance content, got %v", secondNested)
	}
	if sz, _ := secondNested["size_bytes"].(float64); sz <= 0 {
		t.Fatalf("expected positive size_bytes on second nested guidance, got %v", secondNested)
	}

	// Full workspace_bootstrap(full=true) includes full nested_guidance content.
	bootFull := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance", "full": true})
	nestedFull, ok := bootFull["nested_guidance"].([]any)
	if !ok || len(nestedFull) != 2 {
		t.Fatalf("expected 2 full nested_guidance docs, got %v", bootFull["nested_guidance"])
	}
	if !strings.Contains(strField(nestedFull[0].(map[string]any), "content"), "NESTED-SCOPE-RULE") {
		t.Fatalf("expected NESTED-SCOPE-RULE in full nested_guidance[0], got %v", nestedFull[0])
	}
	if !strings.Contains(strField(nestedFull[1].(map[string]any), "content"), "NESTED-CLAUDE-RULE") {
		t.Fatalf("expected NESTED-CLAUDE-RULE in full nested_guidance[1], got %v", nestedFull[1])
	}

	// 2. Project B: CLAUDE.md-only fallback and zero nested leakage from guidance project.
	bootB := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "project_b"})
	effB := getRow(bootB, "effective_context")
	if got := strField(effB, "merged_content"); !strings.Contains(got, "Project B CLAUDE-ONLY") {
		t.Fatalf("expected project_b CLAUDE.md fallback in merged_content, got %v", effB)
	}
	if strField(getRow(effB, "CLAUDE.md"), "source") != "project" || strField(getRow(effB, "CLAUDE.md"), "content") != "" {
		t.Fatalf("expected deduplicated CLAUDE.md metadata for project_b, got %v", effB)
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
	// Root docs already included in effective_context.merged_content have Content cleared while keeping metadata.
	for i := 0; i < 3; i++ {
		rootDoc := pathDocs[i].(map[string]any)
		if strField(rootDoc, "content") != "" {
			t.Fatalf("expected deduplicated root path_guidance[%d] to omit content, got %v", i, rootDoc)
		}
		if sz, _ := rootDoc["size_bytes"].(float64); sz <= 0 {
			t.Fatalf("expected deduplicated root path_guidance[%d] to retain size_bytes, got %v", i, rootDoc)
		}
	}
	// Nested docs (dir != ".") still include full content.
	if !strings.Contains(strField(pathDocs[3].(map[string]any), "content"), "NESTED-SCOPE-RULE") {
		t.Fatalf("expected nested path_guidance[3] to keep full content, got %v", pathDocs[3])
	}

	directDocs, err := m.GuidanceForPath("guidance", "src/nested")
	if err != nil {
		t.Fatalf("GuidanceForPath: %v", err)
	}
	if len(directDocs) != 5 || directDocs[3].Name != "AGENTS.md" || directDocs[4].Name != "CLAUDE.md" {
		t.Fatalf("unexpected GuidanceForPath result: %+v", directDocs)
	}
	if directDocs[0].Content == "" {
		t.Fatalf("direct GuidanceForPath must still return full root content: %+v", directDocs[0])
	}

	// 4. Reject path traversal and protected segments.
	rejected(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance", "path": "../project_b"}, "outside")
	rejected(t, m, "workspace_bootstrap", map[string]any{"project_id": "guidance", "path": ".harness/state"}, "restricted")
}

func TestPiPackageSkillDiscoveryAndCompactSkillList(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	// Pi package skills across all supported package roots.
	wsPkgRoot := filepath.Join(root, ".pi", "packages", "ws-pkg-root")
	testutil.WriteFile(t, filepath.Join(wsPkgRoot, "SKILL.md"), "---\nname: ws-pkg-root\ndescription: Workspace Pi package root skill\n---\n# ws-pkg-root\n")
	testutil.WriteFile(t, filepath.Join(wsPkgRoot, "notes.txt"), "package ref note\n")

	agentPkgSkills := filepath.Join(home, ".pi", "agent", "packages", "agent-pkg", "skills")
	writeSkill(t, agentPkgSkills, "agent-pkg-nested", "Nested agent package skill", "body agent-pkg-nested")

	userPkgSkills := filepath.Join(home, ".pi", "packages", "user-pkg", "skills")
	writeSkill(t, userPkgSkills, "user-pkg-nested", "Nested user package skill", "body user-pkg-nested")

	npmRootPkg := filepath.Join(home, ".pi", "agent", "npm", "node_modules", "npm-root-skill")
	testutil.WriteFile(t, filepath.Join(npmRootPkg, "SKILL.md"), "---\nname: npm-root-skill\ndescription: NPM root skill without pi.extensions\n---\n# npm-root-skill\n")

	npmScopedSkills := filepath.Join(home, ".pi", "agent", "npm", "node_modules", "@acme", "toolkit", "skills")
	longDesc := "First paragraph with detailed instructions for invoking the skill cleanly across multi-step repositories and CI pipelines.\n\nSecond paragraph with extensive operational guidance, troubleshooting tips, edge-case handling, and verification checklists that should be truncated in compact skill_list mode."
	testutil.WriteFile(t, filepath.Join(npmScopedSkills, "verbose-pkg-skill", "SKILL.md"),
		"---\nname: verbose-pkg-skill\ndescription: |\n  "+strings.ReplaceAll(longDesc, "\n", "\n  ")+"\n---\n# verbose-pkg-skill\n")

	// Precedence: project > workspace > user > package.
	writeSkill(t, userPkgSkills, "override-by-user", "from package", "pkg body")
	writeSkill(t, filepath.Join(home, ".pi", "agent", "skills"), "override-by-user", "from user", "user body")

	writeSkill(t, userPkgSkills, "override-by-ws", "from package", "pkg body")
	writeSkill(t, filepath.Join(root, "skills"), "override-by-ws", "from workspace", "ws body")

	writeSkill(t, userPkgSkills, "override-by-proj", "from package", "pkg body")
	writeSkill(t, filepath.Join(repo, "skills"), "override-by-proj", "from project", "proj body")

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})

	// Default compact skill_list: discovers all Pi package skills, truncates long descriptions, omits frontmatter.
	compact := call(t, m, "skill_list", map[string]any{"project_id": "p"})
	byDir := skillMapByDir(t, compact)

	wantScopes := map[string][2]string{
		"ws-pkg-root":       {"package", "workspace_pi_packages"},
		"agent-pkg-nested":  {"package", "user_pi_agent_packages"},
		"user-pkg-nested":   {"package", "user_pi_packages"},
		"npm-root-skill":    {"package", "user_pi_npm_packages"},
		"verbose-pkg-skill": {"package", "user_pi_npm_packages"},
		"override-by-user":  {"user", "user_pi_skills"},
		"override-by-ws":    {"workspace", "workspace_skills"},
		"override-by-proj":  {"project", "project_skills"},
	}
	for name, want := range wantScopes {
		row, ok := byDir[name]
		if !ok {
			t.Fatalf("missing skill %q in compact skill_list: %v", name, byDir)
		}
		if gotScope := strField(row, "scope"); gotScope != want[0] {
			t.Fatalf("skill %q: scope=%q, want %q", name, gotScope, want[0])
		}
		if gotSource := strField(row, "source"); gotSource != want[1] {
			t.Fatalf("skill %q: source=%q, want %q", name, gotSource, want[1])
		}
		if _, hasFM := row["frontmatter"]; hasFM {
			t.Fatalf("compact skill_list must omit frontmatter for %q, got %v", name, row)
		}
	}
	if pkgCount, _ := compact["package_count"].(float64); pkgCount != 5 {
		t.Fatalf("expected package_count=5, got %v", compact["package_count"])
	}
	compactDesc := strField(byDir["verbose-pkg-skill"], "description")
	if len([]rune(compactDesc)) > 220 || !strings.HasSuffix(compactDesc, "...") {
		t.Fatalf("expected truncated description (<=220 runes ending in ...), got len=%d %q", len([]rune(compactDesc)), compactDesc)
	}

	// full=true preserves full description and frontmatter.
	fullList := call(t, m, "skill_list", map[string]any{"project_id": "p", "full": true})
	fullByDir := skillMapByDir(t, fullList)
	fullRow := fullByDir["verbose-pkg-skill"]
	if !strings.Contains(strField(fullRow, "description"), "verification checklists") {
		t.Fatalf("expected untruncated description on skill_list(full=true), got %q", strField(fullRow, "description"))
	}
	if fm := getRow(fullRow, "frontmatter"); !strings.Contains(strField(fm, "description"), "verification checklists") {
		t.Fatalf("expected populated frontmatter on skill_list(full=true), got %v", fullRow["frontmatter"])
	}

	// skill_manage(read & read_file) works for Pi package skills and returns full description.
	readDetail := call(t, m, "skill_manage", map[string]any{"action": "read", "project_id": "p", "name": "verbose-pkg-skill"})
	if strField(readDetail, "scope") != "package" || !strings.Contains(strField(readDetail, "description"), "verification checklists") {
		t.Fatalf("unexpected skill_manage(read) for verbose-pkg-skill: %v", readDetail)
	}
	readRef := call(t, m, "skill_manage", map[string]any{"action": "read_file", "project_id": "p", "name": "ws-pkg-root", "path": "notes.txt"})
	if !strings.Contains(strField(readRef, "content"), "package ref note") {
		t.Fatalf("expected package reference file content, got %v", readRef)
	}
}

func TestWorkspaceBootstrapAutoResolveProjectAndGuidanceStatErr(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	testutil.WriteFile(t, filepath.Join(repo, "AGENTS.md"), "# AutoProject AGENTS\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "AGENTS.md"), "# Nested Rule\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "helper.go"), "package nested\n")
	writeSkill(t, filepath.Join(repo, "skills"), "proj-auto-skill", "auto-resolved project skill", "BODY_AUTO")

	// Nested sub-project to verify longest-prefix match wins over parent project.
	subRepo := filepath.Join(repo, "subproj")
	testutil.WriteFile(t, filepath.Join(subRepo, "AGENTS.md"), "# SubProject AGENTS\n")
	testutil.WriteFile(t, filepath.Join(subRepo, "main.go"), "package main\n")

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "auto-proj", "name": "Auto Project", "root_path": "p"})
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "sub-proj", "name": "Sub Project", "root_path": "p/subproj"})

	// 1. workspace_bootstrap(path=...) without project_id auto-resolves project, effective_context, and skills.
	boot := call(t, m, "workspace_bootstrap", map[string]any{"path": "p/src/nested/helper.go"})
	if strField(boot, "project_id") != "auto-proj" || strField(boot, "project_dir") != "p" {
		t.Fatalf("expected auto-resolved project_id=auto-proj project_dir=p, got %v / %v", boot["project_id"], boot["project_dir"])
	}
	if !strings.Contains(strField(getRow(boot, "effective_context"), "merged_content"), "AutoProject AGENTS") {
		t.Fatalf("expected AutoProject AGENTS in effective_context, got %v", boot["effective_context"])
	}
	byDir := skillMapByDir(t, boot)
	if _, ok := byDir["proj-auto-skill"]; !ok {
		t.Fatalf("expected project-local skill proj-auto-skill in auto-resolved bootstrap, got %v", byDir)
	}

	// 2. Longest-prefix match picks sub-proj over auto-proj.
	subBoot := call(t, m, "workspace_bootstrap", map[string]any{"path": "p/subproj/main.go"})
	if strField(subBoot, "project_id") != "sub-proj" || strField(subBoot, "project_dir") != "p/subproj" {
		t.Fatalf("expected longest-prefix match sub-proj, got %v / %v", subBoot["project_id"], subBoot["project_dir"])
	}

	// 3. Project name / case-insensitive name / normalized root_path resolution.
	for _, ref := range []string{"Auto Project", "auto project", "./p/"} {
		b := call(t, m, "workspace_bootstrap", map[string]any{"project_id": ref})
		if strField(b, "project_id") != "auto-proj" {
			t.Fatalf("expected bootstrap(%q) to resolve to auto-proj, got %v", ref, b["project_id"])
		}
		gotProj := call(t, m, "project_manage", map[string]any{"action": "get", "project_id": ref})
		if strField(getRow(gotProj, "project"), "project_id") != "auto-proj" {
			t.Fatalf("expected project_manage(get, %q) to resolve to auto-proj, got %v", ref, gotProj)
		}
	}

	// 4. guidanceForPath with non-existent future file succeeds (no shadowed %!w(<nil>) error),
	//    while non-ENOENT stat error (file-as-directory ENOTDIR) returns a real wrapped error.
	futureDocs, err := m.GuidanceForPath("auto-proj", "src/nested/not_created_yet.go")
	if err != nil {
		t.Fatalf("expected missing target file to resolve ancestor guidance, got err: %v", err)
	}
	if len(futureDocs) != 2 {
		t.Fatalf("expected 2 ancestor guidance docs for missing file, got %d: %+v", len(futureDocs), futureDocs)
	}
	_, statErr := m.GuidanceForPath("auto-proj", "src/nested/helper.go/impossible")
	if statErr == nil {
		t.Fatal("expected non-ENOENT stat error for path through regular file")
	}
	if strings.Contains(statErr.Error(), "%!w(<nil>)") {
		t.Fatalf("guidanceForPath returned shadowed nil error: %v", statErr)
	}
}

func TestSkillManageListQueryScopeAndCompact(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	longDesc := "Comprehensive verification and deployment playbook covering end-to-end automated testing, rollback safety, and production canary gates."
	writeSkill(t, filepath.Join(repo, "skills"), "deploy-guard", longDesc, "PROJ_BODY")
	writeSkill(t, filepath.Join(root, "skills"), "ws-helper", "Workspace linting helper", "WS_BODY")
	writeSkill(t, filepath.Join(home, ".agents", "skills"), "user-notes", "Personal deployment notes", "USER_BODY")

	m := start(t, root, nil)
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})

	// Query matches case-insensitively against name and description.
	qRes := call(t, m, "skill_manage", map[string]any{"action": "list", "project_id": "p", "query": "DEPLOYMENT"})
	qMap := skillMapByDir(t, qRes)
	if len(qMap) != 2 || qMap["deploy-guard"] == nil || qMap["user-notes"] == nil {
		t.Fatalf("expected query=DEPLOYMENT to match deploy-guard and user-notes, got %v", qMap)
	}

	// Scope filter restricts to requested scope.
	sRes := call(t, m, "skill_manage", map[string]any{"action": "list", "project_id": "p", "scope": "workspace"})
	sMap := skillMapByDir(t, sRes)
	if len(sMap) != 1 || sMap["ws-helper"] == nil {
		t.Fatalf("expected scope=workspace to return only ws-helper, got %v", sMap)
	}
	rejected(t, m, "skill_manage", map[string]any{"action": "list", "project_id": "p", "scope": "invalid"}, "unsupported skill scope")

	// Compact mode truncates description to <=80 runes and omits full host path.
	cRes := call(t, m, "skill_manage", map[string]any{"action": "list", "project_id": "p", "compact": true})
	cMap := skillMapByDir(t, cRes)
	guard := cMap["deploy-guard"]
	if guard == nil {
		t.Fatalf("missing deploy-guard in compact list: %v", cMap)
	}
	if desc := strField(guard, "description"); len([]rune(desc)) > 80 || !strings.HasSuffix(desc, "...") {
		t.Fatalf("expected compact description <=80 runes ending in ..., got len=%d %q", len([]rune(desc)), desc)
	}
	if p := strField(guard, "path"); p != "" {
		t.Fatalf("expected compact skill_list to omit path, got %q", p)
	}
}

func TestGuidanceOptInContractPinningAndDefaultUnchanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, _, _ := fixture(t)

	testutil.WriteFile(t, filepath.Join(root, "AGENTS.md"), "# Root AGENTS v1\n")
	testutil.WriteFile(t, filepath.Join(root, "GEMINI.md"), "# Root GEMINI v1\n")
	testutil.WriteFile(t, filepath.Join(root, "src", "nested", "AGENTS.md"), "# Nested AGENTS v1\n")

	store := openTestQuarantineStore(t, root, quarantine.PolicyAutoBaseline)
	m := startWithOptions(t, root, nil, workflow.WithHomeDir(home), workflow.WithQuarantineStore(store))

	// Default workspace_bootstrap must remain unchanged and must not create KindGuidance pins.
	boot := call(t, m, "workspace_bootstrap", map[string]any{})
	if !strings.Contains(strField(getRow(boot, "effective_context"), "merged_content"), "Root AGENTS v1") {
		t.Fatalf("expected Root AGENTS v1 in effective_context, got %v", boot["effective_context"])
	}
	if pins := store.List(quarantine.KindGuidance, false); len(pins) != 0 {
		t.Fatalf("expected default bootstrap not to pin guidance, got %+v", pins)
	}

	// Opt-in EvaluateWorkspaceGuidance pins existing root guidance files in order.
	pins, err := workflow.EvaluateWorkspaceGuidance(store, root)
	if err != nil {
		t.Fatalf("EvaluateWorkspaceGuidance: %v", err)
	}
	if len(pins) != 2 || pins[0].Key != "AGENTS.md" || pins[1].Key != "GEMINI.md" {
		t.Fatalf("expected AGENTS.md and GEMINI.md pins, got %+v", pins)
	}
	if pins[0].Kind != quarantine.KindGuidance || pins[0].State != quarantine.StateApproved || pins[1].State != quarantine.StateApproved {
		t.Fatalf("unexpected guidance pin states: %+v", pins)
	}

	// Mutating AGENTS.md leaves default bootstrap working, while opt-in evaluation detects StateChanged.
	testutil.WriteFile(t, filepath.Join(root, "AGENTS.md"), "# Root AGENTS mutated\n")
	boot2 := call(t, m, "workspace_bootstrap", map[string]any{})
	if !strings.Contains(strField(getRow(boot2, "effective_context"), "merged_content"), "Root AGENTS mutated") {
		t.Fatalf("expected default bootstrap to remain unchanged on mutated guidance, got %v", boot2["effective_context"])
	}
	pins2, err := workflow.EvaluateWorkspaceGuidance(store, root)
	if err != nil {
		t.Fatalf("EvaluateWorkspaceGuidance after mutation: %v", err)
	}
	if pins2[0].State != quarantine.StateChanged || pins2[1].State != quarantine.StateApproved {
		t.Fatalf("expected AGENTS.md changed and GEMINI.md approved, got %+v", pins2)
	}

	// Nested guidance opt-in evaluation under PolicyPending.
	pendingStore, err := quarantine.OpenStore(filepath.Join(t.TempDir(), "pending.json"), quarantine.PolicyPending)
	if err != nil {
		t.Fatalf("OpenStore pending: %v", err)
	}
	nestedPin, err := workflow.EvaluateGuidanceContract(pendingStore, root, "src/nested/AGENTS.md", "", "")
	if err != nil {
		t.Fatalf("EvaluateGuidanceContract nested: %v", err)
	}
	if nestedPin.Kind != quarantine.KindGuidance || nestedPin.Key != "src/nested/AGENTS.md" || nestedPin.State != quarantine.StatePending {
		t.Fatalf("unexpected nested guidance pin: %+v", nestedPin)
	}
	if _, err := pendingStore.Approve(quarantine.KindGuidance, "src/nested/AGENTS.md"); err != nil {
		t.Fatalf("Approve nested guidance: %v", err)
	}
	approvedNested, err := workflow.EvaluateGuidanceContract(pendingStore, root, "src/nested/AGENTS.md", "", "")
	if err != nil || approvedNested.State != quarantine.StateApproved {
		t.Fatalf("expected approved nested guidance, got pin=%+v err=%v", approvedNested, err)
	}

	// Invalid guidance filename, traversal, protected segment, and symlinks must be rejected.
	testutil.WriteFile(t, filepath.Join(root, "NOTES.md"), "not guidance\n")
	if _, err := workflow.BuildGuidanceSnapshot(root, "NOTES.md", "", ""); err == nil {
		t.Fatal("expected unsupported guidance filename error")
	}
	if _, err := workflow.BuildGuidanceSnapshot(root, "../AGENTS.md", "", ""); err == nil {
		t.Fatal("expected non-local guidance path error")
	}
	if _, err := workflow.BuildGuidanceSnapshot(root, ".harness/AGENTS.md", "", ""); err == nil {
		t.Fatal("expected protected segment error")
	}
	outside := filepath.Join(t.TempDir(), "AGENTS.md")
	testutil.WriteFile(t, outside, "outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.BuildGuidanceSnapshot(root, "CLAUDE.md", "", ""); err == nil {
		t.Fatal("expected symlink rejection for CLAUDE.md")
	}
}

func TestCarrierProvenanceFramingOnSkillsAndNestedGuidance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, repo, _ := fixture(t)

	testutil.WriteFile(t, filepath.Join(repo, "AGENTS.md"), "# Project Root Guidance\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "AGENTS.md"), "# Nested Guidance\n")
	testutil.WriteFile(t, filepath.Join(repo, "src", "nested", "app.go"), "package nested\n")

	writeSkill(t, filepath.Join(repo, "skills"), "proj-skill", "project skill", "PROJ_BODY")
	writeSkill(t, filepath.Join(root, "skills"), "ws-skill", "workspace skill", "WS_BODY")
	writeSkill(t, filepath.Join(home, ".agents", "skills"), "user-skill", "user skill", "USER_BODY")
	pkgSkillDir := filepath.Join(home, ".pi", "packages", "third-party-pkg", "skills")
	writeSkill(t, pkgSkillDir, "pkg-skill", "package skill", "PKG_BODY")

	m := startWithOptions(t, root, nil, workflow.WithHomeDir(home))
	call(t, m, "project_manage", map[string]any{"action": "upsert", "project_id": "p", "name": "Project", "root_path": "p"})

	// User and package skills carry untrusted_source=true.
	for _, name := range []string{"user-skill", "pkg-skill"} {
		detail := call(t, m, "skill_manage", map[string]any{"action": "read", "project_id": "p", "name": name})
		if strField(detail, "carrier") != "skill" {
			t.Fatalf("%s: expected carrier=skill, got %#v", name, detail)
		}
		if detail["untrusted_source"] != true {
			t.Fatalf("%s: expected untrusted_source=true, got %#v", name, detail)
		}
	}

	// Workspace and project skills keep carrier=skill and omit untrusted_source.
	for _, name := range []string{"ws-skill", "proj-skill"} {
		detail := call(t, m, "skill_manage", map[string]any{"action": "read", "project_id": "p", "name": name})
		if strField(detail, "carrier") != "skill" {
			t.Fatalf("%s: expected carrier=skill, got %#v", name, detail)
		}
		if _, hasUntrusted := detail["untrusted_source"]; hasUntrusted {
			t.Fatalf("%s: expected untrusted_source omitted for repo-local skill, got %#v", name, detail)
		}
	}

	// Nested guidance carries carrier=guidance and untrusted_source=true; root guidance omits untrusted_source.
	boot := call(t, m, "workspace_bootstrap", map[string]any{"project_id": "p", "path": "src/nested/app.go"})
	nested := boot["nested_guidance"].([]any)
	if len(nested) != 1 {
		t.Fatalf("expected 1 nested_guidance doc, got %#v", nested)
	}
	nRow := nested[0].(map[string]any)
	if strField(nRow, "carrier") != "guidance" || nRow["untrusted_source"] != true {
		t.Fatalf("expected nested_guidance carrier=guidance untrusted_source=true, got %#v", nRow)
	}

	pathDocs := boot["path_guidance"].([]any)
	if len(pathDocs) != 2 {
		t.Fatalf("expected 2 path_guidance docs, got %#v", pathDocs)
	}
	rootDoc := pathDocs[0].(map[string]any)
	nestedPathDoc := pathDocs[1].(map[string]any)
	if strField(rootDoc, "carrier") != "guidance" {
		t.Fatalf("expected root path_guidance carrier=guidance, got %#v", rootDoc)
	}
	if _, hasUntrusted := rootDoc["untrusted_source"]; hasUntrusted {
		t.Fatalf("expected root path_guidance to omit untrusted_source, got %#v", rootDoc)
	}
	if strField(nestedPathDoc, "carrier") != "guidance" || nestedPathDoc["untrusted_source"] != true {
		t.Fatalf("expected nested path_guidance carrier=guidance untrusted_source=true, got %#v", nestedPathDoc)
	}

	directDocs, err := m.GuidanceForPath("p", "src/nested/app.go")
	if err != nil {
		t.Fatalf("GuidanceForPath: %v", err)
	}
	if len(directDocs) != 2 || directDocs[0].Carrier != "guidance" || directDocs[0].UntrustedSource || directDocs[1].Carrier != "guidance" || !directDocs[1].UntrustedSource {
		t.Fatalf("unexpected GuidanceForPath provenance fields: %+v", directDocs)
	}
}
