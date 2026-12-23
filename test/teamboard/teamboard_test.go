package teamboard_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func mustMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T (%#v)", v, v)
	}
	return m
}

func mustStr(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	s, ok := m[key].(string)
	if !ok {
		t.Fatalf("expected string at key %q, got %T (%#v)", key, m[key], m[key])
	}
	return s
}

func toJSONMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	return out
}

func TestRestartPersistenceAndRetention(t *testing.T) {
	ws := t.TempDir()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	mgr, err := teamboard.NewWithClock(ws, teamboard.Options{
		MaxMessages: 3,
	}, clock)
	if err != nil {
		t.Fatalf("NewWithClock: %v", err)
	}

	ctx := context.Background()
	joinRes, err := mgr.Call(ctx, "alice@example.com", "k-join-1", map[string]any{
		"action":       "join",
		"board":        "demo-board",
		"handle":       "WorkerA",
		"project_id":   "proj-ocr",
		"machine_id":   "host-a",
		"mcp_instance": "mcp-1",
	})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	pid := mustStr(t, mustMap(t, joinRes), "participant_id")
	if !strings.HasPrefix(pid, "p_") {
		t.Fatalf("unexpected participant_id format: %q", pid)
	}

	// Post 5 messages to verify bounded retention (MaxMessages = 3).
	for i := 1; i <= 5; i++ {
		_, err := mgr.Call(ctx, "alice@example.com", fmt.Sprintf("k-post-%d", i), map[string]any{
			"action":         "post",
			"board":          "demo-board",
			"participant_id": pid,
			"body":           fmt.Sprintf("msg-%d", i),
			"kind":           "decision",
			"refs":           map[string]any{"task": "t-1"},
		})
		if err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}

	// Claim a scope.
	claimRes, err := mgr.Call(ctx, "alice@example.com", "k-claim-1", map[string]any{
		"action":         "claim",
		"board":          "demo-board",
		"participant_id": pid,
		"scope":          "path:internal/teamboard/*.go",
		"ttl_sec":        300,
		"note":           "implementing package",
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if ok, _ := mustMap(t, claimRes)["acquired"].(bool); !ok {
		t.Fatalf("expected acquired=true, got %#v", claimRes)
	}

	// Verify file permissions (0700 dir, 0600 state file) and workflow/state.json untouched.
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(mgr.StorePath()))
		if err != nil {
			t.Fatalf("stat teamboard dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("expected dir perm 0700, got %04o", perm)
		}
		fileInfo, err := os.Stat(mgr.StorePath())
		if err != nil {
			t.Fatalf("stat state.json: %v", err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected file perm 0600, got %04o", perm)
		}
	}
	if _, err := os.Stat(filepath.Join(ws, ".harness", "workflow", "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workflow/state.json must never be created by teamboard")
	}

	// Restart Manager on same workspace.
	mgr2, err := teamboard.NewWithClock(ws, teamboard.Options{
		MaxMessages: 3,
	}, clock)
	if err != nil {
		t.Fatalf("reopen Manager: %v", err)
	}

	snap := mgr2.Snapshot()
	if len(snap.Boards) != 1 {
		t.Fatalf("expected 1 board after restart, got %d", len(snap.Boards))
	}
	b := snap.Boards[0]
	if b.Name != "demo-board" || b.NextSeq != 5 {
		t.Fatalf("unexpected board after restart: name=%q next_seq=%d", b.Name, b.NextSeq)
	}
	if len(b.Messages) != 3 || b.Messages[0].Seq != 3 || b.Messages[2].Seq != 5 {
		t.Fatalf("expected 3 retained messages [3..5], got %#v", b.Messages)
	}
	if len(b.Claims) != 1 || b.Claims[0].Scope != "path:internal/teamboard/*.go" {
		t.Fatalf("expected persisted claim, got %#v", b.Claims)
	}

	sum := mgr2.Summary("proj-ocr")
	if sum.TotalMessages != 3 || sum.TotalActiveClaims != 1 {
		t.Fatalf("unexpected summary: %#v", sum)
	}

	// Idempotency key survives restart.
	retryJoin, err := mgr2.Call(ctx, "alice@example.com", "k-join-1", map[string]any{
		"action": "join",
		"board":  "demo-board",
		"handle": "WorkerA",
	})
	if err != nil {
		t.Fatalf("retry join after restart: %v", err)
	}
	if gotPID := mustStr(t, mustMap(t, retryJoin), "participant_id"); gotPID != pid {
		t.Fatalf("expected cached participant_id %q, got %q", pid, gotPID)
	}
}

func TestConcurrentClaimContentionRace(t *testing.T) {
	ws := t.TempDir()
	mgr, err := teamboard.New(ws, teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	const workers = 16
	pids := make([]string, workers)
	for i := 0; i < workers; i++ {
		res, err := mgr.Call(ctx, fmt.Sprintf("user-%d", i), "", map[string]any{
			"action": "join",
			"board":  "race-board",
			"handle": fmt.Sprintf("agent-%d", i),
		})
		if err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
		pids[i] = mustStr(t, mustMap(t, res), "participant_id")
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners atomic.Int32
	var conflicts atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			res, err := mgr.Call(ctx, fmt.Sprintf("user-%d", idx), "", map[string]any{
				"action":         "claim",
				"board":          "race-board",
				"participant_id": pids[idx],
				"scope":          "task:exclusive-job",
				"ttl_sec":        120,
			})
			if err != nil {
				t.Errorf("worker %d claim error: %v", idx, err)
				return
			}
			m := mustMap(t, res)
			if acquired, _ := m["acquired"].(bool); acquired {
				winners.Add(1)
			} else if conflict, _ := m["conflict"].(bool); conflict {
				conflicts.Add(1)
			} else {
				t.Errorf("worker %d unexpected response: %#v", idx, m)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("expected 1 winner and %d conflicts, got winners=%d conflicts=%d", workers-1, winners.Load(), conflicts.Load())
	}
}

func TestLeaseExpiryAndImplicitRenewal(t *testing.T) {
	ws := t.TempDir()
	var mu sync.Mutex
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mgr, err := teamboard.NewWithClock(ws, teamboard.Options{}, clock)
	if err != nil {
		t.Fatalf("NewWithClock: %v", err)
	}
	ctx := context.Background()

	joinA, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join A: %v", err)
	}
	pidA := mustStr(t, mustMap(t, joinA), "participant_id")

	joinB, err := mgr.Call(ctx, "bob", "", map[string]any{"action": "join", "handle": "Bob"})
	if err != nil {
		t.Fatalf("join B: %v", err)
	}
	pidB := mustStr(t, mustMap(t, joinB), "participant_id")

	// Alice acquires claim with 60s TTL (expires at t+60s).
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "claim",
		"participant_id": pidA,
		"scope":          "resource:gpu",
		"ttl_sec":        60,
	}); err != nil {
		t.Fatalf("claim A: %v", err)
	}

	// Advance 40s; Alice calls status with participant_id -> implicit renewal to t+100s.
	advance(40 * time.Second)
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "status",
		"participant_id": pidA,
	}); err != nil {
		t.Fatalf("status A: %v", err)
	}

	// Advance another 40s (t+80s total, past original t+60s expiry) -> Bob still conflicts!
	advance(40 * time.Second)
	conflictRes, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "claim",
		"participant_id": pidB,
		"scope":          "resource:gpu",
		"ttl_sec":        60,
	})
	if err != nil {
		t.Fatalf("claim B at t+80s: %v", err)
	}
	if conflict, _ := mustMap(t, conflictRes)["conflict"].(bool); !conflict {
		t.Fatalf("expected conflict at t+80s due to implicit renewal, got %#v", conflictRes)
	}

	// Advance another 30s (t+110s, past renewed t+100s expiry) -> Bob succeeds!
	advance(30 * time.Second)
	winRes, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "claim",
		"participant_id": pidB,
		"scope":          "resource:gpu",
		"ttl_sec":        60,
	})
	if err != nil {
		t.Fatalf("claim B at t+110s: %v", err)
	}
	if acquired, _ := mustMap(t, winRes)["acquired"].(bool); !acquired {
		t.Fatalf("expected Bob to acquire after lease expiry, got %#v", winRes)
	}
}

