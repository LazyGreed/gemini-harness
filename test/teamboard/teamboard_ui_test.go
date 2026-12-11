package teamboard_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
	teamboardui "github.com/LazyGreed/gemini-harness/internal/teamboard/ui"
)

func TestTeamBoardUISecurityGuards(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	srv, err := teamboardui.NewLocalServer(mgr, teamboardui.ServerOptions{Host: "127.0.0.1:8768"})
	if err != nil {
		t.Fatalf("NewLocalServer: %v", err)
	}

	// Non-loopback remote address must be forbidden.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/api/meta", nil)
	req.RemoteAddr = "203.0.113.10:54321"
	req.Host = "127.0.0.1:8768"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback: want 403, got %d", rec.Code)
	}

	// Wrong Host header must be forbidden.
	req = httptest.NewRequest(http.MethodGet, "http://evil.example/api/meta", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "evil.example"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong host: want 403, got %d", rec.Code)
	}

	// Forwarding headers must be forbidden.
	for _, hdr := range []string{"X-Forwarded-For", "CF-Connecting-IP", "Forwarded", "Via"} {
		req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/api/meta", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Host = "127.0.0.1:8768"
		req.Header.Set(hdr, "198.51.100.1")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("forwarding header %s: want 403, got %d", hdr, rec.Code)
		}
	}

	// Missing CSRF token on POST must be forbidden.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8768/api/post", strings.NewReader(`{"board":"default","body":"hi"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:8768"
	req.Header.Set("Origin", "http://127.0.0.1:8768")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing csrf: want 403, got %d", rec.Code)
	}

	// Cross-origin POST must be forbidden even with valid CSRF token.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8768/api/post", strings.NewReader(`{"board":"default","body":"hi"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:8768"
	req.Header.Set("Origin", "http://evil.example")
	req.Header.Set("X-CSRF-Token", srv.Token())
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: want 403, got %d", rec.Code)
	}

	// Valid GET / returns strict security headers and CSRF meta tag.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:8768"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: want 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self'") {
		t.Fatalf("missing strict CSP, got %q", got)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing frame/content-type headers: %+v", rec.Header())
	}
	if !strings.Contains(rec.Body.String(), srv.Token()) {
		t.Fatalf("GET / missing CSRF token meta tag")
	}
}

