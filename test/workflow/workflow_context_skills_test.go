package workflow_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func callWorkflow(t *testing.T, m *workflow.Manager, tool string, args map[string]any) map[string]any {
	t.Helper()
	res, err := m.Call(context.Background(), tool, args)
	if err != nil {
		t.Fatalf("%s(%v) failed: %v", tool, args, err)
	}
	row, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("%s returned non-object %T: %#v", tool, res, res)
	}
	return row
}

func stringSliceField(t *testing.T, row map[string]any, key string) []string {
	t.Helper()
	raw, ok := row[key]
	if !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("field %q is %T, expected []any", key, raw)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("field %q element is %T, expected string", key, item)
		}
		out = append(out, s)
	}
	return out
}

func hasWarningCode(warnings []string, code string) bool {
	for _, w := range warnings {
		if strings.Contains(w, code) {
			return true
		}
	}
	return false
}

func TestSkillManageFrontmatterValidationWarnings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()

	// 1. malformed-skill: missing leading --- YAML frontmatter block.
	writeTestFile(t, filepath.Join(ws, "skills", "malformed-skill", "SKILL.md"),
		"# Malformed Skill\nNo YAML frontmatter block at all.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "malformed-skill", "references", "note.md"),
		"Reference details.\n")

	// 2. missing-fields-skill: frontmatter present, missing description.
	writeTestFile(t, filepath.Join(ws, "skills", "missing-fields-skill", "SKILL.md"),
		"---\nname: missing-fields-skill\n---\nBody without description.\n")

	// 3. malformed-line-skill: frontmatter with a non key:value line.
	writeTestFile(t, filepath.Join(ws, "skills", "malformed-line-skill", "SKILL.md"),
		"---\nname: malformed-line-skill\ndescription: has bad line\nnot a key value line\n---\nBody.\n")

	// 4. unclosed-skill: opening --- without closing ---.
	writeTestFile(t, filepath.Join(ws, "skills", "unclosed-skill", "SKILL.md"),
		"---\nname: unclosed-skill\ndescription: never closed\n")

	// 5. valid-skill: well-formed frontmatter with name and description.
	writeTestFile(t, filepath.Join(ws, "skills", "valid-skill", "SKILL.md"),
		"---\nname: valid-skill\ndescription: properly structured skill\n---\nValid body.\n")

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	// Acceptance: skill_manage(action="read") on malformed-skill surfaces missing_frontmatter in warnings.
	readMalformed := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read",
		"name":   "malformed-skill",
	})
	readWarnings := stringSliceField(t, readMalformed, "warnings")
	if len(readWarnings) == 0 || !hasWarningCode(readWarnings, "missing_frontmatter") {
		t.Fatalf("expected non-empty warnings containing missing_frontmatter on read, got %v", readWarnings)
	}

	// skill_manage(action="read_file") on malformed-skill also surfaces missing_frontmatter.
	readRef := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read_file",
		"name":   "malformed-skill",
		"path":   "references/note.md",
	})
	refWarnings := stringSliceField(t, readRef, "warnings")
	if !hasWarningCode(refWarnings, "missing_frontmatter") {
		t.Fatalf("expected missing_frontmatter on read_file, got %v", refWarnings)
	}

	// Acceptance: skill_manage(action="list") surfaces missing_frontmatter, missing_frontmatter_description,
	// malformed_frontmatter, and unclosed_frontmatter in warnings.
	listed := callWorkflow(t, m, "skill_manage", map[string]any{"action": "list"})
	listWarnings := stringSliceField(t, listed, "warnings")
	for _, code := range []string{
		"missing_frontmatter",
		"missing_frontmatter_description",
		"malformed_frontmatter",
		"unclosed_frontmatter",
	} {
		if !hasWarningCode(listWarnings, code) {
			t.Fatalf("expected skill_manage(list) warnings to contain %q, got %v", code, listWarnings)
		}
	}

	// Missing required field warning on read.
	readMissingDesc := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read",
		"name":   "missing-fields-skill",
	})
	missingDescWarnings := stringSliceField(t, readMissingDesc, "warnings")
	if !hasWarningCode(missingDescWarnings, "missing_frontmatter_description") {
		t.Fatalf("expected missing_frontmatter_description warning, got %v", missingDescWarnings)
	}

	// Malformed frontmatter line warning on read.
	readBadLine := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read",
		"name":   "malformed-line-skill",
	})
	badLineWarnings := stringSliceField(t, readBadLine, "warnings")
	if !hasWarningCode(badLineWarnings, "malformed_frontmatter") {
		t.Fatalf("expected malformed_frontmatter warning, got %v", badLineWarnings)
	}

	// Valid skill emits no warnings.
	readValid := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read",
		"name":   "valid-skill",
	})
	if validWarnings := stringSliceField(t, readValid, "warnings"); len(validWarnings) != 0 {
		t.Fatalf("expected no warnings for valid-skill, got %v", validWarnings)
	}
}