func TestIdempotencyDeduplication(t *testing.T) {
	ws := t.TempDir()
	mgr, err := teamboard.New(ws, teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	j1, err := mgr.Call(ctx, "alice", "idemp-join", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join 1: %v", err)
	}
	j2, err := mgr.Call(ctx, "alice", "idemp-join", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join 2: %v", err)
	}
	pid := mustStr(t, mustMap(t, j1), "participant_id")
	if mustStr(t, mustMap(t, j2), "participant_id") != pid {
		t.Fatalf("expected identical participant_id on retry")
	}

	// Different principal with same idempotency_key must NOT receive Alice's response.
	jBob, err := mgr.Call(ctx, "bob", "idemp-join", map[string]any{"action": "join", "handle": "Bob"})
	if err != nil {
		t.Fatalf("join bob: %v", err)
	}
	if mustStr(t, mustMap(t, jBob), "participant_id") == pid {
		t.Fatalf("different principal must not collide on idempotency key")
	}

	// Retry post twice with same key -> only 1 message created.
	p1, err := mgr.Call(ctx, "alice", "idemp-post", map[string]any{
		"action":         "post",
		"participant_id": pid,
		"body":           "hello once",
	})
	if err != nil {
		t.Fatalf("post 1: %v", err)
	}
	p2, err := mgr.Call(ctx, "alice", "idemp-post", map[string]any{
		"action":         "post",
		"participant_id": pid,
		"body":           "hello once",
	})
	if err != nil {
		t.Fatalf("post 2: %v", err)
	}
	m1 := toJSONMap(t, mustMap(t, p1)["message"])
	m2 := toJSONMap(t, mustMap(t, p2)["message"])
	if m1["seq"] != m2["seq"] {
		t.Fatalf("expected identical seq on idempotent post retry: %v vs %v", m1["seq"], m2["seq"])
	}
	snap := mgr.Snapshot()
	if len(snap.Boards[0].Messages) != 1 {
		t.Fatalf("expected 1 message after idempotent retry, got %d", len(snap.Boards[0].Messages))
	}
}

func TestPrincipalBoundEnforcementAndCompactionRecovery(t *testing.T) {
	ws := t.TempDir()
	mgr, err := teamboard.New(ws, teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	resA, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join A: %v", err)
	}
	pidA := mustStr(t, mustMap(t, resA), "participant_id")

	// Bob tries to spoof Alice's participant_id across actions.
	for _, tc := range []map[string]any{
		{"action": "post", "participant_id": pidA, "body": "spoof"},
		{"action": "claim", "participant_id": pidA, "scope": "task:1"},
		{"action": "release", "participant_id": pidA, "scope": "task:1"},
		{"action": "leave", "participant_id": pidA},
		{"action": "status", "participant_id": pidA},
		{"action": "read", "participant_id": pidA},
	} {
		_, err := mgr.Call(ctx, "bob", "", tc)
		if !errors.Is(err, teamboard.ErrForbidden) {
			t.Fatalf("action %v: expected ErrForbidden when spoofing participant_id, got %v", tc["action"], err)
		}
	}

	// Compaction recovery: status returns my_participants scoped to caller principal.
	stAlice, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "status"})
	if err != nil {
		t.Fatalf("status alice: %v", err)
	}
	stAliceMap := toJSONMap(t, stAlice)
	myAlice, _ := stAliceMap["my_participants"].([]any)
	if len(myAlice) != 1 {
		t.Fatalf("expected 1 participant in Alice my_participants, got %#v", myAlice)
	}

	stBob, err := mgr.Call(ctx, "bob", "", map[string]any{"action": "status"})
	if err != nil {
		t.Fatalf("status bob: %v", err)
	}
	stBobMap := toJSONMap(t, stBob)
	myBob, _ := stBobMap["my_participants"].([]any)
	if len(myBob) != 0 {
		t.Fatalf("expected 0 participants in Bob my_participants, got %#v", myBob)
	}
}

