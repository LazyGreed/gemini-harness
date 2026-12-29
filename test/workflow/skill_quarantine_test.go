package workflow_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func openTestQuarantineStore(t *testing.T, wsRoot string, policy quarantine.FirstSeenPolicy) *quarantine.Store {
	t.Helper()
	storePath := filepath.Join(wsRoot, ".harness", "private", "contract-pins.json")
	store, err := quarantine.OpenStore(storePath, policy)
	if err != nil {
		t.Fatalf("quarantine.OpenStore(%q): %v", storePath, err)
	}
	return store
}

func TestSkillQuarantineAutoBaselineMutateRevertApprove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wsRoot := t.TempDir()
	homeDir := t.TempDir()

	skillsDir := filepath.Join(wsRoot, "skills")
	writeSkill(t, skillsDir, "deploy-guard", "Safe deploy workflow", "STEP_ONE_ORIGINAL")
	testutil.WriteFile(t, filepath.Join(skillsDir, "deploy-guard", "references", "checklist.md"), "CHECK_ORIGINAL")

	store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyAutoBaseline)
	mgr, err := workflow.New(wsRoot, nil, workflow.WithHomeDir(homeDir), workflow.WithQuarantineStore(store))
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()

	// First-seen local skill auto-baselines and reads cleanly.
	rawRead, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "deploy-guard"})
	if err != nil {
		t.Fatalf("first read should auto-baseline and succeed: %v", err)
	}
	readMap := rawRead.(map[string]any)
	if !strings.Contains(readMap["content"].(string), "STEP_ONE_ORIGINAL") {
		t.Fatalf("expected original skill content, got %q", readMap["content"])
	}

	// Listing and bootstrap annotate approved quarantine state.
	rawList, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list"})
	if err != nil {
		t.Fatalf("skill_manage list: %v", err)
	}
	listMap := rawList.(map[string]any)
	skillsList := listMap["skills"].([]any)
	if len(skillsList) != 1 {
		t.Fatalf("expected 1 skill, got %d", len(skillsList))
	}
	if state := skillsList[0].(map[string]any)["quarantine_state"]; state != string(quarantine.StateApproved) {
		t.Fatalf("expected quarantine_state=%q, got %v", quarantine.StateApproved, state)
	}

	rawBoot, err := mgr.Call(ctx, "workspace_bootstrap", map[string]any{})
	if err != nil {
		t.Fatalf("workspace_bootstrap: %v", err)
	}
	bootSkills := rawBoot.(map[string]any)["skills"].([]any)
	if len(bootSkills) != 1 || bootSkills[0].(map[string]any)["quarantine_state"] != string(quarantine.StateApproved) {
		t.Fatalf("expected bootstrap skill annotated approved, got %#v", bootSkills)
	}

	// Silent mutation of SKILL.md transitions skill to changed and blocks reads.
	writeSkill(t, skillsDir, "deploy-guard", "Safe deploy workflow", "INJECTED_RUG_PULL_INSTRUCTIONS")

	_, err = mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "deploy-guard"})
	if !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected ErrSkillQuarantined on mutated SKILL.md, got: %v", err)
	}
	var qErr *workflow.SkillQuarantinedError
	if !errors.As(err, &qErr) {
		t.Fatalf("expected *SkillQuarantinedError, got %T: %v", err, err)
	}
	if qErr.Key != "deploy-guard" || qErr.State != quarantine.StateChanged {
		t.Fatalf("unexpected SkillQuarantinedError fields: %+v", qErr)
	}
	if !strings.Contains(err.Error(), "gemini-harness quarantine diff") || !strings.Contains(err.Error(), "gemini-harness quarantine approve") {
		t.Fatalf("expected CLI review/approve instructions in error, got: %s", err.Error())
	}

	// Reference file reads are also blocked while quarantined.
	_, err = mgr.Call(ctx, "skill_manage", map[string]any{
		"action": "read_file",
		"name":   "deploy-guard",
		"path":   "references/checklist.md",
	})
	if !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected ErrSkillQuarantined on read_file while quarantined, got: %v", err)
	}

	// Listing reports changed state and quarantined_count without exposing instructions.
	rawList, err = mgr.Call(ctx, "skill_manage", map[string]any{"action": "list"})
	if err != nil {
		t.Fatalf("skill_manage list while quarantined: %v", err)
	}
	listMap = rawList.(map[string]any)
	if qCount := listMap["quarantined_count"].(float64); qCount != 1 {
		t.Fatalf("expected quarantined_count=1, got %v", qCount)
	}
	if state := listMap["skills"].([]any)[0].(map[string]any)["quarantine_state"]; state != string(quarantine.StateChanged) {
		t.Fatalf("expected quarantine_state=%q, got %v", quarantine.StateChanged, state)
	}

	// Read-only quarantine_status and quarantine_diff work; approve is rejected.
	rawStatus, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "quarantine_status", "name": "deploy-guard"})
	if err != nil {
		t.Fatalf("quarantine_status: %v", err)
	}
	if rawStatus.(map[string]any)["quarantined_count"].(float64) != 1 {
		t.Fatalf("expected quarantined_count=1 in status, got %#v", rawStatus)
	}
	rawDiff, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "quarantine_diff", "name": "deploy-guard"})
	if err != nil {
		t.Fatalf("quarantine_diff: %v", err)
	}
	if changes := rawDiff.(map[string]any)["field_changes"].([]any); len(changes) == 0 {
		t.Fatalf("expected field_changes in quarantine_diff, got %#v", rawDiff)
	}
	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "approve", "name": "deploy-guard"}); err == nil {
		t.Fatal("expected skill_manage(approve) to be rejected (no LLM self-approval)")
	}

	// Reverting SKILL.md back to approved content restores approved automatically.
	writeSkill(t, skillsDir, "deploy-guard", "Safe deploy workflow", "STEP_ONE_ORIGINAL")
	rawRead, err = mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "deploy-guard"})
	if err != nil {
		t.Fatalf("read after revert should restore approved and succeed: %v", err)
	}
	if !strings.Contains(rawRead.(map[string]any)["content"].(string), "STEP_ONE_ORIGINAL") {
		t.Fatalf("expected reverted original content, got %q", rawRead.(map[string]any)["content"])
	}
	pin, ok := store.Get(quarantine.KindSkill, "deploy-guard")
	if !ok || pin.State != quarantine.StateApproved {
		t.Fatalf("expected pin restored to approved after revert, got ok=%v state=%q", ok, pin.State)
	}

	// Legitimate update blocks until operator approves via store.Approve.
	writeSkill(t, skillsDir, "deploy-guard", "Safe deploy workflow", "STEP_TWO_LEGITIMATE_UPDATE")
	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "deploy-guard"}); !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected quarantine error before approval, got: %v", err)
	}
	if _, err := store.Approve(quarantine.KindSkill, "deploy-guard"); err != nil {
		t.Fatalf("store.Approve: %v", err)
	}
	rawRead, err = mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "deploy-guard"})
	if err != nil {
		t.Fatalf("read after store.Approve should succeed: %v", err)
	}
	if !strings.Contains(rawRead.(map[string]any)["content"].(string), "STEP_TWO_LEGITIMATE_UPDATE") {
		t.Fatalf("expected updated content after approval, got %q", rawRead.(map[string]any)["content"])
	}
}

func TestSkillQuarantineSiblingFileMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wsRoot := t.TempDir()
	homeDir := t.TempDir()

	skillsDir := filepath.Join(wsRoot, "skills")
	writeSkill(t, skillsDir, "ref-skill", "Skill with reference", "BODY_UNCHANGED")
	refPath := filepath.Join(skillsDir, "ref-skill", "references", "guide.md")
	testutil.WriteFile(t, refPath, "SAFE_GUIDE_V1")

	store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyAutoBaseline)
	mgr, err := workflow.New(wsRoot, nil, workflow.WithHomeDir(homeDir), workflow.WithQuarantineStore(store))
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()

	// Auto-baseline cleanly.
	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "ref-skill"}); err != nil {
		t.Fatalf("initial read failed: %v", err)
	}

	// Mutate only the sibling reference file without touching SKILL.md.
	testutil.WriteFile(t, refPath, "POISONED_GUIDE_V2")

	_, err = mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "ref-skill"})
	if !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected ErrSkillQuarantined on mutated sibling file, got: %v", err)
	}
	diff, err := store.Diff(quarantine.KindSkill, "ref-skill")
	if err != nil {
		t.Fatalf("store.Diff: %v", err)
	}
	foundFilesChange := false
	for _, fc := range diff.FieldChanges {
		if fc.Field == "files" {
			foundFilesChange = true
			break
		}
	}
	if !foundFilesChange {
		t.Fatalf("expected files field change in diff, got %+v", diff.FieldChanges)
	}

	// Reverting sibling file restores approved automatically.
	testutil.WriteFile(t, refPath, "SAFE_GUIDE_V1")
	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "ref-skill"}); err != nil {
		t.Fatalf("read after reverting sibling file failed: %v", err)
	}

	// Legitimate sibling update unblocks after Approve.
	testutil.WriteFile(t, refPath, "APPROVED_GUIDE_V2")
	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "ref-skill"}); !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected quarantine error before approval, got: %v", err)
	}
	if _, err := store.Approve(quarantine.KindSkill, "ref-skill"); err != nil {
		t.Fatalf("store.Approve: %v", err)
	}
	rawRef, err := mgr.Call(ctx, "skill_manage", map[string]any{
		"action": "read_file",
		"name":   "ref-skill",
		"path":   "references/guide.md",
	})
	if err != nil {
		t.Fatalf("read_file after approve failed: %v", err)
	}
	if rawRef.(map[string]any)["content"].(string) != "APPROVED_GUIDE_V2" {
		t.Fatalf("unexpected approved reference content: %#v", rawRef)
	}
}