func TestWorkspaceBootstrapEffectiveContextPrecedenceOrder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	wantOrder := []string{"AGENTS.md", "GEMINI.md", "CLAUDE.md"}

	// Workspace-level guidance files.
	writeTestFile(t, filepath.Join(ws, "AGENTS.md"), "ROOT_AGENTS_RULE\n")
	writeTestFile(t, filepath.Join(ws, "GEMINI.md"), "ROOT_GEMINI_RULE\n")
	writeTestFile(t, filepath.Join(ws, "CLAUDE.md"), "ROOT_CLAUDE_RULE\n")

	// Project p overrides AGENTS.md and CLAUDE.md, inherits root GEMINI.md.
	projDir := filepath.Join(ws, "proj")
	writeTestFile(t, filepath.Join(projDir, "AGENTS.md"), "PROJECT_AGENTS_RULE\n")
	writeTestFile(t, filepath.Join(projDir, "CLAUDE.md"), "PROJECT_CLAUDE_RULE\n")

	// Empty project with no guidance files of its own.
	emptyWS := t.TempDir()

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	callWorkflow(t, m, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "proj",
		"name":       "Proj",
		"root_path":  "proj",
	})

	boot := callWorkflow(t, m, "workspace_bootstrap", map[string]any{"project_id": "proj"})
	eff, ok := boot["effective_context"].(map[string]any)
	if !ok {
		t.Fatalf("expected effective_context map, got %T: %#v", boot["effective_context"], boot["effective_context"])
	}

	gotOrder := stringSliceField(t, eff, "precedence_order")
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("precedence_order = %v, want %v", gotOrder, wantOrder)
	}

	merged, _ := eff["merged_content"].(string)
	idxAgents := strings.Index(merged, "PROJECT_AGENTS_RULE")
	idxGemini := strings.Index(merged, "ROOT_GEMINI_RULE")
	idxClaude := strings.Index(merged, "PROJECT_CLAUDE_RULE")
	if idxAgents < 0 || idxGemini < 0 || idxClaude < 0 {
		t.Fatalf("merged_content missing expected rules: %q", merged)
	}
	if !(idxAgents < idxGemini && idxGemini < idxClaude) {
		t.Fatalf("merged_content did not follow AGENTS.md > GEMINI.md > CLAUDE.md order (indices %d, %d, %d): %q",
			idxAgents, idxGemini, idxClaude, merged)
	}
	if strings.Contains(merged, "ROOT_AGENTS_RULE") || strings.Contains(merged, "ROOT_CLAUDE_RULE") {
		t.Fatalf("project overrides should supersede root files in merged_content: %q", merged)
	}

	// Verify deterministic precedence_order even when no guidance files exist.
	mEmpty, err := workflow.New(emptyWS, nil)
	if err != nil {
		t.Fatalf("New empty manager: %v", err)
	}
	t.Cleanup(func() { _ = mEmpty.Close() })

	emptyBoot := callWorkflow(t, mEmpty, "workspace_bootstrap", map[string]any{})
	emptyEff, ok := emptyBoot["effective_context"].(map[string]any)
	if !ok {
		t.Fatalf("expected effective_context map on empty workspace, got %#v", emptyBoot["effective_context"])
	}
	if got := stringSliceField(t, emptyEff, "precedence_order"); !slices.Equal(got, wantOrder) {
		t.Fatalf("empty workspace precedence_order = %v, want %v", got, wantOrder)
	}

	// Verify EffectiveContext JSON round-trip preserves PrecedenceOrder, Documents, and MergedContent.
	ec := workflow.EffectiveContext{
		PrecedenceOrder: wantOrder,
		Documents: map[string]workflow.ContextDocument{
			"AGENTS.md": {Source: "project", Content: "A"},
			"CLAUDE.md": {Source: "root", Content: "C"},
		},
		MergedContent: "<!-- AGENTS.md (project) -->\nA\n\n<!-- CLAUDE.md (root) -->\nC",
	}
	raw, err := json.Marshal(ec)
	if err != nil {
		t.Fatalf("marshal EffectiveContext: %v", err)
	}
	var decoded workflow.EffectiveContext
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal EffectiveContext: %v", err)
	}
	if !slices.Equal(decoded.PrecedenceOrder, wantOrder) {
		t.Fatalf("decoded PrecedenceOrder = %v, want %v", decoded.PrecedenceOrder, wantOrder)
	}
	if decoded.Documents["AGENTS.md"].Content != "A" || decoded.Documents["CLAUDE.md"].Content != "C" {
		t.Fatalf("decoded Documents mismatch: %+v", decoded.Documents)
	}
	if decoded.MergedContent != ec.MergedContent {
		t.Fatalf("decoded MergedContent = %q, want %q", decoded.MergedContent, ec.MergedContent)
	}
}

