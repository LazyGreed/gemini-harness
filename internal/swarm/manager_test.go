package swarm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwarmParallelExecutionAndMailbox(t *testing.T) {
	root := t.TempDir()
	mockRunner := filepath.Join(root, "mock-agent.sh")
	script := "#!/bin/sh\necho \"ROLE=$QUINTET_ROLE PROMPT=$1\"\n"
	if err := os.WriteFile(mockRunner, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.runnerOverride = mockRunner

	// 1. Role discovery includes built-in Quintet roles.
	roles := m.DiscoverRoles()
	if len(roles) < 4 {
		t.Fatalf("expected at least 4 Quintet roles, got %d", len(roles))
	}

	// 2. Parallel swarm spawn + wait.
	res, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action":   "swarm",
		"group_id": "grp_test",
		"wait":     true,
		"agents": []any{
			map[string]any{"role": "felix", "name": "stream-a", "prompt": "implement feature A"},
			map[string]any{"role": "vera", "name": "reviewer", "prompt": "review feature A"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rm := res.(map[string]any)
	if rm["ok"] != true || rm["count"] != 2 {
		t.Fatalf("unexpected swarm result: %v", rm)
	}
	results := rm["results"].([]map[string]any)
	var combined strings.Builder
	for _, item := range results {
		combined.WriteString(item["output"].(string))
	}
	if !strings.Contains(combined.String(), "ROLE=felix") || !strings.Contains(combined.String(), "ROLE=vera") {
		t.Fatalf("missing expected role outputs: %q", combined.String())
	}

	// 3. Peer mailbox handoff (Felix -> Vera).
	if _, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action":   "send_message",
		"group_id": "grp_test",
		"from":     "felix",
		"to":       "vera",
		"subject":  "STREAM s1 ready",
		"body":     "REF main@abc123; BASE def456; CHECKS pass",
	}); err != nil {
		t.Fatal(err)
	}
	mb, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action": "read_mailbox", "group_id": "grp_test", "to": "vera",
	})
	if err != nil || mb.(map[string]any)["count"] != 1 {
		t.Fatalf("unexpected mailbox result: %v %v", mb, err)
	}

	// 4. Reject cwd traversal.
	if _, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action": "spawn", "prompt": "hi", "cwd": "../outside",
	}); err == nil {
		t.Fatal("expected cwd traversal to fail")
	}

	// 5. isolate_worktree creates a detached git worktree under .wt/swarm/.
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cmdArgs := range [][]string{
		{"init"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		cmd := exec.Command("git", append([]string{"-C", repo}, cmdArgs...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", cmdArgs, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cmdArgs := range [][]string{{"add", "README.md"}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", repo}, cmdArgs...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", cmdArgs, err, out)
		}
	}
	isoRes, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action":           "spawn",
		"role":             "felix",
		"name":             "iso-worker",
		"cwd":              "repo",
		"prompt":           "isolated task",
		"isolate_worktree": true,
		"wait":             true,
	})
	if err != nil {
		t.Fatal(err)
	}
	isoInfo := isoRes.(map[string]any)["agent"].(AgentInfo)
	if !strings.Contains(isoInfo.WorktreePath, filepath.Join("repo", ".wt", "swarm")) || isoInfo.Status != "completed" {
		t.Fatalf("expected isolated worktree path under .wt/swarm, got %+v", isoInfo)
	}

	// 6. Steer preserves WorktreePath.
	steerRes, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action":   "steer",
		"agent_id": isoInfo.ID,
		"prompt":   "follow-up in same worktree",
		"wait":     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	steerInfo := steerRes.(map[string]any)["agent"].(AgentInfo)
	if steerInfo.WorktreePath != isoInfo.WorktreePath {
		t.Fatalf("expected steer to preserve WorktreePath %q, got %q", isoInfo.WorktreePath, steerInfo.WorktreePath)
	}

	// 7. Prune removes completed .wt/swarm worktree.
	pruneRes, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action": "prune",
	})
	if err != nil {
		t.Fatal(err)
	}
	if pruneRes.(map[string]any)["removed"] != 1 {
		t.Fatalf("expected 1 pruned worktree, got %v", pruneRes)
	}
	if _, err := os.Stat(filepath.Join(root, isoInfo.WorktreePath)); !os.IsNotExist(err) {
		t.Fatalf("expected pruned worktree to be removed, stat err=%v", err)
	}
}

func TestSwarmHardeningEdgeCases(t *testing.T) {
	root := t.TempDir()
	slowRunner := filepath.Join(root, "slow-agent.sh")
	if err := os.WriteFile(slowRunner, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	m.runnerOverride = slowRunner

	// 1. spawnSwarm stops already-launched agents when a later entry fails.
	_, err = m.Call(context.Background(), "swarm_manage", map[string]any{
		"action": "swarm",
		"agents": []any{
			map[string]any{"role": "felix", "name": "ok-first", "prompt": "long task"},
			map[string]any{"role": "felix", "name": "bad-second", "prompt": ""}, // fails validation
		},
	})
	if err == nil {
		t.Fatal("expected swarm launch to fail on missing prompt")
	}
	m.mu.Lock()
	var firstRun *agentRun
	for _, r := range m.agents {
		firstRun = r
	}
	m.mu.Unlock()
	if firstRun == nil {
		t.Fatal("expected first agent to have been registered before rollback")
	}
	<-firstRun.done
	if st := firstRun.snapshot().Status; st != "canceled" {
		t.Fatalf("expected rolled-back first agent status=canceled, got %q", st)
	}

	// 2. History cap prunes oldest terminal agents beyond 100.
	m.mu.Lock()
	for i := 0; i < 110; i++ {
		id := newID("agt")
		r := &agentRun{
			info: AgentInfo{
				ID:     id,
				Status: "completed",
			},
			done: make(chan struct{}),
		}
		close(r.done)
		m.agents[id] = r
	}
	m.pruneHistoryLocked()
	count := len(m.agents)
	m.mu.Unlock()
	if count > maxAgentHistory {
		t.Fatalf("expected history capped at %d, got %d", maxAgentHistory, count)
	}

	// 3. claude/codex runners reject read_only=true; pi and custom runners allow it.
	if err := validateRunnerCapabilities("/usr/local/bin/claude", true); err == nil {
		t.Fatal("expected claude read_only=true to return error")
	}
	if err := validateRunnerCapabilities("/usr/local/bin/codex", true); err == nil {
		t.Fatal("expected codex read_only=true to return error")
	}
	if err := validateRunnerCapabilities("/usr/local/bin/pi", true); err != nil {
		t.Fatalf("expected pi read_only=true to succeed, got %v", err)
	}
	if err := validateRunnerCapabilities(slowRunner, true); err != nil {
		t.Fatalf("expected custom runner read_only=true to succeed, got %v", err)
	}

	// 4. steer rejects when manager is closed.
	_ = m.Close()
	if _, err := m.Call(context.Background(), "swarm_manage", map[string]any{
		"action":   "steer",
		"agent_id": firstRun.info.ID,
		"prompt":   "should fail",
	}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed error on steer, got %v", err)
	}
}