func TestTeamBoardUILocalOperatorFlowAndSSE(t *testing.T) {
	mgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("teamboard.New: %v", err)
	}
	// Seed a participant, a blocker message, and a claim.
	joinRes, err := mgr.Call(context.Background(), "alice@example.com", "", map[string]any{
		"action": "join",
		"board":  "ops",
		"handle": "Alice",
	})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	pid := joinRes.(map[string]any)["participant_id"].(string)
	if _, err := mgr.Call(context.Background(), "alice@example.com", "", map[string]any{
		"action":         "post",
		"board":          "ops",
		"participant_id": pid,
		"kind":           "blocker",
		"body":           "Waiting on API key",
	}); err != nil {
		t.Fatalf("post blocker: %v", err)
	}
	if _, err := mgr.Call(context.Background(), "alice@example.com", "", map[string]any{
		"action":         "claim",
		"board":          "ops",
		"participant_id": pid,
		"scope":          "path:internal/teamboard/",
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	uiSrv, err := teamboardui.NewLocalServer(mgr, teamboardui.ServerOptions{Host: "127.0.0.1:8768"})
	if err != nil {
		t.Fatalf("NewLocalServer: %v", err)
	}

	// Start a real httptest server for SSE testing.
	ts := httptest.NewUnstartedServer(nil)
	uiLive, err := teamboardui.NewLocalServer(mgr, teamboardui.ServerOptions{Host: ts.Listener.Addr().String()})
	if err != nil {
		t.Fatalf("NewLocalServer live: %v", err)
	}
	ts.Config.Handler = uiLive
	ts.Start()
	defer ts.Close()

	// Subscribe to SSE before mutating.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events?board=ops", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/events: want 200, got %d", sseResp.StatusCode)
	}
	reader := bufio.NewReader(sseResp.Body)
	// Read initial connected event.
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "event: update") {
		t.Fatalf("expected initial SSE event, got %q err=%v", line, err)
	}
	_, _ = reader.ReadString('\n') // data line
	_, _ = reader.ReadString('\n') // blank line

	// Operator post via UI must trigger SSE update and appear in board snapshot.
	doPost := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8768"+path, bytes.NewReader(raw))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "127.0.0.1:8768"
		req.Header.Set("Origin", "http://127.0.0.1:8768")
		req.Header.Set("X-CSRF-Token", uiSrv.Token())
		rec := httptest.NewRecorder()
		uiSrv.ServeHTTP(rec, req)
		return rec
	}

	rec := doPost("/api/post", map[string]any{
		"board":    "ops",
		"handle":   "OpsLead",
		"body":     "Key provisioned",
		"kind":     "decision",
		"to":       "Alice",
		"reply_to": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/post: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Verify SSE received the change event.
	nextEvent, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(nextEvent, "event: update") {
		t.Fatalf("expected SSE change event, got %q err=%v", nextEvent, err)
	}

	// Add member via UI and confirm generated token works on HTTPServer (:8767).
	rec = doPost("/api/member/add", map[string]any{"board": "ops", "principal": "bob@example.com", "label": "Bob"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/member/add: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var addResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &addResp); err != nil {
		t.Fatalf("unmarshal addResp: %v", err)
	}
	bobToken, _ := addResp["token"].(string)
	if !strings.HasPrefix(bobToken, "tb_") {
		t.Fatalf("expected tb_ token, got %q", bobToken)
	}

	// Verify GET /api/board returns messages, blockers, participants, claims, members.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/api/board?board=ops", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Host = "127.0.0.1:8768"
	rec = httptest.NewRecorder()
	uiSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/board: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var view teamboardui.BoardView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal BoardView: %v", err)
	}
	if len(view.Blockers) != 1 || len(view.Snapshot.Messages) != 2 || len(view.Snapshot.Claims) != 1 {
		t.Fatalf("unexpected view counts: blockers=%d msgs=%d claims=%d", len(view.Blockers), len(view.Snapshot.Messages), len(view.Snapshot.Claims))
	}
	if !view.CanPost {
		t.Fatalf("local board view must set CanPost=true")
	}
	lastMsg := view.Snapshot.Messages[1]
	if lastMsg.Kind != "decision" || lastMsg.To != "Alice" || lastMsg.ReplyTo != 1 {
		t.Fatalf("expected decision/to/reply_to preserved, got %+v", lastMsg)
	}

	// Revoke claim and member.
	if rec := doPost("/api/revoke-claim", map[string]any{"board": "ops", "scope": "path:internal/teamboard/"}); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/revoke-claim: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := doPost("/api/revoke-member", map[string]any{"board": "ops", "target": "bob@example.com"}); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/revoke-member: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestTeamBoardUIRemoteViewerProxiesAndBlocksMutations(t *testing.T) {
	// Spin up standalone remote Team Board API server (:8767 equivalent).
	remoteMgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("remote teamboard.New: %v", err)
	}
	const memberToken = "tb_remote_viewer_secret_token_123456"
	if _, err := remoteMgr.AddMemberWithToken("research", "viewer@example.com", "Viewer", memberToken); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}
	if _, err := remoteMgr.OperatorPost("research", "Host", "Remote hello"); err != nil {
		t.Fatalf("OperatorPost: %v", err)
	}
	remoteAPI := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer remoteAPI.Close()

	// Configure local ProfileStore with remote profile + default board.
	store, err := teamboard.NewProfileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}
	if err := store.SetWithBoard("lab", remoteAPI.URL, memberToken, "research"); err != nil {
		t.Fatalf("SetWithBoard: %v", err)
	}

	uiSrv, err := teamboardui.NewRemoteServer(store, teamboardui.RemoteOptions{
		DefaultProfile: "lab",
		PollInterval:   time.Second,
		HTTPClient:     remoteAPI.Client(),
	}, teamboardui.ServerOptions{Host: "127.0.0.1:8768"})
	if err != nil {
		t.Fatalf("NewRemoteServer: %v", err)
	}

	// /api/meta must advertise remote mode, redact raw token, and include board.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/api/meta", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Host = "127.0.0.1:8768"
	rec := httptest.NewRecorder()
	uiSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/meta: want 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), memberToken) {
		t.Fatalf("/api/meta leaked raw token: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"board":"research"`) || !strings.Contains(rec.Body.String(), `"mode":"remote"`) {
		t.Fatalf("/api/meta missing expected remote metadata: %s", rec.Body.String())
	}

	// /api/board must proxy remote board messages without leaking token.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/api/board", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Host = "127.0.0.1:8768"
	rec = httptest.NewRecorder()
	uiSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/board: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var view teamboardui.BoardView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal remote BoardView: %v", err)
	}
	if view.Board != "research" || view.Profile != "lab" || len(view.Snapshot.Messages) != 1 || view.Snapshot.Messages[0].Body != "Remote hello" {
		t.Fatalf("unexpected remote view: %+v", view)
	}

	// Operator mutations must be forbidden (403) in remote viewer mode even with valid CSRF.
	for _, path := range []string{"/api/post", "/api/revoke-claim", "/api/revoke-member", "/api/member/add"} {
		req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8768"+path, strings.NewReader(`{"board":"research","body":"nope"}`))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "127.0.0.1:8768"
		req.Header.Set("Origin", "http://127.0.0.1:8768")
		req.Header.Set("X-CSRF-Token", uiSrv.Token())
		rec = httptest.NewRecorder()
		uiSrv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("remote %s: want 403, got %d (%s)", path, rec.Code, rec.Body.String())
		}
	}

	// Verify true real-time SSE wakeup on remote message arrival via long-poll read().
	ts := httptest.NewUnstartedServer(nil)
	uiLive, err := teamboardui.NewRemoteServer(store, teamboardui.RemoteOptions{
		DefaultProfile: "lab",
		PollInterval:   10 * time.Second,
		HTTPClient:     remoteAPI.Client(),
	}, teamboardui.ServerOptions{Host: ts.Listener.Addr().String()})
	if err != nil {
		t.Fatalf("NewRemoteServer live: %v", err)
	}
	ts.Config.Handler = uiLive
	ts.Start()
	defer ts.Close()

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events?profile=lab&board=research", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("remote GET /api/events: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	reader := bufio.NewReader(sseResp.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "event: update") {
		t.Fatalf("expected initial remote SSE event, got %q err=%v", line, err)
	}
	_, _ = reader.ReadString('\n')
	_, _ = reader.ReadString('\n')

	// Post a new message on the remote server; long-poll should wake SSE well before 10s pollInterval.
	start := time.Now()
	if _, err := remoteMgr.OperatorPost("research", "Host", "Instant push"); err != nil {
		t.Fatalf("remote OperatorPost: %v", err)
	}
	if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "event: update") {
		t.Fatalf("expected real-time remote SSE change event, got %q err=%v", line, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("remote SSE wakeup too slow (%v), expected instant long-poll wakeup", elapsed)
	}
}

