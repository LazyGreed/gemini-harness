// Package idempotency provides a thread-safe bounded TTL + LRU cache with
// in-flight coalescing for mutating tool calls.
package idempotency

import (
	"bufio"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxEntries is the default maximum number of cached completed results.
	DefaultMaxEntries = 512
	// DefaultTTL is the default time-to-live for cached completed results.
	DefaultTTL = 15 * time.Minute
)

// ErrConflict is returned when an idempotency key is reused with different arguments.
var ErrConflict = errors.New("idempotency_key reused with different arguments")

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

// RequestHash deterministically serializes (name, args) using canonical JSON
// (encoding/json sorts map keys) and returns its hex-encoded SHA-256 digest.
func RequestHash(name string, args any) string {
	payload := struct {
		Name string `json:"name"`
		Args any    `json:"args"`
	}{
		Name: name,
		Args: args,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(fmt.Sprintf("%s\x00%#v", name, args))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type cacheEntry struct {
	key         string
	result      any
	requestHash string
	expiresAt   time.Time
}

type inflightCall struct {
	done        chan struct{}
	requestHash string
	result      any
	err         error
}

type walRecord struct {
	Key         string    `json:"key"`
	Result      any       `json:"result"`
	RequestHash string    `json:"request_hash,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Store is a thread-safe bounded TTL + LRU cache with in-flight coalescing
// for mutating tool calls.
type Store struct {
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	walPath  string
	walLines int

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

// NewPersistent creates a Store backed by a bounded JSONL WAL file at walPath.
// Unexpired entries from an existing WAL are replayed into the LRU cache.
// If walPath is empty, the returned store behaves identically to New.
func NewPersistent(walPath string, maxEntries int, ttl time.Duration) (*Store, error) {
	s := New(maxEntries, ttl)
	walPath = strings.TrimSpace(walPath)
	if walPath == "" {
		return s, nil
	}
	if dir := filepath.Dir(walPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create idempotency wal dir: %w", err)
		}
	}
	s.walPath = walPath
	if err := s.replayWAL(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) replayWAL() error {
	f, err := os.Open(s.walPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open idempotency wal: %w", err)
	}
	defer f.Close()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lines := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lines++
		var rec walRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Key == "" {
			continue
		}
		if !now.Before(rec.ExpiresAt) {
			continue
		}
		s.putAtLocked(rec.Key, rec.Result, rec.RequestHash, rec.ExpiresAt)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read idempotency wal: %w", err)
	}
	s.walLines = lines
	if s.walLines > 2*s.maxEntries {
		_ = s.compactLocked(now)
	}
	return nil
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
	return s.ExecuteWithHash(ctx, key, "", fn)
}

// ExecuteWithHash runs fn for key with request-hash conflict validation.
// When an unexpired cached entry or in-flight call exists for key with a
// different non-empty request hash, ExecuteWithHash returns ErrConflict without
// executing fn.
func (s *Store) ExecuteWithHash(ctx context.Context, key, reqHash string, fn func() (any, error)) (result any, replayed bool, err error) {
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
			if entry.requestHash != "" && reqHash != "" && entry.requestHash != reqHash {
				s.mu.Unlock()
				return nil, false, ErrConflict
			}
			s.lru.MoveToFront(elem)
			res := entry.result
			s.mu.Unlock()
			return res, true, nil
		}
		s.lru.Remove(elem)
		delete(s.entries, key)
	}
	if call, ok := s.inflight[key]; ok {
		if call.requestHash != "" && reqHash != "" && call.requestHash != reqHash {
			s.mu.Unlock()
			return nil, false, ErrConflict
		}
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.result, call.err == nil, call.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	call := &inflightCall{
		done:        make(chan struct{}),
		requestHash: reqHash,
	}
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
		now := s.now()
		expiresAt := now.Add(s.ttl)
		s.putAtLocked(key, res, reqHash, expiresAt)
		if s.walPath != "" {
			s.persistLocked(key, res, reqHash, expiresAt, now)
		}
	}
	s.mu.Unlock()

	call.result = res
	call.err = fnErr
	finished = true
	close(call.done)
	return res, false, fnErr
}

func (s *Store) putLocked(key string, res any, reqHash string, now time.Time) {
	s.putAtLocked(key, res, reqHash, now.Add(s.ttl))
}

func (s *Store) putAtLocked(key string, res any, reqHash string, expiresAt time.Time) {
	if elem, ok := s.entries[key]; ok {
		entry := elem.Value.(*cacheEntry)
		entry.result = res
		entry.requestHash = reqHash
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
		key:         key,
		result:      res,
		requestHash: reqHash,
		expiresAt:   expiresAt,
	})
	s.entries[key] = elem
}

func (s *Store) persistLocked(key string, res any, reqHash string, expiresAt, now time.Time) {
	raw, err := json.Marshal(walRecord{
		Key:         key,
		Result:      res,
		RequestHash: reqHash,
		ExpiresAt:   expiresAt,
	})
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.walPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, writeErr := f.Write(append(raw, '\n'))
	_ = f.Close()
	if writeErr != nil {
		return
	}
	s.walLines++
	if s.walLines > 2*s.maxEntries {
		_ = s.compactLocked(now)
	}
}

func (s *Store) compactLocked(now time.Time) error {
	dir := filepath.Dir(s.walPath)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, ".idempotency-wal-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}

	written := 0
	for elem := s.lru.Back(); elem != nil; {
		prev := elem.Prev()
		entry := elem.Value.(*cacheEntry)
		if !now.Before(entry.expiresAt) {
			s.lru.Remove(elem)
			delete(s.entries, entry.key)
			elem = prev
			continue
		}
		raw, err := json.Marshal(walRecord{
			Key:         entry.key,
			Result:      entry.result,
			RequestHash: entry.requestHash,
			ExpiresAt:   entry.expiresAt,
		})
		if err == nil {
			if _, err := tmp.Write(append(raw, '\n')); err != nil {
				_ = tmp.Close()
				return err
			}
			written++
		}
		elem = prev
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.walPath); err != nil {
		return err
	}
	cleanupTmp = false
	s.walLines = written
	return nil
}
