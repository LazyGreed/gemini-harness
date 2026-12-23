package harness_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestContextModeRecallAndCompactWiring(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)

	for _, src := range []string{"wave/one", "wave/two", "wave/three", "wave/four"} {
		res := v020Call(t, app, "act", "context_mode", map[string]any{
			"action":  "index",
			"source":  src,
			"content": "line 1\nERROR: synthetic event for " + src + "\nline 3\n",
		})
		if res["ok"] != true {
			t.Fatalf("index %s failed: %+v", src, res)
		}
	}

	recallMap := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":        "recall",
		"since_expr":    "last 5m",
		"source_prefix": "wave/",
		"max_samples":   2,
	})
	if recallMap["ok"] != true {
		t.Fatalf("expected recall ok=true, got %+v", recallMap)
	}

	compactMap := v020Call(t, app, "act", "context_mode", map[string]any{
		"action":        "compact",
		"source_prefix": "wave/",
		"keep_recent":   2,
	})
	if compactMap["ok"] != true {
		t.Fatalf("expected compact ok=true, got %+v", compactMap)
	}
}

func TestEphemeralMonitorSkipsOutputIndexing(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	huge := strings.Repeat("watch-poll-noise\n", 2000)
	out := app.PostProcessOutput(ctx, "monitor", map[string]any{"ephemeral": true}, map[string]any{
		"ok":        false,
		"timed_out": true,
		"ephemeral": true,
		"output":    huge,
	})
	outMap := out.(map[string]any)
	if _, hasContextID := outMap["context_id"]; hasContextID {
		t.Fatalf("ephemeral monitor result must not spill to context_mode, got %+v", outMap)
	}
}
