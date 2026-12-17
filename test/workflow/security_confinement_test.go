package workflow_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestUserDirRejectsAbsSymlinkToProtectedPaths(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	outside := t.TempDir()

	// Create protected directories inside workspace with sentinel guidance files.
	writeTestFile(t, filepath.Join(ws, ".harness", "private", "AGENTS.md"), "SECRET_PRIVATE_SENTINEL\n")
	writeTestFile(t, filepath.Join(ws, ".harness", "AGENTS.md"), "SECRET_HARNESS_SENTINEL\n")
	writeTestFile(t, filepath.Join(ws, ".git", "AGENTS.md"), "SECRET_GIT_SENTINEL\n")
	writeTestFile(t, filepath.Join(ws, ".wt", "work1", "AGENTS.md"), "SECRET_WT_SENTINEL\n")

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	cases := []struct {
		name     string
		target   string
		wantSub  string
		subChild string
	}{
		{name: "private", target: filepath.Join(ws, ".harness", "private"), wantSub: "private harness"},
		{name: "harness", target: filepath.Join(ws, ".harness"), wantSub: "restricted"},
		{name: "git", target: filepath.Join(ws, ".git"), wantSub: "restricted"},
		{name: "wt", target: filepath.Join(ws, ".wt", "work1"), wantSub: "restricted"},
		{name: "private_missing_child", target: filepath.Join(ws, ".harness", "private"), subChild: "missing", wantSub: "private harness"},
		{name: "git_missing_child", target: filepath.Join(ws, ".git"), subChild: "missing", wantSub: "restricted"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(outside, "alias-"+tc.name)
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			rootPath := link
			if tc.subChild != "" {
				rootPath = filepath.Join(link, tc.subChild)
			}
			_, err := m.Call(context.Background(), "project_manage", map[string]any{
				"action":     "upsert",
				"project_id": "proj-" + tc.name,
				"name":       "Proj " + tc.name,
				"root_path":  rootPath,
			})
			if err == nil {
				t.Fatalf("expected project_manage upsert to reject %s, succeeded", rootPath)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
		})
	}

	// External absolute symlink to a benign external directory must also be rejected.
	benignExt := filepath.Join(outside, "benign-real")
	writeTestFile(t, filepath.Join(benignExt, "AGENTS.md"), "BENIGN\n")
	benignLink := filepath.Join(outside, "benign-link")
	if err := os.Symlink(benignExt, benignLink); err != nil {
		t.Fatalf("symlink benign: %v", err)
	}
	if _, err := m.Call(context.Background(), "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "benign-link",
		"name":       "Benign Link",
		"root_path":  benignLink,
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "symlink") {
		t.Fatalf("expected symlink error for external benign symlink, got %v", err)
	}

	// Real non-symlink external absolute project directory must remain allowed.
	if _, err := m.Call(context.Background(), "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "benign-real",
		"name":       "Benign Real",
		"root_path":  benignExt,
	}); err != nil {
		t.Fatalf("expected non-symlink external project to succeed, got %v", err)
	}
}

func TestUserDirRejectsRelativeEscapeAndAllowsWorktreeWhenEnabled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	outside := t.TempDir()

	if err := os.Symlink(outside, filepath.Join(ws, "escape-link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	wtDir := filepath.Join(ws, ".wt", "wt1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	ctx := context.Background()
	// Relative symlink escaping workspace must be rejected by project_manage.
	if _, err := m.Call(ctx, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "escape-proj",
		"name":       "Escape",
		"root_path":  "escape-link",
	}); err == nil {
		t.Fatalf("expected project_manage to reject relative symlink escaping workspace")
	}

	// .wt path must be rejected for normal project roots.
	if _, err := m.Call(ctx, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "wt-proj",
		"name":       "WT",
		"root_path":  filepath.Join(".wt", "wt1"),
	}); err == nil {
		t.Fatalf("expected project_manage to reject .wt path")
	}

	// Worktree-enabled operations (worktree_manage create + status) operate cleanly under .wt.
	repo := filepath.Join(ws, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	initTestRepo(t, repo)
	wtRes, err := m.Call(ctx, "worktree_manage", map[string]any{
		"action":    "create",
		"repo_path": "repo",
		"task_id":   "wt-task",
		"stream_id": "s1",
		"kind":      "stream",
	})
	if err != nil {
		t.Fatalf("expected worktree_manage create under .wt to succeed, got %v", err)
	}
	wt := decodeAs[workflow.WorktreeResult](t, wtRes)
	if !strings.Contains(wt.Worktree, ".wt") {
		t.Fatalf("expected created worktree under .wt, got %q", wt.Worktree)
	}
}

