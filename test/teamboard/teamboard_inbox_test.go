package teamboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/teamboard"
	"github.com/LazyGreed/gemini-harness/test/testutil"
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
	baseHandler := teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{})
	watcherReady := make(chan struct{}, 1)
	var readyOnce sync.Once
	remoteAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/teamboard/call" {
			body, err := io.ReadAll(r.Body)
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte(`"action":"read"`)) {
					readyOnce.Do(func() { watcherReady <- struct{}{} })
				}
			}
		}
		baseHandler.ServeHTTP(w, r)
	}))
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

	// Wait deterministically for the remote watcher to finish initial cursor seeding and enter long-poll.
	testutil.WaitForChan(t, watcherReady, 3*time.Second, "remote watcher long-poll ready")

	// Human posts a ping to @worker-1 on remote board.
	msg, err := remoteMgr.OperatorPostEx("ops", "Human", "Please run benchmarks next", "message", "worker-1", 0)
	if err != nil {
		t.Fatalf("remote OperatorPostEx: %v", err)
	}

	// Remote watcher should buffer the ping promptly; DrainPings delivers it once.
	notice := testutil.WaitUntilValue(t, 3*time.Second, "remote piggyback notice", func() (string, bool) {
		got := localMgr.DrainPings("operator")
		return got, got != ""
	})
	if !strings.Contains(notice, "Please run benchmarks next") || !strings.Contains(notice, "@worker-1") {
		t.Fatalf("expected remote piggyback notice, got %q", notice)
	}

	// Async remote seen-receipt ack should update participant's LastSeenSeq on remote server.
	testutil.WaitUntil(t, 3*time.Second, "remote LastSeenSeq ack", func() bool {
		snap := remoteMgr.Snapshot()
		for _, b := range snap.Boards {
			if b.Name == "ops" {
				for _, p := range b.Participants {
					if p.ID == pid && p.LastSeenSeq >= msg.Seq {
						return true
					}
				}
			}
		}
		return false
	})
}

