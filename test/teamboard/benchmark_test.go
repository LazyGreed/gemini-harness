package teamboard_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func setupTeamBoardBench(b *testing.B, msgCount int) (*teamboard.Manager, string) {
	b.Helper()
	mgr, err := teamboard.New(b.TempDir(), teamboard.Options{
		MaxMessages: msgCount + 100,
	})
	if err != nil {
		b.Fatalf("teamboard.New: %v", err)
	}
	b.Cleanup(func() { _ = mgr.Close() })

	ctx := context.Background()
	joinRes, err := mgr.Call(ctx, "agent-bench@local", "", map[string]any{
		"action": "join",
		"board":  "bench",
		"handle": "bench-worker",
	})
	if err != nil {
		b.Fatalf("join: %v", err)
	}
	pid := joinRes.(map[string]any)["participant_id"].(string)

	for i := 0; i < msgCount; i++ {
		if _, err := mgr.OperatorPostEx("bench", "Operator", fmt.Sprintf("message payload %d", i), "message", "", 0); err != nil {
			b.Fatalf("OperatorPostEx %d: %v", i, err)
		}
	}
	return mgr, pid
}

func BenchmarkTeamBoardReadByCursor(b *testing.B) {
	const msgCount = 500
	mgr, pid := setupTeamBoardBench(b, msgCount)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := mgr.Call(ctx, "agent-bench@local", "", map[string]any{
			"action":         "read",
			"board":          "bench",
			"participant_id": pid,
			"cursor":         int64(msgCount - 10),
			"limit":          10,
		})
		if err != nil || res == nil {
			b.Fatalf("read failed: %v", err)
		}
	}
}

func BenchmarkTeamBoardDrainPingsIdle(b *testing.B) {
	const msgCount = 500
	mgr, _ := setupTeamBoardBench(b, msgCount)
	// Advance inbox cursor past existing messages.
	_ = mgr.DrainPings("agent-bench@local")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := mgr.DrainPings("agent-bench@local"); got != "" {
			b.Fatalf("expected idle empty drain, got %q", got)
		}
	}
}

func BenchmarkTeamBoardDrainPingsUnknownPrincipal(b *testing.B) {
	mgr, _ := setupTeamBoardBench(b, 100)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := mgr.DrainPings("other-principal@local"); got != "" {
			b.Fatalf("expected empty drain, got %q", got)
		}
	}
}