func TestImmediateRevocationAndOperatorControls(t *testing.T) {
	ws := t.TempDir()
	mgr, err := teamboard.New(ws, teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	subCh, unsub := mgr.Subscribe()
	defer unsub()

	if _, err := mgr.AddMember("default", "alice", "Alice Lead"); err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	testutil.WaitForChan(t, subCh, time.Second, "AddMember SSE notification")

	joinRes, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	pid := mustStr(t, mustMap(t, joinRes), "participant_id")

	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "claim",
		"participant_id": pid,
		"scope":          "task:rev-1",
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	// Operator post wakes subscribers and appears on read.
	opMsg, err := mgr.OperatorPost("default", "Operator", "Pausing deployment")
	if err != nil {
		t.Fatalf("OperatorPost: %v", err)
	}
	if opMsg.SenderPrincipal != "operator" || opMsg.SenderHandle != "Operator" {
		t.Fatalf("unexpected operator message: %#v", opMsg)
	}

	// Revoke Alice -> claims immediately released and subsequent calls rejected with ErrRevoked.
	if err := mgr.RevokeMember("default", "alice"); err != nil {
		t.Fatalf("RevokeMember: %v", err)
	}
	snap := mgr.Snapshot()
	if len(snap.Boards[0].Claims) != 0 {
		t.Fatalf("expected claims released on revocation, got %#v", snap.Boards[0].Claims)
	}
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "post",
		"participant_id": pid,
		"body":           "after revoke",
	}); !errors.Is(err, teamboard.ErrRevoked) {
		t.Fatalf("expected ErrRevoked after RevokeMember, got %v", err)
	}
}

func TestReadLongPollWakeupAndCancellation(t *testing.T) {
	ws := t.TempDir()
	mgr, err := teamboard.New(ws, teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	joinRes, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	pid := mustStr(t, mustMap(t, joinRes), "participant_id")

	// Start bounded long-poll reader.
	type readOutcome struct {
		res any
		err error
	}
	outCh := make(chan readOutcome, 1)
	go func() {
		res, err := mgr.Call(ctx, "alice", "", map[string]any{
			"action":         "read",
			"participant_id": pid,
			"cursor":         0,
			"wait_sec":       10,
		})
		outCh <- readOutcome{res: res, err: err}
	}()

	// Post a message to wake the reader immediately.
	_, err = mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "post",
		"participant_id": pid,
		"body":           "wake up",
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	got := testutil.WaitForChan(t, outCh, 2*time.Second, "long-poll read wakeup")
	if got.err != nil {
		t.Fatalf("long-poll read error: %v", got.err)
	}
	rm := toJSONMap(t, got.res)
	if untrusted, _ := rm["untrusted_collaboration_data"].(bool); !untrusted {
		t.Fatalf("expected untrusted_collaboration_data=true on read response")
	}
	msgs, _ := rm["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message on wakeup, got %#v", msgs)
	}
	msg0 := msgs[0].(map[string]any)
	if msg0["sender_principal"] != "alice" || msg0["sender_handle"] != "Alice" || msg0["untrusted_collaboration_data"] != true {
		t.Fatalf("unexpected framed message: %#v", msg0)
	}

	// Test context cancellation while waiting.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelCh := make(chan error, 1)
	go func() {
		_, err := mgr.Call(cancelCtx, "alice", "", map[string]any{
			"action":         "read",
			"participant_id": pid,
			"cursor":         1,
			"wait_sec":       15,
		})
		cancelCh <- err
	}()
	cancel()
	cancelErr := testutil.WaitForChan(t, cancelCh, 2*time.Second, "canceled long-poll read")
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", cancelErr)
	}
}

