package dispatch_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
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

	// batch_read must reject team_board(read) with wait_sec > 0.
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
	if first["ok"] != false || !strings.Contains(first["error"].(string), "wait_sec > 0 is not allowed inside batch_read") {
		t.Fatalf("expected wait_sec > 0 rejection in batch_read, got %+v", first)
	}
	if second["ok"] != true {
		t.Fatalf("expected wait_sec=0 read to succeed in batch_read, got %+v", second)
	}
}