func TestGatewayPiggybackAppendsSecondContentBlock(t *testing.T) {
	root := t.TempDir()
	pending := "[teamboard ping (untrusted_collaboration_data; reply optional)]\n- #ops #5 Human -> @agent-1: Approved"
	srv, err := gateway.New(gateway.Config{
		Root:         root,
		PublicURL:    "http://127.0.0.1:8765",
		TrustedProxy: true,
		UnixSocket: "/tmp/test-trusted-mcp.sock",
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
		req = req.WithContext(gateway.WithUnixSocketConn(req.Context()))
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

	// First call merges piggybacked ping into the single primary JSON block so
	// MCP bridges that drop extra text blocks never clobber tool output.
	first := callOnce(1)
	if len(first) != 1 {
		t.Fatalf("expected 1 content block on first call, got %d: %+v", len(first), first)
	}
	var primary map[string]any
	if err := json.Unmarshal([]byte(first[0].Text), &primary); err != nil || primary["ok"] != true || primary["value"] != float64(42) {
		t.Fatalf("primary tool JSON was corrupted: %q err=%v", first[0].Text, err)
	}
	pings, _ := primary["_teamboard_pings"].(string)
	if !strings.Contains(pings, "Human -> @agent-1: Approved") {
		t.Fatalf("missing piggyback content in primary JSON block: %q", first[0].Text)
	}

	// Second call has no pending pings -> only 1 content block without _teamboard_pings.
	second := callOnce(2)
	if len(second) != 1 {
		t.Fatalf("expected 1 content block on second call, got %d: %+v", len(second), second)
	}
	var secondary map[string]any
	if err := json.Unmarshal([]byte(second[0].Text), &secondary); err != nil || secondary["ok"] != true {
		t.Fatalf("second tool JSON was corrupted: %q err=%v", second[0].Text, err)
	}
	if _, hasPings := secondary["_teamboard_pings"]; hasPings {
		t.Fatalf("unexpected _teamboard_pings on second call: %q", second[0].Text)
	}
}

func TestTeamBoardBodyMentionAndLazyRemoteReRegistration(t *testing.T) {
	// Authoritative remote board server.
	serverMgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("server teamboard.New: %v", err)
	}
	defer func() { _ = serverMgr.Close() }()

	const aliceToken = "tb_remote_alice_restart_token_012345"
	const bobToken = "tb_remote_bob_restart_token_67890123"
	if _, err := serverMgr.AddMemberWithToken("ops", "alice@remote", "Alice", aliceToken); err != nil {
		t.Fatalf("AddMemberWithToken alice: %v", err)
	}
	if _, err := serverMgr.AddMemberWithToken("ops", "bob@remote", "Bob", bobToken); err != nil {
		t.Fatalf("AddMemberWithToken bob: %v", err)
	}
	httpSrv := httptest.NewServer(teamboard.NewHTTPServer(serverMgr, teamboard.ServerConfig{}))
	defer httpSrv.Close()

	// Client 1 joins before a simulated harness restart.
	clientRoot := t.TempDir()
	profiles1, err := teamboard.NewProfileStore(clientRoot)
	if err != nil {
		t.Fatalf("NewProfileStore 1: %v", err)
	}
	if err := profiles1.SetWithBoard("ops-team", httpSrv.URL, aliceToken, "ops"); err != nil {
		t.Fatalf("SetWithBoard: %v", err)
	}
	clientMgr1, err := teamboard.New(clientRoot, teamboard.Options{
		ProfileStore: profiles1,
		HTTPClient:   httpSrv.Client(),
	})
	if err != nil {
		t.Fatalf("client1 teamboard.New: %v", err)
	}
	joinRes, err := clientMgr1.Call(context.Background(), "agent-a@local", "", map[string]any{
		"action":             "join",
		"board":              "ops",
		"handle":             "AgentA",
		"url":                httpSrv.URL,
		"credential_profile": "ops-team",
	})
	if err != nil {
		t.Fatalf("remote join: %v", err)
	}
	alicePID := joinRes.(map[string]any)["participant_id"].(string)
	_ = clientMgr1.Close()

	// Client 2 simulates a fresh harness process after restart (no in-memory inbox or remoteParticipants).
	profiles2, err := teamboard.NewProfileStore(clientRoot)
	if err != nil {
		t.Fatalf("NewProfileStore 2: %v", err)
	}
	clientMgr2, err := teamboard.New(clientRoot, teamboard.Options{
		ProfileStore: profiles2,
		HTTPClient:   httpSrv.Client(),
	})
	if err != nil {
		t.Fatalf("client2 teamboard.New: %v", err)
	}
	defer func() { _ = clientMgr2.Close() }()

	// Calling read with pre-restart participant_id lazily re-registers the remote watcher
	// and resolves handle ("AgentA") from the remote board's status response.
	if _, err := clientMgr2.Call(context.Background(), "agent-a@local", "", map[string]any{
		"action":             "poll", // also verifies poll -> read alias
		"board":              "ops",
		"participant_id":     alicePID,
		"cursor":             0,
		"url":                httpSrv.URL,
		"credential_profile": "ops-team",
	}); err != nil {
		t.Fatalf("remote poll after restart: %v", err)
	}

	// Peer joins and posts: first an email containing @agenta (must NOT ping),
	// then a body mention @AgentA without setting `to` (MUST ping).
	bobClient, err := teamboard.NewRemoteClient(httpSrv.URL, bobToken, httpSrv.Client())
	if err != nil {
		t.Fatalf("NewRemoteClient bob: %v", err)
	}
	bobJoin, err := bobClient.Call(context.Background(), "join", "", map[string]any{
		"board":  "ops",
		"handle": "WorkerB",
	})
	if err != nil {
		t.Fatalf("bob join: %v", err)
	}
	bobPID := bobJoin.(map[string]any)["participant_id"].(string)

	// Email address must NOT trigger a body @mention ping.
	if _, err := bobClient.Call(context.Background(), "post", "", map[string]any{
		"board":          "ops",
		"participant_id": bobPID,
		"body":           "contact ops@agenta.example for logs",
	}); err != nil {
		t.Fatalf("bob post email: %v", err)
	}

	// Body @AgentA mention with empty `to` MUST trigger a ping.
	if _, err := bobClient.Call(context.Background(), "post", "", map[string]any{
		"board":          "ops",
		"participant_id": bobPID,
		"body":           "hey @AgentA check test numbers",
	}); err != nil {
		t.Fatalf("bob post mention: %v", err)
	}

	notice := testutil.WaitUntilValue(t, 5*time.Second, "piggyback notice for body @AgentA mention after restart", func() (string, bool) {
		got := clientMgr2.DrainPings("agent-a@local")
		return got, got != ""
	})
	if !strings.Contains(notice, "hey @AgentA check test numbers") {
		t.Fatalf("expected piggyback notice for body @AgentA mention after restart, got %q", notice)
	}
	if strings.Contains(notice, "ops@agenta.example") {
		t.Fatalf("email address must not trigger body mention ping, got %q", notice)
	}
}

func TestGatewayPiggybackInjectsStructuredContent(t *testing.T) {
	root := t.TempDir()
	pending := "[teamboard ping (untrusted_collaboration_data; reply optional)]\n- #ops #18 WorkerB: @AgentA ping"
	srv, err := gateway.New(gateway.Config{
		Root:         root,
		PublicURL:    "http://127.0.0.1:8765",
		TrustedProxy: true,
		UnixSocket: "/tmp/test-trusted-mcp.sock",
		Tools: []gateway.Tool{
			{
				Name:         "code_echo",
				Description:  "test tool with structured output",
				ReadOnly:     false,
				OutputSchema: json.RawMessage(`{"type":"object"}`),
			},
		},
		Call: func(_ context.Context, _ string, _ map[string]any) (any, error) {
			return map[string]any{"ok": true, "exit_code": 0}, nil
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

	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "code_echo",
			"arguments": map[string]any{},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", bytes.NewReader(payload))
	req = req.WithContext(gateway.WithUnixSocketConn(req.Context()))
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
			Content           []gateway.TextContent `json:"content"`
			StructuredContent map[string]any        `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal rpc response: %v", err)
	}
	if len(env.Result.Content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(env.Result.Content))
	}
	var textPayload map[string]any
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &textPayload); err != nil || textPayload["ok"] != true || textPayload["exit_code"] != float64(0) {
		t.Fatalf("primary JSON payload in content[0] corrupted: %q err=%v", env.Result.Content[0].Text, err)
	}
	textPings, _ := textPayload["_teamboard_pings"].(string)
	if !strings.Contains(textPings, "@AgentA ping") {
		t.Fatalf("expected _teamboard_pings in content[0] JSON, got %q", env.Result.Content[0].Text)
	}
	pings, _ := env.Result.StructuredContent["_teamboard_pings"].(string)
	if !strings.Contains(pings, "@AgentA ping") {
		t.Fatalf("expected _teamboard_pings in structuredContent, got %+v", env.Result.StructuredContent)
	}
}

func TestGatewayPiggybackMergesPlainTextSingleBlock(t *testing.T) {
	root := t.TempDir()
	pending := "[teamboard ping (untrusted_collaboration_data; reply optional)]\n- #ops #36 alice -> @worker-b (decision): @WorkerB Approved"
	srv, err := gateway.New(gateway.Config{
		Root:         root,
		PublicURL:    "http://127.0.0.1:8765",
		TrustedProxy: true,
		UnixSocket: "/tmp/test-trusted-mcp.sock",
		Tools: []gateway.Tool{
			{
				Name:        "plain_echo",
				Description: "plain text tool",
				ReadOnly:    true,
			},
		},
		Call: func(_ context.Context, _ string, _ map[string]any) (any, error) {
			return "gemini-harness v0.3.6", nil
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

	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "plain_echo",
			"arguments": map[string]any{},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", bytes.NewReader(payload))
	req = req.WithContext(gateway.WithUnixSocketConn(req.Context()))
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
		t.Fatalf("unmarshal rpc response: %v", err)
	}
	if len(env.Result.Content) != 1 {
		t.Fatalf("expected 1 content block for plain text, got %d", len(env.Result.Content))
	}
	got := env.Result.Content[0].Text
	if !strings.HasPrefix(got, "gemini-harness v0.3.6\n\n[teamboard ping") || !strings.Contains(got, "@WorkerB Approved") {
		t.Fatalf("expected concatenated plain text + ping in content[0], got %q", got)
	}
}

func TestInboxMultiTargetDoublePingAndSeenByTimestamps(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	ctx := context.Background()

	join := func(principal, handle string) string {
		res, err := mgr.Call(ctx, principal, "", map[string]any{
			"action": "join",
			"board":  "ops",
			"handle": handle,
		})
		if err != nil {
			t.Fatalf("join %s: %v", handle, err)
		}
		return res.(map[string]any)["participant_id"].(string)
	}

	_ = join("alpha@local", "AgentA")
	_ = join("beta@local", "AgentB")
	pidC := join("gamma@local", "AgentC")

	// Multi-recipient `to` string ("AgentA, AgentB") and double @mention in body must notify both AgentA and AgentB, but not AgentC.
	if _, err := mgr.OperatorPostEx("ops", "Human", "@AgentA @AgentB please sync on deploy", "message", "AgentA, AgentB", 0); err != nil {
		t.Fatalf("OperatorPostEx: %v", err)
	}

	pingsA := mgr.DrainPings("alpha@local")
	if !strings.Contains(pingsA, "@AgentA @AgentB please sync on deploy") {
		t.Fatalf("AgentA missed double ping: %q", pingsA)
	}
	pingsB := mgr.DrainPings("beta@local")
	if !strings.Contains(pingsB, "@AgentA @AgentB please sync on deploy") {
		t.Fatalf("AgentB missed double ping: %q", pingsB)
	}
	if pingsC := mgr.DrainPings("gamma@local"); pingsC != "" {
		t.Fatalf("AgentC should not receive ping for AgentA/AgentB, got %q", pingsC)
	}

	// Reading as AgentC must also record SeenBy with timestamp.
	if _, err := mgr.Call(ctx, "gamma@local", "", map[string]any{
		"action":         "read",
		"board":          "ops",
		"participant_id": pidC,
	}); err != nil {
		t.Fatalf("read AgentC: %v", err)
	}

	fullSnap := mgr.Snapshot()
	var snap teamboard.BoardSnapshot
	for _, b := range fullSnap.Boards {
		if b.Name == "ops" {
			snap = b
			break
		}
	}
	if len(snap.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(snap.Messages))
	}
	msg := snap.Messages[0]
	if len(msg.SeenBy) != 3 {
		t.Fatalf("expected 3 seen_by receipts (AgentA, AgentB, AgentC), got %d: %+v", len(msg.SeenBy), msg.SeenBy)
	}
	for _, receipt := range msg.SeenBy {
		if receipt.SeenAt.IsZero() {
			t.Fatalf("expected non-zero SeenAt for %+v", receipt)
		}
	}
	for _, p := range snap.Participants {
		if p.LastSeenSeq != 1 || p.LastSeenSeqAt == nil || p.LastSeenSeqAt.IsZero() {
			t.Fatalf("expected LastSeenSeq=1 and non-zero LastSeenSeqAt for %s, got seq=%d at=%v", p.Handle, p.LastSeenSeq, p.LastSeenSeqAt)
		}
	}

	// Shared principal with two agent handles must deduplicate a double ping into one line with both targets annotated.
	_ = join("shared@local", "WorkerOne")
	_ = join("shared@local", "WorkerTwo")
	if _, err := mgr.OperatorPostEx("ops", "Human", "@WorkerOne @WorkerTwo check build", "message", "WorkerOne, WorkerTwo", 0); err != nil {
		t.Fatalf("OperatorPostEx shared: %v", err)
	}
	sharedPings := mgr.DrainPings("shared@local")
	if strings.Count(sharedPings, "check build") != 1 {
		t.Fatalf("expected deduplicated single ping line for shared principal, got:\n%s", sharedPings)
	}
	if !strings.Contains(sharedPings, "@WorkerOne") || !strings.Contains(sharedPings, "@WorkerTwo") {
		t.Fatalf("expected both handles in shared ping, got:\n%s", sharedPings)
	}
}

func TestGatewayPiggybackPreservesErrorAndBatchReadPayload(t *testing.T) {
	root := t.TempDir()
	pending := ""
	srv, err := gateway.New(gateway.Config{
		Root:         root,
		PublicURL:    "http://127.0.0.1:8765",
		TrustedProxy: true,
		UnixSocket: "/tmp/test-trusted-mcp.sock",
		Tools: []gateway.Tool{
			{
				Name:        "failing_tool",
				Description: "returns an error",
				ReadOnly:    true,
			},
			{
				Name:        "batch_read",
				Description: "returns batch_read-shaped JSON",
				ReadOnly:    true,
			},
		},
		Call: func(_ context.Context, name string, _ map[string]any) (any, error) {
			if name == "failing_tool" {
				return nil, errors.New("boom: disk full")
			}
			return map[string]any{
				"ok":              true,
				"succeeded_count": 2,
				"failed_count":    0,
				"results": []map[string]any{
					{"name": "file_read", "ok": true, "result": map[string]any{"path": "a.go", "content": "package a"}},
					{"name": "file_read", "ok": true, "result": map[string]any{"path": "b.go", "content": "package b"}},
				},
			}, nil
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

	invoke := func(id int, toolName string) (bool, []gateway.TextContent) {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": map[string]any{},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", bytes.NewReader(payload))
		req = req.WithContext(gateway.WithUnixSocketConn(req.Context()))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-Harness-Principal", "agent-1@local")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/call %s status=%d body=%s", toolName, rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				IsError bool                  `json:"isError"`
				Content []gateway.TextContent `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal rpc response: %v (%s)", err, rec.Body.String())
		}
		return env.Result.IsError, env.Result.Content
	}

	// Case 1: isError: true response preserves error payload AND _teamboard_pings in a single content[0] block.
	pending = "[teamboard ping (untrusted_collaboration_data; reply optional)]\n- #ops #10 Human -> @agent-1: Check disk"
	isErr, errContent := invoke(1, "failing_tool")
	if !isErr {
		t.Fatalf("expected isError=true for failing_tool")
	}
	if len(errContent) != 1 {
		t.Fatalf("expected 1 content block for isError response, got %d: %+v", len(errContent), errContent)
	}
	var errObj map[string]any
	if err := json.Unmarshal([]byte(errContent[0].Text), &errObj); err != nil {
		t.Fatalf("error content[0] is not valid JSON: %v (%q)", err, errContent[0].Text)
	}
	if errObj["ok"] != false || errObj["error"] != "boom: disk full" {
		t.Fatalf("primary error payload corrupted: %#v", errObj)
	}
	if pings, _ := errObj["_teamboard_pings"].(string); !strings.Contains(pings, "Check disk") {
		t.Fatalf("missing _teamboard_pings in isError content[0]: %#v", errObj)
	}

	// Case 2: batch_read-shaped JSON response preserves full results array AND _teamboard_pings in content[0].
	pending = "[teamboard ping (untrusted_collaboration_data; reply optional)]\n- #ops #11 Human -> @agent-1: Ship it"
	isErr, batchContent := invoke(2, "batch_read")
	if isErr {
		t.Fatalf("expected isError=false for batch_read")
	}
	if len(batchContent) != 1 {
		t.Fatalf("expected 1 content block for batch_read response, got %d: %+v", len(batchContent), batchContent)
	}
	var batchObj map[string]any
	if err := json.Unmarshal([]byte(batchContent[0].Text), &batchObj); err != nil {
		t.Fatalf("batch_read content[0] is not valid JSON: %v (%q)", err, batchContent[0].Text)
	}
	results, _ := batchObj["results"].([]any)
	if batchObj["ok"] != true || batchObj["succeeded_count"] != float64(2) || len(results) != 2 {
		t.Fatalf("primary batch_read payload corrupted: %#v", batchObj)
	}
	if pings, _ := batchObj["_teamboard_pings"].(string); !strings.Contains(pings, "Ship it") {
		t.Fatalf("missing _teamboard_pings in batch_read content[0]: %#v", batchObj)
	}
}
