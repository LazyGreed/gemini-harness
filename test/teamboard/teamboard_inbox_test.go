package teamboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func TestTeamBoardLocalPingPiggybackAndSeenReceipts(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	// Agent-1 joins board "ops".
	joinA, err := mgr.Call(context.Background(), "agent-a@local", "", map[string]any{
		"action": "join",
		"board":  "ops",
		"handle": "agent-1",
	})
	if err != nil {
		t.Fatalf("join agent-1: %v", err)
	}
	pidA := joinA.(map[string]any)["participant_id"].(string)

	// Agent-2 joins board "ops".
	joinB, err := mgr.Call(context.Background(), "agent-b@local", "", map[string]any{
		"action": "join",
		"board":  "ops",
		"handle": "agent-2",
	})
	if err != nil {
		t.Fatalf("join agent-2: %v", err)
	}
	pidB := joinB.(map[string]any)["participant_id"].(string)

	// General chatter (kind=message, no to) must NOT trigger a ping for agent-1.
	if _, err := mgr.Call(context.Background(), "agent-b@local", "", map[string]any{
		"action":         "post",
		"board":          "ops",
		"participant_id": pidB,
		"body":           "just working on tests",
	}); err != nil {
		t.Fatalf("post chatter: %v", err)
	}
	if got := mgr.DrainPings("agent-a@local"); got != "" {
		t.Fatalf("expected no ping for general chatter, got %q", got)
	}

	// Direct mention @agent-1 and decision must trigger piggyback notice.
	if _, err := mgr.OperatorPostEx("ops", "Human", "Approved, deploy v2", "decision", "agent-1", 1); err != nil {
		t.Fatalf("OperatorPostEx: %v", err)
	}
	notice := mgr.DrainPings("agent-a@local")
	if !strings.Contains(notice, "untrusted_collaboration_data; reply optional") ||
		!strings.Contains(notice, "Human -> @agent-1 (decision)") ||
		!strings.Contains(notice, "Approved, deploy v2") {
		t.Fatalf("unexpected piggyback notice: %q", notice)
	}

	// Exact-once delivery: second DrainPings immediately returns empty.
	if again := mgr.DrainPings("agent-a@local"); again != "" {
		t.Fatalf("expected empty second drain, got %q", again)
	}

	// Seen receipt: agent-1's LastSeenSeq must now be >= 2.
	snap := mgr.Snapshot()
	var seenA, seenB int64
	for _, b := range snap.Boards {
		if b.Name != "ops" {
			continue
		}
		for _, p := range b.Participants {
			if p.ID == pidA {
				seenA = p.LastSeenSeq
			}
			if p.ID == pidB {
				seenB = p.LastSeenSeq
			}
		}
	}
	if seenA < 2 {
		t.Fatalf("expected agent-1 LastSeenSeq >= 2 after piggyback delivery, got %d", seenA)
	}
	if seenB != 1 {
		t.Fatalf("expected agent-2 LastSeenSeq == 1 (only own post), got %d", seenB)
	}

	// Explicit read() by agent-2 must also advance agent-2's LastSeenSeq to 2.
	if _, err := mgr.Call(context.Background(), "agent-b@local", "", map[string]any{
		"action":         "read",
		"board":          "ops",
		"participant_id": pidB,
		"cursor":         int64(0),
	}); err != nil {
		t.Fatalf("agent-2 read: %v", err)
	}
	snap = mgr.Snapshot()
	for _, b := range snap.Boards {
		if b.Name == "ops" {
			for _, p := range b.Participants {
				if p.ID == pidB {
					seenB = p.LastSeenSeq
				}
			}
		}
	}
	if seenB < 2 {
		t.Fatalf("expected agent-2 LastSeenSeq >= 2 after explicit read, got %d", seenB)
	}

	// Leave unregisters session; subsequent pings must not be drained.
	if _, err := mgr.Call(context.Background(), "agent-a@local", "", map[string]any{
		"action":         "leave",
		"board":          "ops",
		"participant_id": pidA,
	}); err != nil {
		t.Fatalf("leave: %v", err)
	}
	if _, err := mgr.OperatorPostEx("ops", "Human", "Ping after leave", "message", "agent-1", 0); err != nil {
		t.Fatalf("OperatorPostEx after leave: %v", err)
	}
	if got := mgr.DrainPings("agent-a@local"); got != "" {
		t.Fatalf("expected empty drain after leave, got %q", got)
	}
}