func TestTeamBoardUIRemoteHumanProfileCanPostAndReply(t *testing.T) {
	remoteMgr, err := teamboard.New(t.TempDir(), teamboard.Options{})
	if err != nil {
		t.Fatalf("remote teamboard.New: %v", err)
	}
	const viewerToken = "tb_remote_viewer_only_token_000001"
	const humanToken = "tb_remote_human_member_token_000002"
	if _, err := remoteMgr.AddMemberWithToken("ops", "handler@example.com", "Handler", viewerToken); err != nil {
		t.Fatalf("AddMemberWithToken viewer: %v", err)
	}
	if _, err := remoteMgr.AddMemberWithToken("ops", "human@example.com", "Human", humanToken); err != nil {
		t.Fatalf("AddMemberWithToken human: %v", err)
	}
	// Agent joins and posts a blocker pinging Human.
	joinRes, err := remoteMgr.Call(context.Background(), "handler@example.com", "", map[string]any{
		"action": "join",
		"board":  "ops",
		"handle": "agent-1",
	})
	if err != nil {
		t.Fatalf("agent join: %v", err)
	}
	agentPID := joinRes.(map[string]any)["participant_id"].(string)
	if _, err := remoteMgr.Call(context.Background(), "handler@example.com", "", map[string]any{
		"action":         "post",
		"board":          "ops",
		"participant_id": agentPID,
		"kind":           "blocker",
		"to":             "Human",
		"body":           "Need approval to deploy v2",
	}); err != nil {
		t.Fatalf("agent post blocker: %v", err)
	}

	remoteAPI := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer remoteAPI.Close()

	store, err := teamboard.NewProfileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}
	if err := store.SetFull("handler-view", remoteAPI.URL, viewerToken, "ops", "viewer"); err != nil {
		t.Fatalf("SetFull viewer: %v", err)
	}
	if err := store.SetFull("human-ops", remoteAPI.URL, humanToken, "ops", "human"); err != nil {
		t.Fatalf("SetFull human: %v", err)
	}

	uiSrv, err := teamboardui.NewRemoteServer(store, teamboardui.RemoteOptions{
		DefaultProfile: "human-ops",
		HumanHandle:    "Boss",
		PollInterval:   time.Second,
		HTTPClient:     remoteAPI.Client(),
	}, teamboardui.ServerOptions{Host: "127.0.0.1:8768"})
	if err != nil {
		t.Fatalf("NewRemoteServer: %v", err)
	}

	// Human profile view must report CanPost=true, ProfileRole="human", HumanHandle="Boss".
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8768/api/board?profile=human-ops", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Host = "127.0.0.1:8768"
	rec := httptest.NewRecorder()
	uiSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/board human: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var humanView teamboardui.BoardView
	if err := json.Unmarshal(rec.Body.Bytes(), &humanView); err != nil {
		t.Fatalf("unmarshal humanView: %v", err)
	}
	if !humanView.CanPost || humanView.ProfileRole != "human" || humanView.HumanHandle != "Boss" {
		t.Fatalf("unexpected human view flags: can_post=%v role=%q handle=%q", humanView.CanPost, humanView.ProfileRole, humanView.HumanHandle)
	}

	doPost := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8768"+path, bytes.NewReader(raw))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "127.0.0.1:8768"
		req.Header.Set("Origin", "http://127.0.0.1:8768")
		req.Header.Set("X-CSRF-Token", uiSrv.Token())
		rec := httptest.NewRecorder()
		uiSrv.ServeHTTP(rec, req)
		return rec
	}

	// Human profile can post a decision replying to agent-1's blocker (#1).
	rec = doPost("/api/post", map[string]any{
		"profile":  "human-ops",
		"board":    "ops",
		"handle":   "Boss",
		"kind":     "decision",
		"to":       "agent-1",
		"reply_to": 1,
		"body":     "Approved, proceed with v2 deploy",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("human POST /api/post: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Verify message landed on remote server with human principal, kind, to, reply_to.
	allSnap := remoteMgr.Snapshot()
	var opsMsgs []teamboard.Message
	for _, b := range allSnap.Boards {
		if b.Name == "ops" {
			opsMsgs = b.Messages
		}
	}
	if len(opsMsgs) != 2 {
		t.Fatalf("expected 2 remote messages, got %d", len(opsMsgs))
	}
	got := opsMsgs[1]
	if got.SenderPrincipal != "human@example.com" || got.SenderHandle != "Boss" || got.Kind != "decision" || got.To != "agent-1" || got.ReplyTo != 1 {
		t.Fatalf("unexpected persisted human message: %+v", got)
	}

	// Viewer profile on the same server must still be denied (403) on /api/post.
	rec = doPost("/api/post", map[string]any{
		"profile": "handler-view",
		"board":   "ops",
		"body":    "should fail",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /api/post: want 403, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Admin-only routes remain forbidden even for human profile.
	for _, path := range []string{"/api/revoke-claim", "/api/revoke-member", "/api/member/add"} {
		rec = doPost(path, map[string]any{"profile": "human-ops", "board": "ops", "scope": "x", "target": "y", "principal": "z"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("human %s: want 403, got %d (%s)", path, rec.Code, rec.Body.String())
		}
	}
}