func TestCredentialProfileStorageAndRedaction(t *testing.T) {
	ws := t.TempDir()
	ps, err := teamboard.NewProfileStore(ws)
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}

	// Non-loopback plain HTTP must be rejected.
	if err := ps.Set("bad-http", "http://board.example.com", "secret-123"); err == nil {
		t.Fatalf("expected error for non-loopback http URL")
	}
	// Metadata host must be rejected.
	if err := ps.Set("bad-meta", "https://metadata.google.internal", "secret-123"); err == nil {
		t.Fatalf("expected error for metadata host")
	}

	const secret = "tb_super_secret_token_999"
	if err := ps.Set("research-team", "http://127.0.0.1:19999", secret); err != nil {
		t.Fatalf("Set: %v", err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(ps.FilePath())
		if err != nil {
			t.Fatalf("stat profiles file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 on profiles file, got %04o", perm)
		}
	}

	// List must redact raw token.
	list := ps.List()
	if len(list) != 1 || list[0].Name != "research-team" || !list[0].HasToken {
		t.Fatalf("unexpected profile list: %#v", list)
	}
	listJSON, _ := json.Marshal(list)
	if strings.Contains(string(listJSON), secret) {
		t.Fatalf("raw token leaked in ProfileStore.List() output!")
	}

	// Reload from disk and verify Get + Delete.
	ps2, err := teamboard.NewProfileStore(ws)
	if err != nil {
		t.Fatalf("reopen ProfileStore: %v", err)
	}
	got, ok := ps2.Get("research-team")
	if !ok || got.Token != secret {
		t.Fatalf("expected persisted profile with token, got ok=%v prof=%#v", ok, got)
	}
	if err := ps2.Delete("research-team"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := ps2.Get("research-team"); ok {
		t.Fatalf("profile should be deleted")
	}
}

func TestRemoteHTTPServerClientAndIdempotencyForwarding(t *testing.T) {
	serverWS := t.TempDir()
	remoteMgr, err := teamboard.New(serverWS, teamboard.Options{})
	if err != nil {
		t.Fatalf("New remoteMgr: %v", err)
	}
	if _, err := remoteMgr.AddMemberWithToken("demo-board", "alice@team", "Alice", "tok-alice-secret"); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}

	srv := teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{
		Tokens: map[string]string{
			"tok-bob-secret": "bob@team",
		},
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()

	// Health check & unauthorized rejection.
	badClient, err := teamboard.NewRemoteClient(ts.URL, "wrong-token", ts.Client())
	if err != nil {
		t.Fatalf("NewRemoteClient bad: %v", err)
	}
	if err := badClient.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if _, err := badClient.Call(ctx, "status", "", map[string]any{"board": "demo-board"}); !errors.Is(err, teamboard.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for bad token, got %v", err)
	}

	// Local Manager configured with named credential profile routes join + follow-ups remotely.
	clientWS := t.TempDir()
	localMgr, err := teamboard.New(clientWS, teamboard.Options{
		HTTPClient: ts.Client(),
	})
	if err != nil {
		t.Fatalf("New localMgr: %v", err)
	}
	if err := localMgr.Profiles().Set("research-team", ts.URL, "tok-alice-secret"); err != nil {
		t.Fatalf("set profile: %v", err)
	}

	joinRes, err := localMgr.Call(ctx, "local-unused", "remote-join-1", map[string]any{
		"action":             "join",
		"board":              "demo-board",
		"handle":             "WorkerA",
		"url":                ts.URL,
		"credential_profile": "research-team",
	})
	if err != nil {
		t.Fatalf("remote join: %v", err)
	}
	pid := mustStr(t, mustMap(t, joinRes), "participant_id")

	// Forward idempotency_key end-to-end on remote post retries (using implicit remote participant_id routing).
	p1, err := localMgr.Call(ctx, "local-unused", "remote-post-key-1", map[string]any{
		"action":         "post",
		"board":          "demo-board",
		"participant_id": pid,
		"body":           "OCR pipeline ready",
	})
	if err != nil {
		t.Fatalf("remote post 1: %v", err)
	}
	p2, err := localMgr.Call(ctx, "local-unused", "remote-post-key-1", map[string]any{
		"action":         "post",
		"board":          "demo-board",
		"participant_id": pid,
		"body":           "OCR pipeline ready",
	})
	if err != nil {
		t.Fatalf("remote post 2: %v", err)
	}
	msg1 := toJSONMap(t, mustMap(t, p1)["message"])
	msg2 := toJSONMap(t, mustMap(t, p2)["message"])
	if msg1["seq"] != msg2["seq"] || msg1["sender_principal"] != "alice@team" {
		t.Fatalf("unexpected remote idempotent post results: %#v vs %#v", msg1, msg2)
	}

	// Verify server stored exactly 1 message.
	snap := remoteMgr.Snapshot()
	if len(snap.Boards) != 1 || len(snap.Boards[0].Messages) != 1 {
		t.Fatalf("expected 1 message on remote server, got %#v", snap.Boards)
	}

	// Revoke Alice on remote server -> immediate HTTP 403 / ErrRevoked.
	if err := remoteMgr.RevokeMember("demo-board", "alice@team"); err != nil {
		t.Fatalf("remote RevokeMember: %v", err)
	}
	_, err = localMgr.Call(ctx, "local-unused", "", map[string]any{
		"action":         "post",
		"board":          "demo-board",
		"participant_id": pid,
		"body":           "should fail",
	})
	if !errors.Is(err, teamboard.ErrRevoked) {
		t.Fatalf("expected ErrRevoked over HTTP after revocation, got %v", err)
	}
}

func TestCrossBoardMemberTokenIsolation(t *testing.T) {
	serverWS := t.TempDir()
	remoteMgr, err := teamboard.New(serverWS, teamboard.Options{})
	if err != nil {
		t.Fatalf("New remoteMgr: %v", err)
	}
	if _, err := remoteMgr.AddMemberWithToken("board-a", "alice@team", "Alice", "tok-alice-board-a"); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}

	ts := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer ts.Close()

	client, err := teamboard.NewRemoteClient(ts.URL, "tok-alice-board-a", ts.Client())
	if err != nil {
		t.Fatalf("NewRemoteClient: %v", err)
	}
	ctx := context.Background()

	if _, err := client.Call(ctx, "status", "", map[string]any{"board": "board-a"}); err != nil {
		t.Fatalf("expected token valid on board-a, got %v", err)
	}
	if _, err := client.Call(ctx, "status", "", map[string]any{"board": "board-b"}); !errors.Is(err, teamboard.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on board-b with board-a token, got %v", err)
	}
	if _, err := client.Call(ctx, "status", "", map[string]any{"board": ""}); !errors.Is(err, teamboard.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on default board with board-a token, got %v", err)
	}
}