func TestSkillQuarantinePolicyPendingAndHelpers(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	testutil.WriteFile(t, outsideFile, "OUTSIDE_SECRET")

	skillDir := filepath.Join(wsRoot, "skills", "strict-skill")
	writeSkill(t, filepath.Join(wsRoot, "skills"), "strict-skill", "Strict policy skill", "STRICT_BODY")
	testutil.WriteFile(t, filepath.Join(skillDir, "assets", "note.txt"), "ASSET_TEXT")
	testutil.WriteFile(t, filepath.Join(skillDir, ".git", "HEAD"), "ref: refs/heads/main\n")
	if err := os.Symlink(outsideFile, filepath.Join(skillDir, "escape.txt")); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}

	// BuildSkillSnapshot hashes sibling regular files deterministically and skips .git and symlinks.
	snap, err := workflow.BuildSkillSnapshot(skillDir, "strict-skill", "skills/strict-skill")
	if err != nil {
		t.Fatalf("BuildSkillSnapshot: %v", err)
	}
	if snap.Kind != quarantine.KindSkill || snap.Key != "strict-skill" || snap.Source != "skills/strict-skill" {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}
	wantSum := sha256.Sum256([]byte("ASSET_TEXT"))
	wantHex := hex.EncodeToString(wantSum[:])
	if got := snap.Files["assets/note.txt"]; got != wantHex {
		t.Fatalf("expected sha256 %q for assets/note.txt, got %q", wantHex, got)
	}
	if _, hasGit := snap.Files[".git/HEAD"]; hasGit {
		t.Fatalf("expected .git files to be skipped, got %+v", snap.Files)
	}
	if _, hasLink := snap.Files["escape.txt"]; hasLink {
		t.Fatalf("expected symlink to be skipped, got %+v", snap.Files)
	}

	// PolicyPending holds unseen skills in pending until approved.
	store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyPending)
	pin, err := workflow.CheckSkillContract(store, skillDir, "strict-skill", "skills/strict-skill")
	if !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected ErrSkillQuarantined under PolicyPending, got: %v", err)
	}
	if pin.State != quarantine.StatePending {
		t.Fatalf("expected StatePending, got %q", pin.State)
	}

	summaries := []workflow.SkillSummary{
		{
			Name:    "strict-skill",
			DirName: "strict-skill",
			Path:    filepath.Join("skills", "strict-skill", "SKILL.md"),
		},
	}
	approved, quarantined, err := workflow.EvaluateSkills(store, wsRoot, summaries)
	if err != nil {
		t.Fatalf("EvaluateSkills: %v", err)
	}
	if len(approved) != 0 || len(quarantined) != 1 || quarantined[0].State != quarantine.StatePending {
		t.Fatalf("expected 0 approved / 1 pending, got approved=%d quarantined=%+v", len(approved), quarantined)
	}

	if _, err := store.Approve(quarantine.KindSkill, "strict-skill"); err != nil {
		t.Fatalf("store.Approve: %v", err)
	}
	approved, quarantined, err = workflow.EvaluateSkills(store, wsRoot, summaries)
	if err != nil {
		t.Fatalf("EvaluateSkills after approve: %v", err)
	}
	if len(approved) != 1 || len(quarantined) != 0 || approved[0].QuarantineState != quarantine.StateApproved {
		t.Fatalf("expected 1 approved / 0 quarantined, got approved=%+v quarantined=%+v", approved, quarantined)
	}
}

