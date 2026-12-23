package dispatch

import (
	"context"
	"strings"
	"sync"
)

type laneEntry struct {
	epoch    uint64
	nextID   uint64
	children map[uint64]context.CancelFunc
}

// LaneRegistry tracks per-lane monotonic preemption epochs and cancellable
// child contexts. Preempting one lane synchronously cancels only active
// contexts belonging to prior epochs of that lane and never affects other
// lanes or the global Dispatcher emergency stop latch.
type LaneRegistry struct {
	mu    sync.Mutex
	lanes map[string]*laneEntry
}

// NewLaneRegistry creates an empty LaneRegistry.
func NewLaneRegistry() *LaneRegistry {
	return &LaneRegistry{
		lanes: make(map[string]*laneEntry),
	}
}

func normalizeLane(lane string) string {
	return strings.TrimSpace(lane)
}

func (r *LaneRegistry) entryLocked(norm string) *laneEntry {
	e, ok := r.lanes[norm]
	if !ok {
		e = &laneEntry{
			epoch:    1,
			children: make(map[uint64]context.CancelFunc),
		}
		r.lanes[norm] = e
	}
	return e
}

// ContextFor returns a derived context tied to the lane's current epoch, the
// epoch number at acquisition time, and a release function that detaches the
// child cancel handle and cancels the derived context.
//
// If lane (after trimming whitespace) is empty, ContextFor returns
// (parent, 0, func() {}) without allocating or registering a lane.
func (r *LaneRegistry) ContextFor(parent context.Context, lane string) (context.Context, uint64, func()) {
	if r == nil {
		return parent, 0, func() {}
	}
	norm := normalizeLane(lane)
	if norm == "" {
		return parent, 0, func() {}
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)

	r.mu.Lock()
	e := r.entryLocked(norm)
	epoch := e.epoch
	e.nextID++
	id := e.nextID
	e.children[id] = cancel
	r.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			r.mu.Lock()
			if cur, ok := r.lanes[norm]; ok && cur.epoch == epoch {
				delete(cur.children, id)
			}
			r.mu.Unlock()
			cancel()
		})
	}
	return ctx, epoch, release
}

// Preempt atomically increments the lane's monotonic epoch and synchronously
// cancels all active contexts belonging to prior epochs for that lane. Other
// lanes and global emergency stop state are unaffected.
//
// Preempting an empty lane is a no-op and returns 0.
func (r *LaneRegistry) Preempt(lane string) uint64 {
	if r == nil {
		return 0
	}
	norm := normalizeLane(lane)
	if norm == "" {
		return 0
	}
	r.mu.Lock()
	e, ok := r.lanes[norm]
	if !ok {
		e = &laneEntry{
			epoch:    1,
			children: make(map[uint64]context.CancelFunc),
		}
		r.lanes[norm] = e
		next := e.epoch
		r.mu.Unlock()
		return next
	}
	oldChildren := e.children
	e.epoch++
	e.children = make(map[uint64]context.CancelFunc)
	next := e.epoch
	r.mu.Unlock()

	for _, cancel := range oldChildren {
		cancel()
	}
	return next
}

// Epoch returns the current monotonic epoch for lane, or 0 if the lane is
// empty or has not yet been initialized.
func (r *LaneRegistry) Epoch(lane string) uint64 {
	if r == nil {
		return 0
	}
	norm := normalizeLane(lane)
	if norm == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.lanes[norm]; ok {
		return e.epoch
	}
	return 0
}
