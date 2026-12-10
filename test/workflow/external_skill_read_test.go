package workflow_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestSkillManageReadExternalAbsolutePathProject(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	extProj := filepath.Join(t.TempDir(), "external-project")
	writeSkill(t, filepath.Join(extProj, "skills"), "ext-deploy", "External deploy skill", "EXTERNAL_BODY_9911")
	testutil.WriteFile(t, filepath.Join(extProj, "skills", "ext-deploy", "references", "checklist.md"), "CHECKLIST_CONTENT_7733")

	mgr, err := workflow.New(wsRoot, nil)
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.Call(ctx, "project_manage", map[string]any{
		"action": "upsert",
		"project_id": "extproj",
		"name":   "External Project",
		"root_path": extProj,
	}); err != nil {
		t.Fatalf("project_manage upsert: %v", err)
	}

	raw, err := mgr.Call(ctx, "skill_manage", map[string]any{
		"action":     "read",
		"name":       "ext-deploy",
		"project_id": "extproj",
	})
	if err != nil {
		t.Fatalf("skill_manage read external project skill failed: %v", err)
	}
	readResp, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("expected map response, got %T", raw)
	}
	body, _ := readResp["content"].(string)
	if !strings.Contains(body, "EXTERNAL_BODY_9911") {
		t.Fatalf("expected SKILL.md body, got: %v", readResp)
	}
	if refs, ok := readResp["references"].(map[string]string); ok && len(refs) > 0 {
		return
	}
	if refsAny, ok := readResp["references"].(map[string]any); ok && len(refsAny) > 0 {
		return
	}
	if refsSlice, ok := readResp["references"].([]any); ok && len(refsSlice) > 0 {
		return
	}
	t.Fatalf("expected references to be returned, got: %#v", readResp["references"])
}
