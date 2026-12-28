package dispatch_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func TestParallelBatchSetsInterruptedOnLanePreemption(t *testing.T) {
	var d *dispatch.Dispatcher
	backend := func(ctx context.Context, name string, args map[string]any) (any, error) {
		path, _ := args["path"].(string)
		if path == "p0.txt" {
			d.PreemptLane("lane-par")
			return map[string]any{"ok": true, "path": path}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	d = testDispatcher(t, backend)
	val, err := d.Call(context.Background(), "batch", map[string]any{
		"lane":     "lane-par",
		"parallel": true,
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "p0.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "p1.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "p2.txt"}},
		},
	})
	if err != nil {
		t.Fatalf("parallel batch returned unexpected error: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if !resp.Interrupted {
		t.Fatalf("expected Interrupted=true on preempted parallel batch, got %+v", resp)
	}
	if resp.InterruptedAt == nil {
		t.Fatalf("expected non-nil InterruptedAt on preempted parallel batch, got %+v", resp)
	}
	if resp.LaneEpoch != 1 {
		t.Fatalf("expected LaneEpoch=1, got %d", resp.LaneEpoch)
	}
}

func TestParallelBatchInterruptedAtIgnoresUnrelatedError(t *testing.T) {
	var d *dispatch.Dispatcher
	var entered atomic.Int32
	allEntered := make(chan struct{})

	backend := func(ctx context.Context, name string, args map[string]any) (any, error) {
		if entered.Add(1) == 3 {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-time.After(2 * time.Second):
			return nil, errors.New("barrier timeout")
		}
		path, _ := args["path"].(string)
		switch path {
		case "p0.txt":
			return nil, errors.New("not found")
		case "p1.txt":
			d.PreemptLane("lane-par-err")
			return map[string]any{"ok": true, "path": path}, nil
		case "p2.txt":
			<-ctx.Done()
			return nil, ctx.Err()
		default:
			return nil, fmt.Errorf("unexpected path %s", path)
		}
	}

	d = testDispatcher(t, backend)
	val, err := d.Call(context.Background(), "batch", map[string]any{
		"lane":     "lane-par-err",
		"parallel": true,
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "p0.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "p1.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "p2.txt"}},
		},
	})
	if err != nil {
		t.Fatalf("parallel batch returned unexpected error: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if !resp.Interrupted {
		t.Fatalf("expected Interrupted=true, got %+v", resp)
	}
	if resp.InterruptedAt == nil || *resp.InterruptedAt != 2 {
		t.Fatalf("expected InterruptedAt=2 (not unrelated failure at 0), got %v (results=%+v)", resp.InterruptedAt, resp.Results)
	}
	if resp.Results[0].Skip || resp.Results[1].Skip || resp.Results[2].Skip {
		t.Fatalf("expected no skipped entries after barrier, got %+v", resp.Results)
	}
}

func TestParallelBatchInterruptedAtDeadlineExceeded(t *testing.T) {
	var entered atomic.Int32
	allEntered := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	backend := func(ctx context.Context, name string, args map[string]any) (any, error) {
		if entered.Add(1) == 3 {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-time.After(2 * time.Second):
			return nil, errors.New("barrier timeout")
		}
		path, _ := args["path"].(string)
		switch path {
		case "d0.txt":
			return nil, errors.New("not found")
		case "d1.txt":
			return map[string]any{"ok": true, "path": path}, nil
		case "d2.txt":
			<-ctx.Done()
			return nil, ctx.Err()
		default:
			return nil, fmt.Errorf("unexpected path %s", path)
		}
	}

	d := testDispatcher(t, backend)
	val, err := d.Call(ctx, "batch", map[string]any{
		"lane":     "lane-par-deadline",
		"parallel": true,
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "d0.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "d1.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "d2.txt"}},
		},
	})
	if err != nil {
		t.Fatalf("parallel batch returned unexpected error: %v", err)
	}
	resp := val.(dispatch.BatchResponse)
	if !resp.Interrupted {
		t.Fatalf("expected Interrupted=true on deadline exceeded, got %+v", resp)
	}
	if resp.InterruptedAt == nil || *resp.InterruptedAt != 2 {
		t.Fatalf("expected InterruptedAt=2 (not unrelated failure at 0), got %v (results=%+v)", resp.InterruptedAt, resp.Results)
	}
	if resp.Results[0].Skip || resp.Results[1].Skip || resp.Results[2].Skip {
		t.Fatalf("expected no skipped entries after barrier, got %+v", resp.Results)
	}
}