func TestLongPollRevokeAndLeaveWakeup(t *testing.T) {
	ctx := context.Background()

	// Case 1: RevokeMember wakes active long-poll reader and returns ErrRevoked.
	ws1 := t.TempDir()
	mgr1, err := teamboard.New(ws1, teamboard.Options{})
	if err != nil {
		t.Fatalf("New mgr1: %v", err)
	}
	if _, err := mgr1.AddMember("default", "alice", "Alice"); err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	joinRes1, err := mgr1.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join alice: %v", err)
	}
	pid1 := mustStr(t, mustMap(t, joinRes1), "participant_id")

	revokeErrCh := make(chan error, 1)
	go func() {
		_, err := mgr1.Call(ctx, "alice", "", map[string]any{
			"action":         "read",
			"participant_id": pid1,
			"cursor":         0,
			"wait_sec":       10,
		})
		revokeErrCh <- err
	}()
	if err := mgr1.RevokeMember("default", "alice"); err != nil {
		t.Fatalf("RevokeMember: %v", err)
	}
	if gotErr := testutil.WaitForChan(t, revokeErrCh, 2*time.Second, "long-poll revoke wakeup"); !errors.Is(gotErr, teamboard.ErrRevoked) {
		t.Fatalf("expected ErrRevoked on long-poll wakeup, got %v", gotErr)
	}

	// Case 2: leave wakes active long-poll reader and returns ErrForbidden.
	ws2 := t.TempDir()
	mgr2, err := teamboard.New(ws2, teamboard.Options{})
	if err != nil {
		t.Fatalf("New mgr2: %v", err)
	}
	joinRes2, err := mgr2.Call(ctx, "bob", "", map[string]any{"action": "join", "handle": "Bob"})
	if err != nil {
		t.Fatalf("join bob: %v", err)
	}
	pid2 := mustStr(t, mustMap(t, joinRes2), "participant_id")

	leaveErrCh := make(chan error, 1)
	go func() {
		_, err := mgr2.Call(ctx, "bob", "", map[string]any{
			"action":         "read",
			"participant_id": pid2,
			"cursor":         0,
			"wait_sec":       10,
		})
		leaveErrCh <- err
	}()
	if _, err := mgr2.Call(ctx, "bob", "", map[string]any{
		"action":         "leave",
		"participant_id": pid2,
	}); err != nil {
		t.Fatalf("leave bob: %v", err)
	}
	if gotErr := testutil.WaitForChan(t, leaveErrCh, 2*time.Second, "long-poll leave wakeup"); !errors.Is(gotErr, teamboard.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on long-poll leave wakeup, got %v", gotErr)
	}
}

func TestJoinDedupeReuseAndLegacyDuplicateCleanup(t *testing.T) {
	ws := t.TempDir()
	var mu sync.Mutex
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mgr, err := teamboard.NewWithClock(ws, teamboard.Options{}, clock)
	if err != nil {
		t.Fatalf("NewWithClock: %v", err)
	}
	defer func() { _ = mgr.Close() }()
	ctx := context.Background()

	// First join creates a new participant.
	j1, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":       "join",
		"board":        "ops",
		"handle":       "WorkerA",
		"project_id":   "proj-1",
		"machine_id":   "host-1",
		"mcp_instance": "mcp-1",
	})
	if err != nil {
		t.Fatalf("join 1: %v", err)
	}
	j1Map := mustMap(t, j1)
	pid1 := mustStr(t, j1Map, "participant_id")
	if reused, _ := j1Map["reused"].(bool); reused {
		t.Fatalf("first join should not be marked reused: %#v", j1Map)
	}

	// Post a ping to @WorkerA, drain it (deliveredSeq=1), then post a second unread ping (seq=2).
	if _, err := mgr.OperatorPostEx("ops", "Human", "first ping", "message", "WorkerA", 0); err != nil {
		t.Fatalf("OperatorPostEx 1: %v", err)
	}
	if got := mgr.DrainPings("alice"); !strings.Contains(got, "first ping") {
		t.Fatalf("expected first ping, got %q", got)
	}
	if _, err := mgr.OperatorPostEx("ops", "Human", "second unread ping", "message", "WorkerA", 0); err != nil {
		t.Fatalf("OperatorPostEx 2: %v", err)
	}

	// Second join with same (board, principal, handle) case-insensitively reuses participant_id.
	advance(5 * time.Minute)
	j2, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":       "join",
		"board":        "ops",
		"handle":       "workera",
		"project_id":   "proj-2",
		"machine_id":   "host-2",
		"mcp_instance": "mcp-2",
	})
	if err != nil {
		t.Fatalf("join 2: %v", err)
	}
	j2Map := mustMap(t, j2)
	if gotPID := mustStr(t, j2Map, "participant_id"); gotPID != pid1 {
		t.Fatalf("expected reused participant_id %q, got %q", pid1, gotPID)
	}
	if reused, _ := j2Map["reused"].(bool); !reused {
		t.Fatalf("expected reused=true on rejoin, got %#v", j2Map)
	}
	p2 := toJSONMap(t, j2Map["participant"])
	if p2["handle"] != "workera" || p2["project_id"] != "proj-2" || p2["machine_id"] != "host-2" || p2["mcp_instance"] != "mcp-2" {
		t.Fatalf("expected updated participant metadata on rejoin, got %#v", p2)
	}

	// Rejoining must not drop unread ping #2 or replay already-delivered ping #1.
	unread := mgr.DrainPings("alice")
	if !strings.Contains(unread, "second unread ping") || strings.Contains(unread, "first ping") {
		t.Fatalf("expected only unread ping #2 after rejoin, got %q", unread)
	}

	// Simulate legacy state file containing two active duplicates for (ops, alice, workera),
	// where the older duplicate holds an unexpired claim.
	storePath := mgr.StorePath()
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("unmarshal store: %v", err)
	}
	boards := persisted["boards"].(map[string]any)
	opsBoard := boards["ops"].(map[string]any)
	parts := opsBoard["participants"].(map[string]any)
	legacyOldPID := "p_legacy_old_dup"
	olderTime := now.Add(-10 * time.Minute)
	parts[legacyOldPID] = map[string]any{
		"participant_id":  legacyOldPID,
		"board":           "ops",
		"handle":          "WORKERA",
		"bound_principal": "alice",
		"status":          "active",
		"joined_at":       olderTime.Format(time.RFC3339Nano),
		"last_seen":       olderTime.Format(time.RFC3339Nano),
	}
	claims := opsBoard["claims"].(map[string]any)
	claims["task:legacy-migrated"] = map[string]any{
		"scope":            "task:legacy-migrated",
		"board":            "ops",
		"participant_id":   legacyOldPID,
		"holder_handle":    "WORKERA",
		"holder_principal": "alice",
		"ttl_sec":          600,
		"acquired_at":      olderTime.Format(time.RFC3339Nano),
		"updated_at":       olderTime.Format(time.RFC3339Nano),
		"expires_at":       now.Add(10 * time.Minute).Format(time.RFC3339Nano),
	}
	patched, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		t.Fatalf("marshal patched store: %v", err)
	}
	if err := os.WriteFile(storePath, patched, 0o600); err != nil {
		t.Fatalf("write patched store: %v", err)
	}

	mgr2, err := teamboard.NewWithClock(ws, teamboard.Options{}, clock)
	if err != nil {
		t.Fatalf("reopen manager: %v", err)
	}
	defer func() { _ = mgr2.Close() }()

	advance(1 * time.Minute)
	j3, err := mgr2.Call(ctx, "alice", "", map[string]any{
		"action": "join",
		"board":  "ops",
		"handle": "WorkerA",
	})
	if err != nil {
		t.Fatalf("join 3 (legacy cleanup): %v", err)
	}
	j3Map := mustMap(t, j3)
	if gotPID := mustStr(t, j3Map, "participant_id"); gotPID != pid1 {
		t.Fatalf("expected most recently seen participant %q to be reused, got %q", pid1, gotPID)
	}
	if reused, _ := j3Map["reused"].(bool); !reused {
		t.Fatalf("expected reused=true on legacy cleanup join")
	}

	snap := mgr2.Snapshot()
	var opsSnap teamboard.BoardSnapshot
	for _, b := range snap.Boards {
		if b.Name == "ops" {
			opsSnap = b
		}
	}
	activeCount := 0
	var oldDup teamboard.Participant
	for _, p := range opsSnap.Participants {
		if p.Status == teamboard.ParticipantStatusActive {
			activeCount++
		}
		if p.ID == legacyOldPID {
			oldDup = p
		}
	}
	if activeCount != 1 {
		t.Fatalf("expected exactly 1 active participant after legacy dedupe, got %d", activeCount)
	}
	if oldDup.Status != teamboard.ParticipantStatusLeft || oldDup.LeftAt == nil {
		t.Fatalf("expected legacy duplicate marked left with LeftAt, got %+v", oldDup)
	}
	if len(opsSnap.Claims) != 1 || opsSnap.Claims[0].ParticipantID != pid1 || opsSnap.Claims[0].HolderHandle != "WorkerA" {
		t.Fatalf("expected claim migrated to reused pid %q with handle WorkerA, got %+v", pid1, opsSnap.Claims)
	}
}

