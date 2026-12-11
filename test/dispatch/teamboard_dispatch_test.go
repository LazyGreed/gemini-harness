package dispatch_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func TestTeamBoardDispatchAndBatchReadWaitRejection(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnableTeamBoard = true
	cfg.ToolMode = "compact"

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	ctx := context.Background()

	// Join board via act.
	joinVal, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name":            "team_board",
		"idempotency_key": "join-denia-1",
		"args": map[string]any{
			"action": "join",
			"board":  "fintech-ocr",
			"handle": "Denia",
		},
	})
	if err != nil {
		t.Fatalf("team_board join failed: %v", err)
	}
	joinMap := toWireMap(t, joinVal)
	pid, _ := joinMap["participant_id"].(string)
	if pid == "" {
		t.Fatalf("expected participant_id from join, got %+v", joinMap)
	}

	// Post a message via act.
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name":            "team_board",
		"idempotency_key": "post-1",
		"args": map[string]any{
			"action":         "post",
			"board":          "fintech-ocr",
			"participant_id": pid,
			"body":           "Interface ready.",
		},
	}); err != nil {
		t.Fatalf("team_board post failed: %v", err)
	}

	// batch_read must reject team_board(read) with wait_sec > 0 (including out-of-range huge values).
	batchRes, err := app.Dispatch().Call(ctx, "batch_read", map[string]any{
		"calls": []any{
			map[string]any{
				"name": "team_board",
				"args": map[string]any{
					"action":   "read",
					"board":    "fintech-ocr",
					"wait_sec": 5,
				},
			},
			map[string]any{
				"name": "team_board",
				"args": map[string]any{
					"action":   "read",
					"board":    "fintech-ocr",
					"wait_sec": 100000,
				},
			},
			map[string]any{
				"name": "team_board",
				"args": map[string]any{
					"action":   "read",
					"board":    "fintech-ocr",
					"wait_sec": 0,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch_read returned unexpected top-level error: %v", err)
	}
	bMap := toWireMap(t, batchRes)
	results := bMap["results"].([]any)
	first := results[0].(map[string]any)
	second := results[1].(map[string]any)
	third := results[2].(map[string]any)
	if first["ok"] != false || !strings.Contains(first["error"].(string), "wait_sec > 0 is not allowed inside batch_read") {
		t.Fatalf("expected wait_sec > 0 rejection in batch_read, got %+v", first)
	}
	if second["ok"] != false || !strings.Contains(second["error"].(string), "wait_sec > 0 is not allowed inside batch_read") {
		t.Fatalf("expected huge wait_sec rejection in batch_read, got %+v", second)
	}
	if third["ok"] != true {
		t.Fatalf("expected wait_sec=0 read to succeed in batch_read, got %+v", third)
	}
}

func TestTeamBoardDisabledGatesLocalAllowsRemoteAndOmitsBootstrap(t *testing.T) {
	// Start a remote Team Board server on loopback.
	remoteWS := t.TempDir()
	remoteMgr, err := teamboard.New(remoteWS, teamboard.Options{})
	if err != nil {
		t.Fatalf("New remoteMgr: %v", err)
	}
	if _, err := remoteMgr.AddMemberWithToken("remote-b", "alice@team", "Alice", "tok-remote-secret"); err != nil {
		t.Fatalf("AddMemberWithToken: %v", err)
	}
	ts := httptest.NewServer(teamboard.NewHTTPServer(remoteMgr, teamboard.ServerConfig{}))
	defer ts.Close()

	// Prepare local workspace with pre-existing local board state AND a remote credential profile.
	root := t.TempDir()
	seedMgr, err := teamboard.New(root, teamboard.Options{})
	if err != nil {
		t.Fatalf("seed teamboard: %v", err)
	}
	if _, err := seedMgr.Call(context.Background(), "local", "", map[string]any{
		"action": "join",
		"board":  "default",
		"handle": "StaleAgent",
	}); err != nil {
		t.Fatalf("seed join: %v", err)
	}
	ps, err := teamboard.NewProfileStore(root)
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}
	if err := ps.Set("remote-prof", ts.URL, "tok-remote-secret"); err != nil {
		t.Fatalf("ProfileStore.Set: %v", err)
	}

	// Default config has EnableTeamBoard == false.
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.ToolMode = "compact"
	if cfg.EnableTeamBoard {
		t.Fatalf("expected default EnableTeamBoard=false")
	}

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	ctx := context.Background()

	// describe(team_board) remains discoverable and notes local embedded board is disabled.
	descVal, err := app.Dispatch().Call(ctx, "describe", map[string]any{"name": "team_board"})
	if err != nil {
		t.Fatalf("describe team_board failed: %v", err)
	}
	descMap := toWireMap(t, descVal)
	if desc, _ := descMap["description"].(string); !strings.Contains(desc, "enable_team_board=true") {
		t.Fatalf("expected disabled note in team_board description, got %q", desc)
	}

	// Local embedded board call must be rejected when enable_team_board=false.
	if _, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "team_board",
		"args": map[string]any{"action": "status", "board": "default"},
	}); err == nil || !strings.Contains(err.Error(), "enable_team_board") {
		t.Fatalf("expected local team_board status rejection when disabled, got err=%v", err)
	}

	// workspace_bootstrap and session_handoff must omit team_board when disabled (even with seeded disk state).
	bootVal, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "workspace_bootstrap",
		"args": map[string]any{},
	})
	if err != nil {
		t.Fatalf("workspace_bootstrap failed: %v", err)
	}
	if _, hasTB := toWireMap(t, bootVal)["team_board"]; hasTB {
		t.Fatalf("expected workspace_bootstrap to omit team_board when disabled")
	}

	handoffVal, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "session_handoff",
		"args": map[string]any{},
	})
	if err != nil {
		t.Fatalf("session_handoff failed: %v", err)
	}
	if _, hasTB := toWireMap(t, handoffVal)["team_board"]; hasTB {
		t.Fatalf("expected session_handoff to omit team_board when disabled")
	}

	// Operator dashboard actions must report enabled=false and reject mutations.
	dashTB, err := app.DashboardActions().TeamBoard(ctx)
	if err != nil {
		t.Fatalf("DashboardActions().TeamBoard failed: %v", err)
	}
	dashMap := toWireMap(t, dashTB)
	if enabled, _ := dashMap["enabled"].(bool); enabled {
		t.Fatalf("expected dashboard TeamBoard enabled=false, got %+v", dashMap)
	}
	if _, err := app.DashboardActions().TeamBoardPost(ctx, map[string]any{"board": "default", "handle": "Op", "body": "hi"}); err == nil || !strings.Contains(err.Error(), "enable_team_board") {
		t.Fatalf("expected TeamBoardPost rejection when disabled, got %v", err)
	}
	if _, err := app.DashboardActions().TeamBoardRevokeClaim(ctx, map[string]any{"board": "default", "scope": "s", "participant_id": "p"}); err == nil || !strings.Contains(err.Error(), "enable_team_board") {
		t.Fatalf("expected TeamBoardRevokeClaim rejection when disabled, got %v", err)
	}
	if _, err := app.DashboardActions().TeamBoardRevokeMember(ctx, map[string]any{"board": "default", "principal": "alice"}); err == nil || !strings.Contains(err.Error(), "enable_team_board") {
		t.Fatalf("expected TeamBoardRevokeMember rejection when disabled, got %v", err)
	}

	// Remote board join + implicit remote participant_id post + leave must succeed even when enable_team_board=false.
	joinVal, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name":            "team_board",
		"idempotency_key": "remote-join-disabled-local",
		"args": map[string]any{
			"action":             "join",
			"board":              "remote-b",
			"handle":             "RemoteAgent",
			"url":                ts.URL,
			"credential_profile": "remote-prof",
		},
	})
	if err != nil {
		t.Fatalf("remote join should succeed when local board is disabled: %v", err)
	}
	pid, _ := toWireMap(t, joinVal)["participant_id"].(string)
	if pid == "" {
		t.Fatalf("expected participant_id from remote join")
	}

	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name":            "team_board",
		"idempotency_key": "remote-post-disabled-local",
		"args": map[string]any{
			"action":         "post",
			"board":          "remote-b",
			"participant_id": pid,
			"body":           "hello from disabled-local harness",
		},
	}); err != nil {
		t.Fatalf("implicit remote post should succeed: %v", err)
	}

	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name":            "team_board",
		"idempotency_key": "remote-leave-disabled-local",
		"args": map[string]any{
			"action":         "leave",
			"board":          "remote-b",
			"participant_id": pid,
		},
	}); err != nil {
		t.Fatalf("remote leave should succeed: %v", err)
	}

	// After remote leave, cached remote participant mapping must be cleaned up so local-only call is rejected.
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "team_board",
		"args": map[string]any{
			"action":         "post",
			"board":          "remote-b",
			"participant_id": pid,
			"body":           "after leave",
		},
	}); err == nil || !strings.Contains(err.Error(), "enable_team_board") {
		t.Fatalf("expected local rejection after remote leave cleanup, got %v", err)
	}

	// Alias verification: action="poll" -> "read" (read-only via inspect) and board_url -> url.
	if _, err := app.Dispatch().Call(ctx, "inspect", map[string]any{
		"name": "team_board",
		"args": map[string]any{
			"action":             "poll",
			"board":              "remote-b",
			"board_url":          ts.URL,
			"credential_profile": "remote-prof",
			"cursor":             0,
		},
	}); err != nil {
		t.Fatalf("expected team_board action=poll + board_url alias to succeed via inspect, got %v", err)
	}
}
