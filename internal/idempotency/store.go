// Package idempotency provides a thread-safe bounded TTL + LRU cache with
// in-flight coalescing for mutating tool calls.
package idempotency

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"
)

const (
	// DefaultMaxEntries is the default maximum number of cached completed results.
	DefaultMaxEntries = 512
	// DefaultTTL is the default time-to-live for cached completed results.
	DefaultTTL = 15 * time.Minute
)

// Key builds a collision-free composite cache key from (principal, toolName, idempotencyKey).
// If idempotencyKey is empty, Key returns "" so Execute bypasses the cache.
func Key(principal, toolName, idempotencyKey string) string {
	if idempotencyKey == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s\x00%d:%s\x00%d:%s",
		len(principal), principal,
		len(toolName), toolName,
		len(idempotencyKey), idempotencyKey,
	)
}

type cacheEntry struct {
	key       string
	result    any
	expiresAt time.Time
}

type inflightCall struct {
	done   chan struct{}
	result any
	err    error
}

// Store is a thread-safe bounded TTL + LRU cache with in-flight coalescing
// for mutating tool calls.
type Store struct {
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu       sync.Mutex
	entries  map[string]*list.Element
	lru      *list.List
	inflight map[string]*inflightCall
}

// New creates a Store bounded to maxEntries with the given TTL.
// Non-positive values default to DefaultMaxEntries (512) and DefaultTTL (15m).
func New(maxEntries int, ttl time.Duration) *Store {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Store{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        time.Now,
		entries:    make(map[string]*list.Element),
		lru:        list.New(),
		inflight:   make(map[string]*inflightCall),
	}
}

// Len returns the number of completed entries currently stored.
func (s *Store) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lru.Len()
}

// Execute runs fn for key, coalescing concurrent in-flight calls and replaying
// non-expired cached successful results. If key is empty, fn runs directly with
// replayed=false. Only successful (err == nil) results are cached.
func (s *Store) Execute(ctx context.Context, key string, fn func() (any, error)) (result any, replayed bool, err error) {
	if s == nil || key == "" {
		res, err := fn()
		return res, false, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	now := s.now()
	if elem, ok := s.entries[key]; ok {
		entry := elem.Value.(*cacheEntry)
		if now.Before(entry.expiresAt) {
			s.lru.MoveToFront(elem)
			res := entry.result
			s.mu.Unlock()
			return res, true, nil
		}
		s.lru.Remove(elem)
		delete(s.entries, key)
	}
	if call, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.result, call.err == nil, call.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	call := &inflightCall{done: make(chan struct{})}
	s.inflight[key] = call
	s.mu.Unlock()

	finished := false
	defer func() {
		if !finished {
			s.mu.Lock()
			if s.inflight[key] == call {
				delete(s.inflight, key)
			}
			s.mu.Unlock()
			call.err = fmt.Errorf("idempotent operation panicked")
			close(call.done)
		}
	}()

	res, fnErr := fn()

	s.mu.Lock()
	if s.inflight[key] == call {
		delete(s.inflight, key)
	}
	if fnErr == nil {
		s.putLocked(key, res, s.now())
	}
	s.mu.Unlock()

	call.result = res
	call.err = fnErr
	finished = true
	close(call.done)
	return res, false, fnErr
}

func (s *Store) putLocked(key string, res any, now time.Time) {
	expiresAt := now.Add(s.ttl)
	if elem, ok := s.entries[key]; ok {
		entry := elem.Value.(*cacheEntry)
		entry.result = res
		entry.expiresAt = expiresAt
		s.lru.MoveToFront(elem)
		return
	}
	for s.lru.Len() >= s.maxEntries {
		tail := s.lru.Back()
		if tail == nil {
			break
		}
		evicted := tail.Value.(*cacheEntry)
		s.lru.Remove(tail)
		delete(s.entries, evicted.key)
	}
	elem := s.lru.PushFront(&cacheEntry{
		key:       key,
		result:    res,
		expiresAt: expiresAt,
	})
	s.entries[key] = elem
}
