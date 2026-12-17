package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

func (app *Application) dashboardTeamBoard(_ context.Context) (any, error) {
	cfg := app.Config()
	if !cfg.EnableTeamBoard || app.teamboard == nil {
		return map[string]any{
			"ok":      true,
			"enabled": false,
			"boards":  []any{},
		}, nil
	}
	snap := app.teamboard.Snapshot()
	return map[string]any{
		"ok":           true,
		"enabled":      true,
		"boards":       snap.Boards,
		"generated_at": snap.GeneratedAt,
	}, nil
}

func (app *Application) dashboardTeamBoardPost(_ context.Context, payload map[string]any) (any, error) {
	if !app.Config().EnableTeamBoard {
		return nil, errors.New("team board is disabled (enable enable_team_board in Settings)")
	}
	if app.teamboard == nil {
		return nil, errors.New("team board is not initialized")
	}
	board, _ := payload["board"].(string)
	handle, _ := payload["handle"].(string)
	if strings.TrimSpace(handle) == "" {
		handle = "Operator"
	}
	body, _ := payload["body"].(string)
	if strings.TrimSpace(body) == "" {
		body, _ = payload["message"].(string)
	}
	kind, _ := payload["kind"].(string)
	if strings.TrimSpace(kind) == "" {
		kind = "message"
	}
	to, _ := payload["to"].(string)
	replyTo, err := argutil.ParseInt64(payload, "reply_to", 0, 0, 1<<62)
	if err != nil {
		return nil, fmt.Errorf("invalid reply_to: %w", err)
	}
	msg, err := app.teamboard.OperatorPostEx(board, handle, body, kind, to, replyTo)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "message": msg}, nil
}

func (app *Application) dashboardTeamBoardRevokeClaim(_ context.Context, payload map[string]any) (any, error) {
	if !app.Config().EnableTeamBoard {
		return nil, errors.New("team board is disabled (enable enable_team_board in Settings)")
	}
	if app.teamboard == nil {
		return nil, errors.New("team board is not initialized")
	}
	board, _ := payload["board"].(string)
	scope, _ := payload["scope"].(string)
	if err := app.teamboard.RevokeClaim(board, scope); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "board": board, "scope": scope}, nil
}

func (app *Application) dashboardTeamBoardRevokeMember(_ context.Context, payload map[string]any) (any, error) {
	if !app.Config().EnableTeamBoard {
		return nil, errors.New("team board is disabled (enable enable_team_board in Settings)")
	}
	if app.teamboard == nil {
		return nil, errors.New("team board is not initialized")
	}
	board, _ := payload["board"].(string)
	target, _ := payload["target"].(string)
	if strings.TrimSpace(target) == "" {
		target, _ = payload["participant_id"].(string)
	}
	if strings.TrimSpace(target) == "" {
		target, _ = payload["principal"].(string)
	}
	if err := app.teamboard.RevokeMember(board, target); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "board": board, "target": target}, nil
}