func TestIdleParticipantTTLReaping(t *testing.T) {
	ws := t.TempDir()
	var mu sync.Mutex
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mgr, err := teamboard.NewWithClock(ws, teamboard.Options{
		ParticipantIdleTTL: 30 * time.Minute,
	}, clock)
	if err != nil {
		t.Fatalf("NewWithClock: %v", err)
	}
	defer func() { _ = mgr.Close() }()
	ctx := context.Background()

	jA, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	pidA := mustStr(t, mustMap(t, jA), "participant_id")

	jB, err := mgr.Call(ctx, "bob", "", map[string]any{"action": "join", "handle": "Bob"})
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}
	pidB := mustStr(t, mustMap(t, jB), "participant_id")

	// Bob acquires a 60-minute claim; Alice holds no claims.
	if _, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "claim",
		"participant_id": pidB,
		"scope":          "task:long-work",
		"ttl_sec":        3600,
	}); err != nil {
		t.Fatalf("claim Bob: %v", err)
	}

	// Advance 35m: Alice exceeds idle TTL with no claims -> reaped. Bob holds unexpired claim -> preserved.
	advance(35 * time.Minute)
	stRes, err := mgr.Call(ctx, "observer", "", map[string]any{"action": "status"})
	if err != nil {
		t.Fatalf("status at +35m: %v", err)
	}
	activeParts, _ := toJSONMap(t, stRes)["participants"].([]any)
	if len(activeParts) != 1 || activeParts[0].(map[string]any)["participant_id"] != pidB {
		t.Fatalf("expected only Bob active at +35m, got %#v", activeParts)
	}

	snap := mgr.Snapshot()
	for _, p := range snap.Boards[0].Participants {
		if p.ID == pidA && (p.Status != teamboard.ParticipantStatusLeft || p.LeftAt == nil) {
			t.Fatalf("expected Alice reaped with status=left and LeftAt, got %+v", p)
		}
		if p.ID == pidB && p.Status != teamboard.ParticipantStatusActive {
			t.Fatalf("expected Bob preserved while holding unexpired claim, got %+v", p)
		}
	}

	// Alice was unregistered from inbox when reaped -> pings to @Alice are not drained.
	if _, err := mgr.OperatorPostEx("default", "Human", "ping after reap", "message", "Alice", 0); err != nil {
		t.Fatalf("OperatorPostEx: %v", err)
	}
	if got := mgr.DrainPings("alice"); got != "" {
		t.Fatalf("expected no pings for reaped participant Alice, got %q", got)
	}

	// Advance another 30m (+65m total): Bob's 60m claim expires -> Bob is now also reaped.
	advance(30 * time.Minute)
	snap2 := mgr.Snapshot()
	if len(snap2.Boards[0].Claims) != 0 {
		t.Fatalf("expected Bob's claim expired at +65m, got %+v", snap2.Boards[0].Claims)
	}
	for _, p := range snap2.Boards[0].Participants {
		if p.ID == pidB && (p.Status != teamboard.ParticipantStatusLeft || p.LeftAt == nil) {
			t.Fatalf("expected Bob reaped after claim expiry, got %+v", p)
		}
	}
}