func TestGuidanceAndReadBoundRejectParentAndLeafSymlinks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	outside := t.TempDir()

	writeTestFile(t, filepath.Join(ws, ".harness", "private", "AGENTS.md"), "SECRET_GUIDANCE\n")
	writeTestFile(t, filepath.Join(outside, "secret.md"), "OUTSIDE_SECRET\n")

	// Symlinked directory outside workspace pointing to .harness/private.
	extLink := filepath.Join(outside, "priv-link")
	if err := os.Symlink(filepath.Join(ws, ".harness", "private"), extLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Symlinked leaf AGENTS.md inside a real external project.
	extProj := filepath.Join(outside, "real-proj")
	if err := os.MkdirAll(extProj, 0o755); err != nil {
		t.Fatalf("mkdir extProj: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(extProj, "AGENTS.md")); err != nil {
		t.Fatalf("symlink AGENTS.md: %v", err)
	}

	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	ctx := context.Background()
	// Registering symlinked directory pointing to .harness/private must fail.
	if _, err := m.Call(ctx, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "priv-link",
		"name":       "Priv Link",
		"root_path":  extLink,
	}); err == nil {
		t.Fatalf("expected project_manage to reject symlinked private dir")
	}

	// Registering real external project succeeds, and workspace_bootstrap MUST reject symlinked leaf AGENTS.md.
	if _, err := m.Call(ctx, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "real-proj",
		"name":       "Real Proj",
		"root_path":  extProj,
	}); err != nil {
		t.Fatalf("upsert real-proj: %v", err)
	}
	if _, err := m.Call(ctx, "workspace_bootstrap", map[string]any{"project_id": "real-proj"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "symlink") {
		t.Fatalf("expected workspace_bootstrap to reject symlinked leaf AGENTS.md, got err=%v", err)
	}
}

func TestExternalSkillDirRejectsProtectedTargetsAndSymlinkReads(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := t.TempDir()
	outside := t.TempDir()

	// Create protected directories containing SKILL.md.
	skillBody := "---\nname: leaked-skill\ndescription: secret\n---\nSECRET_SKILL_BODY\n"
	writeTestFile(t, filepath.Join(ws, ".harness", "private", "SKILL.md"), skillBody)
	writeTestFile(t, filepath.Join(ws, ".harness", "SKILL.md"), skillBody)
	writeTestFile(t, filepath.Join(ws, ".git", "SKILL.md"), skillBody)
	writeTestFile(t, filepath.Join(ws, ".wt", "w1", "SKILL.md"), skillBody)

	userSkillsDir := filepath.Join(home, ".agents", "skills")
	if err := os.MkdirAll(userSkillsDir, 0o755); err != nil {
		t.Fatalf("mkdir user skills: %v", err)
	}

	protectedLinks := map[string]string{
		"sym-private": filepath.Join(ws, ".harness", "private"),
		"sym-harness": filepath.Join(ws, ".harness"),
		"sym-git":     filepath.Join(ws, ".git"),
		"sym-wt":      filepath.Join(ws, ".wt", "w1"),
	}
	for name, target := range protectedLinks {
		link := filepath.Join(userSkillsDir, name)
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s: %v", name, err)
		}
	}

	// Also create a benign external skill with a symlinked file and symlinked subdir inside it.
	goodSkill := filepath.Join(userSkillsDir, "good-skill")
	writeTestFile(t, filepath.Join(goodSkill, "SKILL.md"), "---\nname: good-skill\ndescription: ok\n---\nGOOD_BODY\n")
	writeTestFile(t, filepath.Join(goodSkill, "references", "ok.md"), "OK_REF\n")
	writeTestFile(t, filepath.Join(outside, "secret.md"), "LEAKED_REF\n")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(goodSkill, "references", "leak.md")); err != nil {
		t.Fatalf("symlink leak.md: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(goodSkill, "linkeddir")); err != nil {
		t.Fatalf("symlink linkeddir: %v", err)
	}

	// End-to-end via Manager: protected symlinked user skills must not be readable or listed as valid.
	m, err := workflow.New(ws, nil)
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	for name := range protectedLinks {
		if _, err := m.Call(context.Background(), "skill_manage", map[string]any{
			"action": "read",
			"name":   name,
		}); err == nil {
			t.Fatalf("expected skill_manage(read, %q) to fail for protected symlink target", name)
		}
	}

	// Benign external skill and its regular reference file remain readable.
	got := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read",
		"name":   "good-skill",
	})
	if content, _ := got["content"].(string); !strings.Contains(content, "GOOD_BODY") {
		t.Fatalf("expected good-skill content, got %v", got)
	}
	okRef := callWorkflow(t, m, "skill_manage", map[string]any{
		"action": "read_file",
		"name":   "good-skill",
		"path":   "references/ok.md",
	})
	if content, _ := okRef["content"].(string); content != "OK_REF\n" {
		t.Fatalf("expected regular reference file content, got %v", okRef)
	}

	// Symlinked reference file and symlinked subdirectory inside external skill must be rejected.
	if _, err := m.Call(context.Background(), "skill_manage", map[string]any{
		"action": "read_file",
		"name":   "good-skill",
		"path":   "references/leak.md",
	}); err == nil {
		t.Fatalf("expected skill_manage(read_file) to reject symlinked reference file")
	}
	if _, err := m.Call(context.Background(), "skill_manage", map[string]any{
		"action": "read_file",
		"name":   "good-skill",
		"path":   "linkeddir/secret.md",
	}); err == nil {
		t.Fatalf("expected skill_manage(read_file) to reject symlinked parent directory")
	}
}
