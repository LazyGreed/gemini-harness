package teamboard_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func TestRemoteParticipantLookupEnforcesPrincipal(t *testing.T) {
	// Remote board server.
	remoteDir := t.TempDir()
	remoteMgr, err := teamboard.New(remoteDir, teamboard.Options{})
	if err != nil {
		t.Fatalf("remote teamboard.New: %v", err)
	}
	defer remoteMgr.Close()

	const memberToken = "test-member-token-12345"
	if _, err := remoteMgr.AddMemberWithToken("default", "alice-remote", "AliceRemote", memberToken); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}
	srv := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer srv.Close()

	// Local manager with a saved credential profile pointing at the remote server.
	localDir := t.TempDir()
	ps, err := teamboard.NewProfileStore(localDir)
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}
	if err := ps.Set("alice-prof", srv.URL, memberToken); err != nil {
		t.Fatalf("ProfileStore.Set: %v", err)
	}

	localMgr, err := teamboard.New(localDir, teamboard.Options{})
	if err != nil {
		t.Fatalf("local teamboard.New: %v", err)
	}
	defer localMgr.Close()

	ctx := context.Background()
	joinRes, err := localMgr.Call(ctx, "principal-a", "", map[string]any{
		"action":             "join",
		"board":              "default",
		"handle":             "Alice",
		"credential_profile": "alice-prof",
	})
	if err != nil {
		t.Fatalf("principal-a remote join: %v", err)
	}
	joinMap := joinRes.(map[string]any)
	pidA, _ := joinMap["participant_id"].(string)
	if pidA == "" {
		t.Fatalf("expected participant_id from remote join, got %+v", joinMap)
	}

	// Principal A can post using its cached participant_id without re-specifying credential_profile.
	if _, err := localMgr.Call(ctx, "principal-a", "", map[string]any{
		"action":         "post",
		"board":          "default",
		"participant_id": pidA,
		"body":           "hello from A",
	}); err != nil {
		t.Fatalf("principal-a post with cached pid: %v", err)
	}

	// Principal B passing Principal A's participant_id without credential_profile MUST NOT route to remote.
	if _, err := localMgr.Call(ctx, "principal-b", "", map[string]any{
		"action":         "post",
		"board":          "default",
		"participant_id": pidA,
		"body":           "impersonated message from B",
	}); err == nil {
		t.Fatal("expected cross-principal remote post using another principal's participant_id to fail")
	}

	// Verify the remote board only received A's message.
	snap := remoteMgr.Snapshot()
	if len(snap.Boards) != 1 || len(snap.Boards[0].Messages) != 1 {
		t.Fatalf("expected exactly 1 message on remote board, got %+v", snap.Boards)
	}
	if snap.Boards[0].Messages[0].Body != "hello from A" {
		t.Fatalf("unexpected remote board message: %+v", snap.Boards[0].Messages[0])
	}
}

func TestStoreSaveErrorRollsBackInMemoryState(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not block root writes")
	}
	root := t.TempDir()
	mgr, err := teamboard.New(root, teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	joinRes, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action": "join",
		"board":  "default",
		"handle": "Alice",
	})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	pid := joinRes.(map[string]any)["participant_id"].(string)

	// Make the teamboard state directory read-only so save() fails.
	stateDir := filepath.Join(root, ".harness", "private", "teamboard")
	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "post",
		"board":          "default",
		"participant_id": pid,
		"body":           "should not persist in memory",
	}); err == nil {
		t.Fatal("expected post to fail when teamboard state directory is read-only")
	}

	_ = os.Chmod(stateDir, 0o700)
	snap := mgr.Snapshot()
	if len(snap.Boards) != 1 {
		t.Fatalf("expected 1 board in snapshot, got %d", len(snap.Boards))
	}
	if len(snap.Boards[0].Messages) != 0 {
		t.Fatalf("expected failed post to be rolled back from in-memory state, got %+v", snap.Boards[0].Messages)
	}
}