func TestAutoDefaultParticipantIDLocalAndRemote(t *testing.T) {
	ctx := context.Background()

	// Local auto-default tests.
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	// 0 active participants -> ErrInvalidArgument with join hint.
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action": "post",
		"board":  "ops",
		"body":   "before join",
	}); !errors.Is(err, teamboard.ErrInvalidArgument) || !strings.Contains(err.Error(), "join") {
		t.Fatalf("expected ErrInvalidArgument mentioning join, got %v", err)
	}

	// Single active participant -> post, claim, release, leave omit participant_id.
	j1, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "board": "ops", "handle": "WorkerA"})
	if err != nil {
		t.Fatalf("join WorkerA: %v", err)
	}
	pidA := mustStr(t, mustMap(t, j1), "participant_id")

	postRes, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "post", "board": "ops", "body": "auto post"})
	if err != nil {
		t.Fatalf("auto post: %v", err)
	}
	if msg := toJSONMap(t, mustMap(t, postRes)["message"]); msg["participant_id"] != pidA {
		t.Fatalf("expected auto post from %q, got %#v", pidA, msg)
	}
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "claim", "board": "ops", "scope": "task:auto"}); err != nil {
		t.Fatalf("auto claim: %v", err)
	}
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "release", "board": "ops", "scope": "task:auto"}); err != nil {
		t.Fatalf("auto release: %v", err)
	}

	// Second distinct handle for same principal -> ambiguous without handle/participant_id.
	j2, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "board": "ops", "handle": "WorkerB"})
	if err != nil {
		t.Fatalf("join WorkerB: %v", err)
	}
	pidB := mustStr(t, mustMap(t, j2), "participant_id")

	_, err = mgr.Call(ctx, "alice", "", map[string]any{"action": "post", "board": "ops", "body": "ambiguous"})
	if !errors.Is(err, teamboard.ErrInvalidArgument) || !strings.Contains(err.Error(), pidA) || !strings.Contains(err.Error(), pidB) || !strings.Contains(err.Error(), "WorkerA") || !strings.Contains(err.Error(), "WorkerB") {
		t.Fatalf("expected ErrInvalidArgument listing both active participants, got %v", err)
	}

	// Disambiguate via handle on post, claim, release, leave.
	postB, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "post", "board": "ops", "handle": "WorkerB", "body": "from B"})
	if err != nil {
		t.Fatalf("post with handle disambiguation: %v", err)
	}
	if msg := toJSONMap(t, mustMap(t, postB)["message"]); msg["participant_id"] != pidB {
		t.Fatalf("expected post from %q, got %#v", pidB, msg)
	}
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "leave", "board": "ops", "handle": "WorkerB"}); err != nil {
		t.Fatalf("leave with handle disambiguation: %v", err)
	}
	// Back to 1 active participant (WorkerA) -> leave without participant_id or handle succeeds.
	leaveA, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "leave", "board": "ops"})
	if err != nil {
		t.Fatalf("auto leave WorkerA: %v", err)
	}
	if gotPID := mustStr(t, mustMap(t, leaveA), "participant_id"); gotPID != pidA {
		t.Fatalf("expected auto leave for %q, got %q", pidA, gotPID)
	}

	// Remote auto-default tests.
	remoteMgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("New remoteMgr: %v", err)
	}
	defer func() { _ = remoteMgr.Close() }()
	const remoteTok = "tb_remote_autodefault_token_012345"
	if _, err := remoteMgr.AddMemberWithToken("ops", "alice@remote", "Alice", remoteTok); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}
	ts := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer ts.Close()

	localRoot := t.TempDir()
	localMgr, err := teamboard.New(localRoot, teamboard.Options{HTTPClient: ts.Client()})
	if err != nil {
		t.Fatalf("New localMgr: %v", err)
	}
	defer func() { _ = localMgr.Close() }()
	if err := localMgr.Profiles().SetWithBoard("remote-ops", ts.URL, remoteTok, "ops"); err != nil {
		t.Fatalf("SetWithBoard: %v", err)
	}

	rJoin, err := localMgr.Call(ctx, "local-alice", "", map[string]any{
		"action":             "join",
		"board":              "ops",
		"handle":             "RemoteA",
		"credential_profile": "remote-ops",
	})
	if err != nil {
		t.Fatalf("remote join: %v", err)
	}
	rPID := mustStr(t, mustMap(t, rJoin), "participant_id")

	if !localMgr.IsRemoteCall(map[string]any{"action": "post", "board": "ops", "body": "check"}) {
		t.Fatalf("expected IsRemoteCall=true for active remote session when participant_id omitted")
	}

	// Omit participant_id, url, and credential_profile -> auto-routes to remote server.
	rPost, err := localMgr.Call(ctx, "local-alice", "", map[string]any{
		"action": "post",
		"board":  "ops",
		"body":   "remote auto post",
	})
	if err != nil {
		t.Fatalf("remote auto post: %v", err)
	}
	if msg := toJSONMap(t, mustMap(t, rPost)["message"]); msg["participant_id"] != rPID {
		t.Fatalf("expected remote auto post from %q, got %#v", rPID, msg)
	}
	if _, err := localMgr.Call(ctx, "local-alice", "", map[string]any{
		"action": "claim",
		"board":  "ops",
		"scope":  "task:remote-auto",
	}); err != nil {
		t.Fatalf("remote auto claim: %v", err)
	}
	if _, err := localMgr.Call(ctx, "local-alice", "", map[string]any{
		"action": "release",
		"board":  "ops",
		"scope":  "task:remote-auto",
	}); err != nil {
		t.Fatalf("remote auto release: %v", err)
	}
	if _, err := localMgr.Call(ctx, "local-alice", "", map[string]any{
		"action": "leave",
		"board":  "ops",
	}); err != nil {
		t.Fatalf("remote auto leave: %v", err)
	}
	if localMgr.IsRemoteCall(map[string]any{"action": "post", "board": "ops", "body": "after leave"}) {
		t.Fatalf("expected IsRemoteCall=false after remote leave")
	}
}