func TestSkillManageStrictYAMLFrontmatterValidation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()

	// Malformed YAML frontmatter cases that must be rejected and surfaced in invalid_skills + warnings.
	writeTestFile(t, filepath.Join(ws, "skills", "unclosed-bracket-skill", "SKILL.md"),
		"---\nname: [unclosed-yaml-bracket\ndescription: malformed bracket\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "unclosed-quote-skill", "SKILL.md"),
		"---\nname: \"unclosed-quote\ndescription: malformed quote\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "unclosed-single-quote-skill", "SKILL.md"),
		"---\nname: unclosed-single-quote-skill\ndescription: 'unclosed single\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "unclosed-brace-skill", "SKILL.md"),
		"---\nname: {unclosed: map\ndescription: malformed brace\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "non-scalar-name-skill", "SKILL.md"),
		"---\nname: [a, b]\ndescription: non scalar name\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "bad-tags-flow-skill", "SKILL.md"),
		"---\nname: bad-tags-flow-skill\ndescription: bad extra flow\ntags: [alpha, beta\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "bad-block-header-skill", "SKILL.md"),
		"---\nname: bad-block-header-skill\ndescription: |invalid\n  line\n---\nBody.\n")

	// Valid YAML frontmatter cases that must load cleanly with zero warnings.
	writeTestFile(t, filepath.Join(ws, "skills", "valid-plain-skill", "SKILL.md"),
		"---\nname: valid-plain-skill\ndescription: Run [CPU] jobs cleanly\ntags: [alpha, beta]\nmeta: {owner: \"team\"}\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "valid-quoted-skill", "SKILL.md"),
		"---\nname: \"valid-quoted-skill\" # inline comment\ndescription: 'it''s valid'\n---\nBody.\n")
	writeTestFile(t, filepath.Join(ws, "skills", "valid-block-skill", "SKILL.md"),
		"---\nname: valid-block-skill\ndescription: |-\n  first line\n  second line\n---\nBody.\n")

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	listed := callWorkflow(t, m, "skill_manage", map[string]any{"action": "list"})

	// Verify only the 3 valid skills are in skills list and none have mangled names.
	rawSkills, ok := listed["skills"].([]any)
	if !ok {
		t.Fatalf("expected skills slice, got %T: %#v", listed["skills"], listed["skills"])
	}
	gotValid := map[string]map[string]any{}
	for _, item := range rawSkills {
		row, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("unexpected skill entry %T: %#v", item, item)
		}
		dirName, _ := row["dir_name"].(string)
		gotValid[dirName] = row
	}
	wantValid := []string{"valid-block-skill", "valid-plain-skill", "valid-quoted-skill"}
	if len(gotValid) != len(wantValid) {
		t.Fatalf("expected %d valid skills %v, got %d: %#v", len(wantValid), wantValid, len(gotValid), gotValid)
	}
	for _, name := range wantValid {
		if _, exists := gotValid[name]; !exists {
			t.Fatalf("expected valid skill %q in skills list, got %#v", name, gotValid)
		}
	}
	if got := gotValid["valid-quoted-skill"]["name"]; got != "valid-quoted-skill" {
		t.Fatalf("valid-quoted-skill name = %q, want %q", got, "valid-quoted-skill")
	}
	if got := gotValid["valid-quoted-skill"]["description"]; got != "it's valid" {
		t.Fatalf("valid-quoted-skill description = %q, want %q", got, "it's valid")
	}

	// Verify all 7 malformed YAML skills appear in invalid_skills with path and error.
	rawInvalid, ok := listed["invalid_skills"].([]any)
	if !ok {
		t.Fatalf("expected invalid_skills slice, got %T: %#v", listed["invalid_skills"], listed["invalid_skills"])
	}
	gotInvalid := map[string]map[string]any{}
	for _, item := range rawInvalid {
		row, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("unexpected invalid_skills entry %T: %#v", item, item)
		}
		dirName, _ := row["dir_name"].(string)
		gotInvalid[dirName] = row
	}
	wantInvalid := []string{
		"bad-block-header-skill",
		"bad-tags-flow-skill",
		"non-scalar-name-skill",
		"unclosed-brace-skill",
		"unclosed-bracket-skill",
		"unclosed-quote-skill",
		"unclosed-single-quote-skill",
	}
	if len(gotInvalid) != len(wantInvalid) {
		t.Fatalf("expected %d invalid skills, got %d: %#v", len(wantInvalid), len(gotInvalid), gotInvalid)
	}
	for _, dirName := range wantInvalid {
		entry, exists := gotInvalid[dirName]
		if !exists {
			t.Fatalf("expected %q in invalid_skills, got %#v", dirName, gotInvalid)
		}
		if _, inValid := gotValid[dirName]; inValid {
			t.Fatalf("malformed skill %q must not appear in valid skills", dirName)
		}
		pathStr, _ := entry["path"].(string)
		errStr, _ := entry["error"].(string)
		if !strings.HasSuffix(pathStr, filepath.Join(dirName, "SKILL.md")) {
			t.Fatalf("invalid_skills[%q].path = %q, want suffix %q", dirName, pathStr, filepath.Join(dirName, "SKILL.md"))
		}
		if !strings.Contains(errStr, "malformed_frontmatter") {
			t.Fatalf("invalid_skills[%q].error = %q, want malformed_frontmatter diagnostic", dirName, errStr)
		}
	}

	// Verify warnings also surface the malformed frontmatter diagnostics.
	listWarnings := stringSliceField(t, listed, "warnings")
	if !hasWarningCode(listWarnings, "unclosed-bracket-skill") || !hasWarningCode(listWarnings, "malformed_frontmatter") {
		t.Fatalf("expected warnings to mention unclosed-bracket-skill and malformed_frontmatter, got %v", listWarnings)
	}

	// Verify skill_manage(read) rejects malformed YAML skill instead of returning a mangled name.
	if _, err := m.Call(context.Background(), "skill_manage", map[string]any{
		"action": "read",
		"name":   "unclosed-bracket-skill",
	}); err == nil {
		t.Fatalf("expected skill_manage(read) on unclosed-bracket-skill to fail, got nil error")
	}

	// Verify valid skills read with zero warnings.
	for _, name := range wantValid {
		readValid := callWorkflow(t, m, "skill_manage", map[string]any{
			"action": "read",
			"name":   name,
		})
		if w := stringSliceField(t, readValid, "warnings"); len(w) != 0 {
			t.Fatalf("expected no warnings reading %q, got %v", name, w)
		}
	}
}