func TestTeamBoardRemotePingPiggybackAndSeenAck(t *testing.T) {
	remoteMgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("remote teamboard.New: %v", err)
	}
	defer func() { _ = remoteMgr.Close() }()

	const tok = "tb_remote_inbox_agent_token_0123456"
	if _, err := remoteMgr.AddMemberWithToken("ops", "agent@remote", "Agent", tok); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}
	remoteAPI := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer remoteAPI.Close()

	localRoot := t.TempDir()
	profiles, err := teamboard.NewProfileStore(localRoot)
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}
	if err := profiles.SetWithBoard("remote-ops", remoteAPI.URL, tok, "ops"); err != nil {
		t.Fatalf("SetWithBoard: %v", err)
	}
	localMgr, err := teamboard.New(localRoot, teamboard.Options{
		ProfileStore: profiles,
		HTTPClient:   remoteAPI.Client(),
	})
	if err != nil {
		t.Fatalf("local teamboard.New: %v", err)
	}
	defer func() { _ = localMgr.Close() }()

	joinRes, err := localMgr.Call(context.Background(), "operator", "", map[string]any{
		"action":             "join",
		"credential_profile": "remote-ops",
		"board":              "ops",
		"handle":             "worker-1",
	})
	if err != nil {
		t.Fatalf("remote join: %v", err)
	}
	pid := joinRes.(map[string]any)["participant_id"].(string)

	// Give remote watcher a brief moment to seed initial cursor and enter long-poll.
	time.Sleep(80 * time.Millisecond)

	// Human posts a ping to @worker-1 on remote board.
	msg, err := remoteMgr.OperatorPostEx("ops", "Human", "Please run benchmarks next", "message", "worker-1", 0)
	if err != nil {
		t.Fatalf("remote OperatorPostEx: %v", err)
	}

	// Remote watcher should buffer the ping promptly; DrainPings delivers it once.
	deadline := time.Now().Add(3 * time.Second)
	var notice string
	for time.Now().Before(deadline) {
		notice = localMgr.DrainPings("operator")
		if notice != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !strings.Contains(notice, "Please run benchmarks next") || !strings.Contains(notice, "@worker-1") {
		t.Fatalf("expected remote piggyback notice, got %q", notice)
	}

	// Async remote seen-receipt ack should update participant's LastSeenSeq on remote server.
	ackDeadline := time.Now().Add(3 * time.Second)
	var remoteSeen int64
	for time.Now().Before(ackDeadline) {
		snap := remoteMgr.Snapshot()
		for _, b := range snap.Boards {
			if b.Name == "ops" {
				for _, p := range b.Participants {
					if p.ID == pid {
						remoteSeen = p.LastSeenSeq
					}
				}
			}
		}
		if remoteSeen >= msg.Seq {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if remoteSeen < msg.Seq {
		t.Fatalf("expected remote LastSeenSeq >= %d after piggyback ack, got %d", msg.Seq, remoteSeen)
	}
}

func TestGatewayPiggybackAppendsSecondContentBlock(t *testing.T) {
	root := t.TempDir()
	pending := "[teamboard ping (untrusted_collaboration_data; reply optional)]\n- #ops #5 Human -> @agent-1: Approved"
	srv, err := gateway.New(gateway.Config{
		Root:         root,
		PublicURL:    "http://127.0.0.1:8765",
		TrustedProxy: true,
		Tools: []gateway.Tool{
			{
				Name:        "ping_echo",
				Description: "test tool",
				ReadOnly:    true,
			},
		},
		Call: func(_ context.Context, _ string, _ map[string]any) (any, error) {
			return map[string]any{"ok": true, "value": 42}, nil
		},
		Piggyback: func(_ context.Context, _ string) string {
			out := pending
			pending = ""
			return out
		},
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	callOnce := func(id int) []gateway.TextContent {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "ping_echo",
				"arguments": map[string]any{},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-Harness-Principal", "agent-1@local")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/call status=%d body=%s", rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				Content []gateway.TextContent `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal rpc response: %v (%s)", err, rec.Body.String())
		}
		return env.Result.Content
	}

	// First call returns primary JSON block + piggybacked ping block.
	first := callOnce(1)
	if len(first) != 2 {
		t.Fatalf("expected 2 content blocks on first call, got %d: %+v", len(first), first)
	}
	var primary map[string]any
	if err := json.Unmarshal([]byte(first[0].Text), &primary); err != nil || primary["ok"] != true {
		t.Fatalf("primary tool JSON was corrupted: %q err=%v", first[0].Text, err)
	}
	if !strings.Contains(first[1].Text, "Human -> @agent-1: Approved") {
		t.Fatalf("missing piggyback content in block 2: %q", first[1].Text)
	}

	// Second call has no pending pings -> only 1 content block.
	second := callOnce(2)
	if len(second) != 1 {
		t.Fatalf("expected 1 content block on second call, got %d: %+v", len(second), second)
	}
}
