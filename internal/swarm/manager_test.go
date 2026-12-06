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
}
