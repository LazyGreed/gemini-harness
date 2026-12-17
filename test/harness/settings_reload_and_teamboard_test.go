package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestReloadConfigPreservesCLIOverrides(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, ".harness", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("allow_network = true\nallow_gpu = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.AllowNetwork = false
	cfg.AllowGPU = false

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()

	app.SetConfigPath(cfgPath)
	app.SetCLIOverrides(map[string]config.CLIOverride{
		"allow_network": {Flag: "--no-network", Value: false},
	})

	if err := app.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	got := app.Config()
	if got.AllowNetwork {
		t.Fatal("expected ReloadConfig to preserve CLI override allow_network=false")
	}
	if !got.AllowGPU {
		t.Fatal("expected ReloadConfig to apply non-overridden allow_gpu=true from config.toml")
	}
}

func TestSaveSettingsConcurrentConflict(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, ".harness", "config.toml")
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()
	app.SetConfigPath(cfgPath)

	snap, err := app.SettingsSnapshot()
	if err != nil {
		t.Fatalf("SettingsSnapshot: %v", err)
	}

	// First save establishes a concrete file revision on disk.
	first, err := app.SaveSettings(snap.Revision, map[string]any{"allow_git": false})
	if err != nil || !first.Valid {
		t.Fatalf("initial SaveSettings: res=%+v err=%v", first, err)
	}
	rev := first.NewRevision

	// Two concurrent saves with the same expectedRevision that each mutate config.toml
	// must serialize and produce 1 success + 1 ErrRevisionConflict.
	patches := []map[string]any{
		{"allow_network": false},
		{"allow_gpu": false},
	}
	var wg sync.WaitGroup
	errs := make([]error, len(patches))
	start := make(chan struct{})
	for i := range patches {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = app.SaveSettings(rev, patches[idx])
		}(i)
	}
	close(start)
	wg.Wait()

	var okCount, conflictCount int
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, config.ErrRevisionConflict):
			conflictCount++
		default:
			t.Fatalf("unexpected SaveSettings error: %v", e)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success and 1 revision conflict, got ok=%d conflict=%d errs=%v", okCount, conflictCount, errs)
	}
}

func TestDashboardTeamBoardPostDecodesJSONNumberReplyTo(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.EnableTeamBoard = true

	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()

	actions := app.DashboardActions()
	if actions == nil || actions.TeamBoardPost == nil {
		t.Fatal("expected DashboardActions().TeamBoardPost to be wired")
	}

	ctx := context.Background()
	first, err := actions.TeamBoardPost(ctx, map[string]any{
		"board":  "default",
		"handle": "Operator",
		"body":   "initial message",
	})
	if err != nil {
		t.Fatalf("first TeamBoardPost: %v", err)
	}
	firstMap := toJSONMap(t, first)
	msgMap := firstMap["message"].(map[string]any)
	firstSeq := int64(msgMap["seq"].(float64))

	// Pass reply_to as json.Number (matching dashboard handleJSONPost's dec.UseNumber()).
	reply, err := actions.TeamBoardPost(ctx, map[string]any{
		"board":    "default",
		"handle":   "Operator",
		"body":     "threaded reply",
		"reply_to": json.Number("1"),
	})
	if err != nil {
		t.Fatalf("reply TeamBoardPost: %v", err)
	}
	replyMap := toJSONMap(t, reply)
	replyMsg := replyMap["message"].(map[string]any)
	if got := int64(replyMsg["reply_to"].(float64)); got != firstSeq {
		t.Fatalf("expected reply_to=%d, got %d (full=%+v)", firstSeq, got, replyMsg)
	}
}
