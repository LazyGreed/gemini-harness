package teamboard_test

import (
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func TestAnchorURIRoundTrip(t *testing.T) {
	uri, err := teamboard.FormatAnchorURI("fintech-ocr", 42)
	if err != nil {
		t.Fatalf("FormatAnchorURI: %v", err)
	}
	if uri != "board://fintech-ocr/msg/42" {
		t.Fatalf("unexpected URI: %s", uri)
	}
	board, seq, err := teamboard.ParseAnchorURI(uri)
	if err != nil || board != "fintech-ocr" || seq != 42 {
		t.Fatalf("ParseAnchorURI mismatch: board=%q seq=%d err=%v", board, seq, err)
	}
}

func TestQuestionQueueAsyncLifecycle(t *testing.T) {
	dir := t.TempDir()
	q, err := teamboard.NewQuestionQueue(dir, nil)
	if err != nil {
		t.Fatalf("NewQuestionQueue: %v", err)
	}
	res, err := q.AskUser("default", "Worker-A", "Deploy to staging?", []string{"yes", "no"})
	if err != nil {
		t.Fatalf("AskUser: %v", err)
	}
	if res.Status != "queued_async" || res.QuestionID == "" {
		t.Fatalf("unexpected AskUserResult: %+v", res)
	}
	answered, err := q.AnswerQuestion(res.QuestionID, "yes")
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if answered.Status != teamboard.QuestionAnswered || answered.Answer != "yes" {
		t.Fatalf("unexpected answered item: %+v", answered)
	}
	// Reload from disk to verify persistence.
	q2, err := teamboard.NewQuestionQueue(dir, nil)
	if err != nil {
		t.Fatalf("reload queue: %v", err)
	}
	items := q2.ListQuestions("default", teamboard.QuestionAnswered)
	if len(items) != 1 || items[0].ID != res.QuestionID {
		t.Fatalf("expected 1 persisted answered question, got %+v", items)
	}
}

func TestTriggerEngineFiveClasses(t *testing.T) {
	eng := teamboard.NewTriggerEngine()
	rules := []teamboard.TriggerRule{
		{ID: "r1", Class: teamboard.TriggerMention, Pattern: "master", Target: "master", Enabled: true},
		{ID: "r2", Class: teamboard.TriggerKeywordRegex, Pattern: `^/(handoff|abort)\b`, Target: "router", Enabled: true},
		{ID: "r3", Class: teamboard.TriggerTaskLifecycle, Pattern: "worker_done", Target: "master", Enabled: true},
		{ID: "r4", Class: teamboard.TriggerScheduleProbe, Pattern: "tick", Target: "watchdog", Enabled: true},
		{ID: "r5", Class: teamboard.TriggerWebhook, Pattern: "ci_failed", Target: "fixer", Enabled: true},
	}
	for _, r := range rules {
		if err := eng.AddRule(r); err != nil {
			t.Fatalf("AddRule %s: %v", r.ID, err)
		}
	}
	if m := eng.Evaluate(teamboard.TriggerEvent{Class: teamboard.TriggerMention, Payload: "ping @Master"}); len(m) != 1 {
		t.Fatalf("expected mention match, got %d", len(m))
	}
	if m := eng.Evaluate(teamboard.TriggerEvent{Class: teamboard.TriggerKeywordRegex, Payload: "/handoff worker-b"}); len(m) != 1 {
		t.Fatalf("expected regex match, got %d", len(m))
	}
	if m := eng.Evaluate(teamboard.TriggerEvent{Class: teamboard.TriggerTaskLifecycle, Payload: "worker_done"}); len(m) != 1 {
		t.Fatalf("expected lifecycle match, got %d", len(m))
	}
	if m := eng.Evaluate(teamboard.TriggerEvent{Class: teamboard.TriggerScheduleProbe, Payload: "tick"}); len(m) != 1 {
		t.Fatalf("expected schedule match, got %d", len(m))
	}
	if m := eng.Evaluate(teamboard.TriggerEvent{Class: teamboard.TriggerWebhook, Payload: "ci_failed"}); len(m) != 1 {
		t.Fatalf("expected webhook match, got %d", len(m))
	}
}

func TestRelayBreakerSoftHardAndOscillation(t *testing.T) {
	b := teamboard.NewRelayBreaker(3, 5)
	if d, _ := b.RecordStep("step-a"); d != teamboard.RelayContinue {
		t.Fatalf("step 1 expected CONTINUE, got %s", d)
	}
	if d, _ := b.RecordStep("step-b"); d != teamboard.RelayContinue {
		t.Fatalf("step 2 expected CONTINUE, got %s", d)
	}
	if d, _ := b.RecordStep("step-c"); d != teamboard.RelayFinalize {
		t.Fatalf("step 3 expected FINALIZE at soft limit, got %s", d)
	}

	// Duplicate consecutive dispatch trips breaker immediately.
	b2 := teamboard.NewRelayBreaker(10, 50)
	b2.RecordStep("same-payload")
	if d, _ := b2.RecordStep("same-payload"); d != teamboard.RelayTripBreaker {
		t.Fatalf("expected TRIP_BREAKER on duplicate dispatch, got %s", d)
	}
}

func TestLockedMasterRoutingAndPolicySentinel(t *testing.T) {
	cfg := teamboard.BoardModeConfig{Mode: teamboard.BoardModeLockedMaster, MasterHandle: "Lead"}
	if got := teamboard.RouteHumanMessage(cfg, "please check build"); got != "Lead" {
		t.Fatalf("expected Lead, got %q", got)
	}
	if got := teamboard.RouteHumanMessage(cfg, "@Worker-B run tests"); got != "Worker-B" {
		t.Fatalf("expected Worker-B, got %q", got)
	}

	ps := teamboard.NewPolicySentinel()
	tok, err := ps.RotateToken("default")
	if err != nil {
		t.Fatalf("RotateToken: %v", err)
	}
	if ps.Acknowledge("default", "p1", "wrong-token") {
		t.Fatalf("expected wrong token to fail")
	}
	if !ps.Acknowledge("default", "p1", tok) || !ps.IsAcknowledged("default", "p1") {
		t.Fatalf("expected valid token to acknowledge")
	}
	// Concurrent race check.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ps.IsAcknowledged("default", "p1")
		}()
	}
	wg.Wait()
}