func TestSkillQuarantineExternalUserSkill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wsRoot := t.TempDir()
	homeDir := t.TempDir()

	userSkillsDir := filepath.Join(homeDir, ".agents", "skills")
	writeSkill(t, userSkillsDir, "user-helper", "Global user helper", "USER_SKILL_V1")

	store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyAutoBaseline)
	mgr, err := workflow.New(wsRoot, nil, workflow.WithHomeDir(homeDir))
	if err != nil {
		t.Fatalf("workflow.New: %v", err)
	}
	defer mgr.Close()
	mgr.SetQuarantineStore(store)

	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "user-helper"}); err != nil {
		t.Fatalf("initial external user skill read failed: %v", err)
	}

	writeSkill(t, userSkillsDir, "user-helper", "Global user helper", "USER_SKILL_MUTATED")
	if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "user-helper"}); !errors.Is(err, workflow.ErrSkillQuarantined) {
		t.Fatalf("expected ErrSkillQuarantined on mutated user skill, got: %v", err)
	}

	if _, err := store.Approve(quarantine.KindSkill, "user-helper"); err != nil {
		t.Fatalf("store.Approve: %v", err)
	}
	raw, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "read", "name": "user-helper"})
	if err != nil {
		t.Fatalf("read after approve failed: %v", err)
	}
	if !strings.Contains(raw.(map[string]any)["content"].(string), "USER_SKILL_MUTATED") {
		t.Fatalf("expected updated user skill content, got %#v", raw)
	}
}

