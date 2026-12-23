package dispatch_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestLaneRegistryIsolationAndConcurrentPreempt(t *testing.T) {
	reg := dispatch.NewLaneRegistry()
	if got := reg.Epoch("alpha"); got != 0 {
		t.Fatalf("expected uninitialized lane epoch 0, got %d", got)
	}
	if got := reg.Preempt(""); got != 0 {
		t.Fatalf("expected empty lane preempt to return 0, got %d", got)
	}

	emptyCtx, emptyEpoch, emptyRelease := reg.ContextFor(context.Background(), "   ")
	defer emptyRelease()
	if emptyEpoch != 0 || emptyCtx.Err() != nil {
		t.Fatalf("expected passthrough for empty lane, got epoch=%d err=%v", emptyEpoch, emptyCtx.Err())
	}

	ctxAlpha, epochAlpha, relAlpha := reg.ContextFor(context.Background(), "alpha")
	defer relAlpha()
	ctxBeta, epochBeta, relBeta := reg.ContextFor(context.Background(), "beta")
	defer relBeta()

	if epochAlpha != 1 || epochBeta != 1 {
		t.Fatalf("expected initial epochs 1, got alpha=%d beta=%d", epochAlpha, epochBeta)
	}

	next := reg.Preempt("alpha")
	if next != 2 || reg.Epoch("alpha") != 2 {
		t.Fatalf("expected alpha epoch 2 after preempt, got next=%d epoch=%d", next, reg.Epoch("alpha"))
	}
	select {
	case <-ctxAlpha.Done():
	case <-time.After(time.Second):
		t.Fatal("expected alpha context to be canceled by Preempt(alpha)")
	}
	if ctxBeta.Err() != nil || reg.Epoch("beta") != 1 {
		t.Fatalf("beta lane must be unaffected by alpha preempt, err=%v epoch=%d", ctxBeta.Err(), reg.Epoch("beta"))
	}

	var wg sync.WaitGroup
	var canceled atomic.Int64
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			lane := "alpha"
			if id%2 == 1 {
				lane = "beta"
			}
			for range 20 {
				c, _, rel := reg.ContextFor(context.Background(), lane)
				if c.Err() != nil {
					canceled.Add(1)
				}
				if id%4 == 0 {
					reg.Preempt(lane)
				}
				rel()
			}
		}(i)
	}
	wg.Wait()
	if reg.Epoch("alpha") <= 2 {
		t.Fatalf("expected alpha epoch to advance concurrently, got %d", reg.Epoch("alpha"))
	}
}

func TestBatchLosslessPartialCommitOnLanePreemption(t *testing.T) {
	var d *dispatch.Dispatcher
	var executed []string
	var mu sync.Mutex

	backend := func(ctx context.Context, name string, args map[string]any) (any, error) {
		mu.Lock()
		executed = append(executed, args["path"].(string))
		mu.Unlock()
		if args["path"] == "first.txt" {
			d.PreemptLane("lane-a")
		}
		return map[string]any{"ok": true, "path": args["path"]}, nil
	}

	d = testDispatcher(t, backend)
	val, err := d.Call(context.Background(), "batch", map[string]any{
		"lane": "lane-a",
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "first.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "second.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "third.txt"}},
		},
	})
	if err != nil {
		t.Fatalf("batch returned unexpected error: %v", err)
	}

	resp := val.(dispatch.BatchResponse)
	if resp.OK || !resp.PartialOK || !resp.Interrupted {
		t.Fatalf("expected partial interrupted batch response, got %+v", resp)
	}
	if resp.InterruptedAt == nil || *resp.InterruptedAt != 1 {
		t.Fatalf("expected interrupted_at=1, got %v", resp.InterruptedAt)
	}
	if resp.LaneEpoch != 1 {
		t.Fatalf("expected lane_epoch=1, got %d", resp.LaneEpoch)
	}
	if resp.SucceededCount != 1 || resp.FailedCount != 2 {
		t.Fatalf("expected 1 succeeded / 2 failed, got %+v", resp)
	}
	if !resp.Results[0].OK || !resp.Results[1].Skip || !resp.Results[2].Skip {
		t.Fatalf("expected first result preserved and remaining skipped, got %+v", resp.Results)
	}
	if len(executed) != 1 || executed[0] != "first.txt" {
		t.Fatalf("expected only first call executed, got %v", executed)
	}

	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal BatchResponse: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal BatchResponse: %v", err)
	}
	if decoded["interrupted"] != true || decoded["interrupted_at"] != float64(1) || decoded["lane_epoch"] != float64(1) {
		t.Fatalf("unexpected JSON metadata: %+v", decoded)
	}

	if d.IsStopped() {
		t.Fatal("lane preemption must not engage global emergency stop")
	}
	otherVal, err := d.Call(context.Background(), "inspect", map[string]any{
		"name": "file_read",
		"args": map[string]any{"path": "other.txt"},
		"lane": "lane-b",
	})
	if err != nil || otherVal == nil {
		t.Fatalf("unrelated lane-b call failed after lane-a preemption: val=%v err=%v", otherVal, err)
	}

	d.EmergencyStop()
	if !d.IsStopped() {
		t.Fatal("expected global emergency stop to latch")
	}
	if _, err := d.Call(context.Background(), "act", map[string]any{
		"name": "file_write",
		"args": map[string]any{"path": "blocked.txt", "content": "x"},
	}); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop after EmergencyStop, got %v", err)
	}
}