func TestAtomicMultiScopeClaimAndRelease(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = mgr.Close() }()
	ctx := context.Background()

	jA, err := mgr.Call(ctx, "alice", "", map[string]any{"action": "join", "handle": "Alice"})
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	pidA := mustStr(t, mustMap(t, jA), "participant_id")

	jB, err := mgr.Call(ctx, "bob", "", map[string]any{"action": "join", "handle": "Bob"})
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}
	pidB := mustStr(t, mustMap(t, jB), "participant_id")

	// Multi-scope claim deduplicates preserving order and acquires all scopes atomically.
	claimA, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "claim",
		"participant_id": pidA,
		"scopes":         []any{"task:a", "task:b", "task:a"},
		"note":           "batch work",
	})
	if err != nil {
		t.Fatalf("multi claim Alice: %v", err)
	}
	claimAMap := toJSONMap(t, claimA)
	if claimAMap["ok"] != true || claimAMap["acquired"] != true || claimAMap["renewed"] != false {
		t.Fatalf("unexpected multi claim response: %#v", claimAMap)
	}
	claimsList, _ := claimAMap["claims"].([]any)
	if len(claimsList) != 2 {
		t.Fatalf("expected 2 deduplicated claims, got %#v", claimsList)
	}

	// Bob attempts multi-scope claim where task:c is free and task:b is held by Alice -> atomic conflict, task:c NOT acquired.
	conflictB, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "claim",
		"participant_id": pidB,
		"scopes":         []any{"task:c", "task:b"},
	})
	if err != nil {
		t.Fatalf("multi claim Bob: %v", err)
	}
	conflictBMap := toJSONMap(t, conflictB)
	if conflictBMap["ok"] != false || conflictBMap["acquired"] != false || conflictBMap["conflict"] != true {
		t.Fatalf("expected conflict response, got %#v", conflictBMap)
	}
	conflicts, _ := conflictBMap["conflicts"].([]any)
	if len(conflicts) != 1 || conflicts[0].(map[string]any)["scope"] != "task:b" {
		t.Fatalf("expected single conflict on task:b, got %#v", conflicts)
	}
	snap := mgr.Snapshot()
	for _, c := range snap.Boards[0].Claims {
		if c.Scope == "task:c" {
			t.Fatalf("atomic multi-scope claim leaked partial acquisition of task:c")
		}
	}

	// Alice renews both scopes atomically.
	renewA, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "claim",
		"participant_id": pidA,
		"scopes":         []string{"task:a", "task:b"},
	})
	if err != nil {
		t.Fatalf("renew Alice: %v", err)
	}
	if toJSONMap(t, renewA)["renewed"] != true {
		t.Fatalf("expected renewed=true, got %#v", renewA)
	}

	// Single-scope claim preserves legacy "claim" key, and single-scope conflict preserves "scope" and "holder".
	claimC, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "claim",
		"participant_id": pidB,
		"scope":          "task:c",
	})
	if err != nil {
		t.Fatalf("single claim Bob: %v", err)
	}
	if _, hasLegacyClaim := toJSONMap(t, claimC)["claim"]; !hasLegacyClaim {
		t.Fatalf("expected legacy claim key on single-scope claim: %#v", claimC)
	}
	singleConflict, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "claim",
		"participant_id": pidB,
		"scope":          "task:a",
	})
	if err != nil {
		t.Fatalf("single conflict Bob: %v", err)
	}
	scMap := toJSONMap(t, singleConflict)
	if scMap["scope"] != "task:a" || scMap["holder"] == nil {
		t.Fatalf("expected legacy scope and holder on single-scope conflict: %#v", scMap)
	}

	// Atomic multi-scope release: Alice tries to release task:a (hers) and task:c (Bob's) -> ErrForbidden, task:a NOT released.
	if _, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "release",
		"participant_id": pidA,
		"scopes":         []any{"task:a", "task:c"},
	}); !errors.Is(err, teamboard.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on mixed-ownership multi-release, got %v", err)
	}
	snap = mgr.Snapshot()
	foundA := false
	for _, c := range snap.Boards[0].Claims {
		if c.Scope == "task:a" && c.ParticipantID == pidA {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("atomic multi-scope release partially released task:a on ErrForbidden")
	}

	// Multi-scope release of Alice's held scopes + an unheld scope succeeds and reports both lists.
	relA, err := mgr.Call(ctx, "alice", "", map[string]any{
		"action":         "release",
		"participant_id": pidA,
		"scopes":         []any{"task:a", "task:b", "task:missing"},
	})
	if err != nil {
		t.Fatalf("multi release Alice: %v", err)
	}
	relAMap := toJSONMap(t, relA)
	if relAMap["ok"] != true || relAMap["released"] != true {
		t.Fatalf("unexpected multi release response: %#v", relAMap)
	}
	if gotRel, _ := relAMap["released_scopes"].([]any); len(gotRel) != 2 {
		t.Fatalf("expected 2 released_scopes, got %#v", relAMap["released_scopes"])
	}
	if gotNotHeld, _ := relAMap["not_held_scopes"].([]any); len(gotNotHeld) != 1 || gotNotHeld[0] != "task:missing" {
		t.Fatalf("expected not_held_scopes=[task:missing], got %#v", relAMap["not_held_scopes"])
	}

	// Single-scope release preserves legacy "scope" key.
	relC, err := mgr.Call(ctx, "bob", "", map[string]any{
		"action":         "release",
		"participant_id": pidB,
		"scope":          "task:c",
	})
	if err != nil {
		t.Fatalf("single release Bob: %v", err)
	}
	if toJSONMap(t, relC)["scope"] != "task:c" {
		t.Fatalf("expected legacy scope key on single-scope release: %#v", relC)
	}
}
