package dispatch

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
)

// LaneSnapshot reports the current preemption epoch and active call count for a tracked lane.
type LaneSnapshot struct {
	Lane   string `json:"lane"`
	Epoch  uint64 `json:"epoch"`
	Active int    `json:"active"`
}

const defaultMaxIdleLanes = 256

type laneEntry struct {
	epoch    uint64
	nextID   uint64
	lastUsed uint64
	children map[uint64]context.CancelFunc
}

// LaneRegistry tracks per-lane monotonic preemption epochs and cancellable
// child contexts. Preempting one lane synchronously cancels only active
// contexts belonging to prior epochs of that lane and never affects other
// lanes or the global Dispatcher emergency stop latch.
type LaneRegistry struct {
	mu           sync.Mutex
	lanes        map[string]*laneEntry
	accessSeq    uint64
	maxIdleLanes int
}

// NewLaneRegistry creates an empty LaneRegistry with bounded idle lane retention.
func NewLaneRegistry() *LaneRegistry {
	return &LaneRegistry{
		lanes:        make(map[string]*laneEntry),
		maxIdleLanes: defaultMaxIdleLanes,
	}
}

func normalizeLane(lane string) string {
	return strings.TrimSpace(lane)
}

func (r *LaneRegistry) maxIdleLocked() int {
	if r.maxIdleLanes <= 0 {
		return defaultMaxIdleLanes
	}
	return r.maxIdleLanes
}

func (r *LaneRegistry) evictIdleLocked(keep string) {
	limit := r.maxIdleLocked()
	for len(r.lanes) > limit {
		var (
			victimKey  string
			victimUsed uint64
			found      bool
		)
		for name, e := range r.lanes {
			if name == keep || len(e.children) > 0 {
				continue
			}
			if !found || e.lastUsed < victimUsed {
				victimKey = name
				victimUsed = e.lastUsed
				found = true
			}
		}
		if !found {
			return
		}
		delete(r.lanes, victimKey)
	}
}

func (r *LaneRegistry) entryLocked(norm string) *laneEntry {
	r.accessSeq++
	e, ok := r.lanes[norm]
	if !ok {
		e = &laneEntry{
			epoch:    1,
			lastUsed: r.accessSeq,
			children: make(map[uint64]context.CancelFunc),
		}
		r.lanes[norm] = e
		r.evictIdleLocked(norm)
		return e
	}
	e.lastUsed = r.accessSeq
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
				if len(cur.children) == 0 && len(r.lanes) > r.maxIdleLocked() {
					r.evictIdleLocked("")
				}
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
	r.accessSeq++
	e, ok := r.lanes[norm]
	if !ok {
		e = &laneEntry{
			epoch:    1,
			lastUsed: r.accessSeq,
			children: make(map[uint64]context.CancelFunc),
		}
		r.lanes[norm] = e
		r.evictIdleLocked(norm)
		next := e.epoch
		r.mu.Unlock()
		return next
	}
	e.lastUsed = r.accessSeq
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

// Len returns the number of tracked lane entries currently retained in the registry.
func (r *LaneRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.lanes)
}

// Snapshot returns a deterministically sorted slice of currently tracked lanes,
// their monotonic epochs, and active call counts.
func (r *LaneRegistry) Snapshot() []LaneSnapshot {
	if r == nil {
		return []LaneSnapshot{}
	}
	r.mu.Lock()
	out := make([]LaneSnapshot, 0, len(r.lanes))
	for name, e := range r.lanes {
		out = append(out, LaneSnapshot{
			Lane:   name,
			Epoch:  e.epoch,
			Active: len(e.children),
		})
	}
	r.mu.Unlock()
	slices.SortFunc(out, func(a, b LaneSnapshot) int {
		return cmp.Compare(a.Lane, b.Lane)
	})
	return out
}