func TestLaneRegistryEvictsIdleLanes(t *testing.T) {
	reg := dispatch.NewLaneRegistry()
	activeCtx, activeEpoch, releaseActive := reg.ContextFor(context.Background(), "active-lane")
	defer releaseActive()
	if activeEpoch != 1 {
		t.Fatalf("expected active-lane epoch 1, got %d", activeEpoch)
	}

	for i := range 320 {
		_, _, rel := reg.ContextFor(context.Background(), fmt.Sprintf("dynamic-%d", i))
		rel()
	}
	if got := reg.Len(); got > 257 {
		t.Fatalf("expected idle lane entries to be bounded, got %d", got)
	}
	if got := reg.Epoch("active-lane"); got != 1 {
		t.Fatalf("active lane must not be evicted while held, got epoch %d", got)
	}
	if next := reg.Preempt("active-lane"); next != 2 {
		t.Fatalf("expected active-lane preempt to advance to epoch 2, got %d", next)
	}
	select {
	case <-activeCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected active-lane context to be canceled after Preempt")
	}
}

func TestLaneSnapshotsAndNilSafety(t *testing.T) {
	var nilReg *dispatch.LaneRegistry
	if got := nilReg.Snapshot(); got == nil || len(got) != 0 {
		t.Fatalf("expected empty non-nil snapshot for nil LaneRegistry, got %#v", got)
	}
	var nilDisp *dispatch.Dispatcher
	if got := nilDisp.LaneSnapshots(); got == nil || len(got) != 0 {
		t.Fatalf("expected empty non-nil snapshot for nil Dispatcher, got %#v", got)
	}
	if got := nilDisp.LaneEpoch("alpha"); got != 0 {
		t.Fatalf("expected epoch 0 for nil Dispatcher, got %d", got)
	}
	if got := nilDisp.PreemptLane("alpha"); got != 0 {
		t.Fatalf("expected preempt 0 for nil Dispatcher, got %d", got)
	}

	reg := dispatch.NewLaneRegistry()
	ctxA, _, relA := reg.ContextFor(context.Background(), "zeta")
	_, _, relB := reg.ContextFor(context.Background(), "alpha")
	defer relA()
	defer relB()

	snaps := reg.Snapshot()
	if len(snaps) != 2 || snaps[0].Lane != "alpha" || snaps[0].Epoch != 1 || snaps[0].Active != 1 ||
		snaps[1].Lane != "zeta" || snaps[1].Epoch != 1 || snaps[1].Active != 1 {
		t.Fatalf("unexpected sorted snapshots: %+v", snaps)
	}
	if next := reg.Preempt("zeta"); next != 2 {
		t.Fatalf("expected zeta epoch 2, got %d", next)
	}
	<-ctxA.Done()
	snaps = reg.Snapshot()
	if snaps[1].Lane != "zeta" || snaps[1].Epoch != 2 || snaps[1].Active != 0 {
		t.Fatalf("expected zeta epoch=2 active=0 after preempt, got %+v", snaps)
	}

	relB()
	snaps = reg.Snapshot()
	if snaps[0].Lane != "alpha" || snaps[0].Epoch != 1 || snaps[0].Active != 0 {
		t.Fatalf("expected alpha active=0 after release, got %+v", snaps)
	}

	d := testDispatcher(t, func(context.Context, string, map[string]any) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	if got := d.LaneSnapshots(); got == nil || len(got) != 0 {
		t.Fatalf("expected empty non-nil Dispatcher snapshots initially, got %#v", got)
	}
	if next := d.PreemptLane("beta"); next != 1 || d.LaneEpoch("beta") != 1 {
		t.Fatalf("expected initial preempt epoch 1, got next=%d epoch=%d", next, d.LaneEpoch("beta"))
	}
	if next := d.PreemptLane("alpha"); next != 1 {
		t.Fatalf("expected initial preempt epoch 1 for alpha, got %d", next)
	}
	dSnaps := d.LaneSnapshots()
	if len(dSnaps) != 2 || dSnaps[0].Lane != "alpha" || dSnaps[1].Lane != "beta" || dSnaps[0].Epoch != 1 || dSnaps[1].Epoch != 1 {
		t.Fatalf("unexpected Dispatcher.LaneSnapshots: %+v", dSnaps)
	}
}
