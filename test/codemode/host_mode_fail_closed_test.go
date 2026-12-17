package codemode_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/codemode"
)

func TestCodemodeFailsClosedWhenHostModeUnset(t *testing.T) {
	runner := codemode.New(
		t.TempDir(),
		func(context.Context, string, map[string]any) (any, error) { return map[string]any{"ok": true}, nil },
		func() []codemode.ToolSpec { return nil },
		func(name string) (any, error) { return map[string]any{"name": name}, nil },
	)

	if _, err := runner.Call(context.Background(), "codemode", map[string]any{
		"language": "python",
		"code":     `text("should-not-run")`,
	}); err == nil || !strings.Contains(err.Error(), `execution_mode = "host"`) {
		t.Fatalf("expected fail-closed host mode error when SetHostMode is unset, got: %v", err)
	}
}