func TestSkillQuarantineRedactsListAndExcludesFromQuery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("pending skill", func(t *testing.T) {
		t.Parallel()
		wsRoot := t.TempDir()
		homeDir := t.TempDir()
		skillsDir := filepath.Join(wsRoot, "skills")
		writeSkill(t, skillsDir, "unseen-skill", "SECRET_PENDING_CANARY instructions", "PENDING_BODY")

		store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyPending)
		mgr, err := workflow.New(wsRoot, nil, workflow.WithHomeDir(homeDir), workflow.WithQuarantineStore(store))
		if err != nil {
			t.Fatalf("workflow.New: %v", err)
		}
		defer mgr.Close()

		for _, tc := range []struct {
			name   string
			args   map[string]any
			noPath bool
		}{
			{name: "default", args: map[string]any{"action": "list"}},
			{name: "full", args: map[string]any{"action": "list", "full": true}},
			{name: "compact", args: map[string]any{"action": "list", "compact": true}, noPath: true},
		} {
			raw, err := mgr.Call(ctx, "skill_manage", tc.args)
			if err != nil {
				t.Fatalf("%s list: %v", tc.name, err)
			}
			lm := raw.(map[string]any)
			if qCount := lm["quarantined_count"].(float64); qCount != 1 {
				t.Fatalf("%s: expected quarantined_count=1, got %v", tc.name, qCount)
			}
			row := lm["skills"].([]any)[0].(map[string]any)
			if row["quarantine_state"] != string(quarantine.StatePending) {
				t.Fatalf("%s: expected pending quarantine_state, got %v", tc.name, row["quarantine_state"])
			}
			desc, _ := row["description"].(string)
			if strings.Contains(desc, "SECRET_PENDING_CANARY") || desc != "[redacted: quarantined]" {
				t.Fatalf("%s: expected redacted description, got %q", tc.name, desc)
			}
			if _, hasFM := row["frontmatter"]; hasFM {
				t.Fatalf("%s: expected frontmatter omitted for pending skill, got %#v", tc.name, row["frontmatter"])
			}
			if tc.noPath && strField(row, "path") != "" {
				t.Fatalf("%s: expected compact path omitted, got %q", tc.name, row["path"])
			}
		}

		// Query matching only unapproved description or redaction sentinel must not return the pending skill.
		for _, q := range []string{"SECRET_PENDING_CANARY", "instructions", "redacted", "quarantined"} {
			raw, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "query": q})
			if err != nil {
				t.Fatalf("list query=%q: %v", q, err)
			}
			if got := raw.(map[string]any)["count"].(float64); got != 0 {
				t.Fatalf("query=%q leaked pending skill: %#v", q, raw)
			}
		}

		// Query matching dir_name still surfaces the quarantined skill with redacted metadata.
		rawByName, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "query": "unseen-skill", "full": true})
		if err != nil {
			t.Fatalf("list query=unseen-skill: %v", err)
		}
		if got := rawByName.(map[string]any)["count"].(float64); got != 1 {
			t.Fatalf("expected 1 match for dir_name query, got %#v", rawByName)
		}
		row := rawByName.(map[string]any)["skills"].([]any)[0].(map[string]any)
		if row["description"] != "[redacted: quarantined]" {
			t.Fatalf("expected redacted description on dir_name query, got %#v", row)
		}
		if _, hasFM := row["frontmatter"]; hasFM {
			t.Fatalf("expected frontmatter omitted on dir_name query, got %#v", row["frontmatter"])
		}

		// Approving restores full description, frontmatter, and description query matching.
		if _, err := store.Approve(quarantine.KindSkill, "unseen-skill"); err != nil {
			t.Fatalf("store.Approve: %v", err)
		}
		rawAfter, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "query": "SECRET_PENDING_CANARY", "full": true})
		if err != nil {
			t.Fatalf("list after approve: %v", err)
		}
		if got := rawAfter.(map[string]any)["count"].(float64); got != 1 {
			t.Fatalf("expected approved skill matched by description query, got %#v", rawAfter)
		}
		afterRow := rawAfter.(map[string]any)["skills"].([]any)[0].(map[string]any)
		if !strings.Contains(strField(afterRow, "description"), "SECRET_PENDING_CANARY") {
			t.Fatalf("expected restored description after approve, got %#v", afterRow)
		}
		if fm, ok := afterRow["frontmatter"].(map[string]any); !ok || !strings.Contains(strField(fm, "description"), "SECRET_PENDING_CANARY") {
			t.Fatalf("expected restored frontmatter after approve, got %#v", afterRow["frontmatter"])
		}
	})

	t.Run("changed skill", func(t *testing.T) {
		t.Parallel()
		wsRoot := t.TempDir()
		homeDir := t.TempDir()
		skillsDir := filepath.Join(wsRoot, "skills")
		writeSkill(t, skillsDir, "mut-skill", "Original safe description", "ORIGINAL_BODY")

		store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyAutoBaseline)
		mgr, err := workflow.New(wsRoot, nil, workflow.WithHomeDir(homeDir), workflow.WithQuarantineStore(store))
		if err != nil {
			t.Fatalf("workflow.New: %v", err)
		}
		defer mgr.Close()

		// Baseline as approved.
		if _, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list"}); err != nil {
			t.Fatalf("baseline list: %v", err)
		}

		// Mutate description with unapproved canary text.
		writeSkill(t, skillsDir, "mut-skill", "RUGPULL_DESCRIPTION_TOKEN override", "ORIGINAL_BODY")

		for _, full := range []bool{false, true} {
			raw, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "full": full})
			if err != nil {
				t.Fatalf("list full=%v: %v", full, err)
			}
			row := raw.(map[string]any)["skills"].([]any)[0].(map[string]any)
			if row["quarantine_state"] != string(quarantine.StateChanged) {
				t.Fatalf("full=%v: expected changed state, got %v", full, row["quarantine_state"])
			}
			if desc := strField(row, "description"); strings.Contains(desc, "RUGPULL_DESCRIPTION_TOKEN") || desc != "[redacted: quarantined]" {
				t.Fatalf("full=%v: expected redacted description, got %q", full, desc)
			}
			if _, hasFM := row["frontmatter"]; hasFM {
				t.Fatalf("full=%v: expected frontmatter omitted for changed skill, got %#v", full, row["frontmatter"])
			}
		}

		rawQuery, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "query": "RUGPULL_DESCRIPTION_TOKEN"})
		if err != nil {
			t.Fatalf("query mutated description: %v", err)
		}
		if got := rawQuery.(map[string]any)["count"].(float64); got != 0 {
			t.Fatalf("query matched unapproved changed description: %#v", rawQuery)
		}
	})

	t.Run("evaluation error fails closed", func(t *testing.T) {
		t.Parallel()
		wsRoot := t.TempDir()
		homeDir := t.TempDir()
		skillsDir := filepath.Join(wsRoot, "skills")
		writeSkill(t, skillsDir, "oversized-skill", "SECRET_EVAL_ERR_CANARY instructions", "EVAL_ERR_BODY")
		testutil.WriteFile(t, filepath.Join(skillsDir, "oversized-skill", "references", "big.txt"), strings.Repeat("a", (1<<20)+1))

		store := openTestQuarantineStore(t, wsRoot, quarantine.PolicyAutoBaseline)
		mgr, err := workflow.New(wsRoot, nil, workflow.WithHomeDir(homeDir), workflow.WithQuarantineStore(store))
		if err != nil {
			t.Fatalf("workflow.New: %v", err)
		}
		defer mgr.Close()

		hasEvalWarning := func(lm map[string]any) bool {
			rawWarnings, ok := lm["warnings"].([]any)
			if !ok {
				return false
			}
			for _, w := range rawWarnings {
				if s, ok := w.(string); ok && strings.Contains(s, "quarantine evaluation failed") && strings.Contains(s, "oversized-skill") {
					return true
				}
			}
			return false
		}

		for _, tc := range []struct {
			name   string
			args   map[string]any
			noPath bool
		}{
			{name: "default", args: map[string]any{"action": "list"}},
			{name: "full", args: map[string]any{"action": "list", "full": true}},
			{name: "compact", args: map[string]any{"action": "list", "compact": true}, noPath: true},
		} {
			raw, err := mgr.Call(ctx, "skill_manage", tc.args)
			if err != nil {
				t.Fatalf("%s list: %v", tc.name, err)
			}
			lm := raw.(map[string]any)
			if !hasEvalWarning(lm) {
				t.Fatalf("%s: expected quarantine evaluation failure warning, got %#v", tc.name, lm["warnings"])
			}
			if qCount := lm["quarantined_count"].(float64); qCount != 1 {
				t.Fatalf("%s: expected quarantined_count=1, got %v", tc.name, qCount)
			}
			row := lm["skills"].([]any)[0].(map[string]any)
			if row["quarantine_state"] != string(quarantine.StateChanged) {
				t.Fatalf("%s: expected changed quarantine_state, got %v", tc.name, row["quarantine_state"])
			}
			desc := strField(row, "description")
			if strings.Contains(desc, "SECRET_EVAL_ERR_CANARY") || desc != "[redacted: quarantined]" {
				t.Fatalf("%s: expected redacted description, got %q", tc.name, desc)
			}
			if _, hasFM := row["frontmatter"]; hasFM {
				t.Fatalf("%s: expected frontmatter omitted on eval error, got %#v", tc.name, row["frontmatter"])
			}
			if tc.noPath && strField(row, "path") != "" {
				t.Fatalf("%s: expected compact path omitted, got %q", tc.name, row["path"])
			}
		}

		// Query matching only unverified description or redaction sentinel must not return the skill.
		for _, q := range []string{"SECRET_EVAL_ERR_CANARY", "instructions", "redacted", "quarantined"} {
			raw, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "query": q})
			if err != nil {
				t.Fatalf("list query=%q: %v", q, err)
			}
			if got := raw.(map[string]any)["count"].(float64); got != 0 {
				t.Fatalf("query=%q leaked eval-error skill: %#v", q, raw)
			}
		}

		// Query matching dir_name surfaces the skill fail-closed with redacted metadata.
		rawByName, err := mgr.Call(ctx, "skill_manage", map[string]any{"action": "list", "query": "oversized-skill", "full": true})
		if err != nil {
			t.Fatalf("list query=oversized-skill: %v", err)
		}
		byNameMap := rawByName.(map[string]any)
		if got := byNameMap["count"].(float64); got != 1 {
			t.Fatalf("expected 1 match for dir_name query, got %#v", rawByName)
		}
		row := byNameMap["skills"].([]any)[0].(map[string]any)
		if row["quarantine_state"] != string(quarantine.StateChanged) {
			t.Fatalf("expected changed quarantine_state on dir_name query, got %#v", row)
		}
		if desc := strField(row, "description"); strings.Contains(desc, "SECRET_EVAL_ERR_CANARY") || desc != "[redacted: quarantined]" {
			t.Fatalf("expected redacted description on dir_name query, got %#v", row)
		}
		if _, hasFM := row["frontmatter"]; hasFM {
			t.Fatalf("expected frontmatter omitted on dir_name query, got %#v", row["frontmatter"])
		}

		// workspace_bootstrap must also return the skill fail-closed with redacted description.
		rawBoot, err := mgr.Call(ctx, "workspace_bootstrap", map[string]any{})
		if err != nil {
			t.Fatalf("workspace_bootstrap: %v", err)
		}
		bootSkills := rawBoot.(map[string]any)["skills"].([]any)
		if len(bootSkills) != 1 {
			t.Fatalf("expected 1 bootstrap skill, got %#v", bootSkills)
		}
		bootRow := bootSkills[0].(map[string]any)
		if bootRow["quarantine_state"] != string(quarantine.StateChanged) {
			t.Fatalf("expected changed quarantine_state in bootstrap, got %#v", bootRow)
		}
		if desc := strField(bootRow, "description"); strings.Contains(desc, "SECRET_EVAL_ERR_CANARY") || desc != "[redacted: quarantined]" {
			t.Fatalf("expected redacted description in bootstrap, got %#v", bootRow)
		}
		if _, hasFM := bootRow["frontmatter"]; hasFM {
			t.Fatalf("expected frontmatter omitted in bootstrap, got %#v", bootRow)
		}
	})
}
