package quarantine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	storeSchemaVersion = 1
	maxStoreFileBytes  = 8 << 20
)

type pinID struct {
	kind ContractKind
	key  string
}

type persistedStore struct {
	Version int           `json:"version"`
	Pins    []ContractPin `json:"pins"`
}

// Store is a goroutine-safe, atomically persisted store of pinned contract hashes.
type Store struct {
	mu     sync.Mutex
	path   string
	policy FirstSeenPolicy
	pins   map[pinID]ContractPin
}

// OpenStore loads an existing contract pin store from path or initializes an empty store.
// If policy is empty, it defaults to PolicyAutoBaseline.
func OpenStore(path string, policy FirstSeenPolicy) (*Store, error) {
	if strings.ContainsRune(path, 0) || strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: store path is required", safefs.ErrInvalidPath)
	}
	if policy == "" {
		policy = PolicyAutoBaseline
	}
	if !policy.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidPolicy, policy)
	}

	cleaned := filepath.Clean(path)
	s := &Store{
		path:   cleaned,
		policy: policy,
		pins:   make(map[pinID]ContractPin),
	}

	var data []byte
	readErr := s.withFileLock(false, func() error {
		var rErr error
		data, rErr = readStoreFileStrict(cleaned)
		return rErr
	})
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("quarantine: read store %q: %w", cleaned, readErr)
	}

	var doc persistedStore
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("quarantine: decode store %q: %w", cleaned, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("quarantine: decode store %q: trailing JSON value", cleaned)
		}
		return nil, fmt.Errorf("quarantine: decode store %q: %w", cleaned, err)
	}

	for _, pin := range doc.Pins {
		if !pin.Kind.Valid() {
			return nil, fmt.Errorf("%w: %q", ErrInvalidKind, pin.Kind)
		}
		if strings.TrimSpace(pin.Key) == "" {
			return nil, ErrInvalidKey
		}
		if !pin.State.Valid() {
			return nil, fmt.Errorf("%w: %q", ErrInvalidState, pin.State)
		}
		id := pinID{kind: pin.Kind, key: pin.Key}
		s.pins[id] = clonePin(pin)
	}

	return s, nil
}

// Evaluate hashes snap, updates or creates its pin according to the store's policy,
// persists any changes atomically, and returns the resulting ContractPin.
func (s *Store) Evaluate(snap ContractSnapshot) (ContractPin, error) {
	hash, err := CanonicalHash(snap)
	if err != nil {
		return ContractPin{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	id := pinID{kind: snap.Kind, key: snap.Key}
	now := time.Now().UTC()
	existing, exists := s.pins[id]

	if !exists {
		pin := ContractPin{
			Kind:            snap.Kind,
			Key:             snap.Key,
			Source:          snap.Source,
			CurrentHash:     hash,
			CurrentSnapshot: cloneSnapshot(snap),
			FirstSeenAt:     now,
			UpdatedAt:       now,
		}
		if s.policy == PolicyAutoBaseline {
			approvedCopy := cloneSnapshot(snap)
			approvedAt := now
			pin.State = StateApproved
			pin.ApprovedHash = hash
			pin.ApprovedSnapshot = &approvedCopy
			pin.ApprovedAt = &approvedAt
		} else {
			pin.State = StatePending
		}

		s.pins[id] = pin
		if err := s.persistLocked(); err != nil {
			delete(s.pins, id)
			return ContractPin{}, err
		}
		return clonePin(pin), nil
	}

	prev := clonePin(existing)
	pin := existing

	switch {
	case pin.ApprovedHash != "" && hash == pin.ApprovedHash:
		if pin.State == StateApproved &&
			pin.CurrentHash == hash &&
			pin.Source == snap.Source &&
			snapshotsEqual(pin.CurrentSnapshot, snap) {
			return clonePin(pin), nil
		}
		pin.State = StateApproved
		pin.Source = snap.Source
		pin.CurrentHash = hash
		pin.CurrentSnapshot = cloneSnapshot(snap)
		pin.UpdatedAt = now
	case pin.ApprovedHash != "":
		pin.State = StateChanged
		pin.Source = snap.Source
		pin.CurrentHash = hash
		pin.CurrentSnapshot = cloneSnapshot(snap)
		pin.UpdatedAt = now
	default:
		pin.State = StatePending
		pin.Source = snap.Source
		pin.CurrentHash = hash
		pin.CurrentSnapshot = cloneSnapshot(snap)
		pin.UpdatedAt = now
	}

	s.pins[id] = pin
	if err := s.persistLocked(); err != nil {
		s.pins[id] = prev
		return ContractPin{}, err
	}
	return clonePin(pin), nil
}

// Approve promotes a pending or changed contract pin to StateApproved and persists atomically.
func (s *Store) Approve(kind ContractKind, key string) (ContractPin, error) {
	if !kind.Valid() {
		return ContractPin{}, fmt.Errorf("%w: %q", ErrInvalidKind, kind)
	}
	if strings.TrimSpace(key) == "" {
		return ContractPin{}, ErrInvalidKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	id := pinID{kind: kind, key: key}
	existing, ok := s.pins[id]
	if !ok {
		return ContractPin{}, fmt.Errorf("%w: %s/%s", ErrNotFound, kind, key)
	}

	prev := clonePin(existing)
	now := time.Now().UTC()
	approvedCopy := cloneSnapshot(existing.CurrentSnapshot)

	pin := existing
	pin.State = StateApproved
	pin.ApprovedHash = pin.CurrentHash
	pin.ApprovedSnapshot = &approvedCopy
	pin.ApprovedAt = &now
	pin.UpdatedAt = now

	s.pins[id] = pin
	if err := s.persistLocked(); err != nil {
		s.pins[id] = prev
		return ContractPin{}, err
	}
	return clonePin(pin), nil
}

// ApproveAll approves all pending or changed pins (filtered by kind if non-empty)
// and persists once atomically. It returns the number of pins promoted.
func (s *Store) ApproveAll(kind ContractKind) (int, error) {
	if kind != "" && !kind.Valid() {
		return 0, fmt.Errorf("%w: %q", ErrInvalidKind, kind)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	rollback := make(map[pinID]ContractPin)

	for id, existing := range s.pins {
		if kind != "" && existing.Kind != kind {
			continue
		}
		if existing.State == StateApproved {
			continue
		}
		rollback[id] = clonePin(existing)

		approvedCopy := cloneSnapshot(existing.CurrentSnapshot)
		approvedAt := now
		pin := existing
		pin.State = StateApproved
		pin.ApprovedHash = pin.CurrentHash
		pin.ApprovedSnapshot = &approvedCopy
		pin.ApprovedAt = &approvedAt
		pin.UpdatedAt = now
		s.pins[id] = pin
	}

	if len(rollback) == 0 {
		return 0, nil
	}

	if err := s.persistLocked(); err != nil {
		for id, prev := range rollback {
			s.pins[id] = prev
		}
		return 0, err
	}
	return len(rollback), nil
}

// Diff returns a deterministic diff between the approved and current snapshots of a pinned contract.
func (s *Store) Diff(kind ContractKind, key string) (ContractDiff, error) {
	if !kind.Valid() {
		return ContractDiff{}, fmt.Errorf("%w: %q", ErrInvalidKind, kind)
	}
	if strings.TrimSpace(key) == "" {
		return ContractDiff{}, ErrInvalidKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	pin, ok := s.pins[pinID{kind: kind, key: key}]
	if !ok {
		return ContractDiff{}, fmt.Errorf("%w: %s/%s", ErrNotFound, kind, key)
	}
	return computeContractDiff(pin), nil
}

// List returns a deterministic slice of pins sorted by (Kind, Key).
// If kind is non-empty, only pins of that kind are returned.
// If onlyQuarantined is true, only non-approved (pending or changed) pins are returned.
func (s *Store) List(kind ContractKind, onlyQuarantined bool) []ContractPin {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]ContractPin, 0, len(s.pins))
	for _, pin := range s.pins {
		if kind != "" && pin.Kind != kind {
			continue
		}
		if onlyQuarantined && !pin.State.IsQuarantined() {
			continue
		}
		out = append(out, clonePin(pin))
	}
	sortPins(out)
	return out
}

// Get retrieves a copy of the contract pin for (kind, key).
func (s *Store) Get(kind ContractKind, key string) (ContractPin, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	pin, ok := s.pins[pinID{kind: kind, key: key}]
	if !ok {
		return ContractPin{}, false
	}
	return clonePin(pin), true
}

// Remove deletes a pin from the store and persists atomically.
func (s *Store) Remove(kind ContractKind, key string) error {
	if !kind.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidKind, kind)
	}
	if strings.TrimSpace(key) == "" {
		return ErrInvalidKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	id := pinID{kind: kind, key: key}
	prev, ok := s.pins[id]
	if !ok {
		return fmt.Errorf("%w: %s/%s", ErrNotFound, kind, key)
	}

	delete(s.pins, id)
	if err := s.persistLocked(); err != nil {
		s.pins[id] = prev
		return err
	}
	return nil
}

func (s *Store) persistLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("quarantine: create store directory: %w", err)
	}

	pins := make([]ContractPin, 0, len(s.pins))
	for _, pin := range s.pins {
		pins = append(pins, clonePin(pin))
	}
	sortPins(pins)

	doc := persistedStore{
		Version: storeSchemaVersion,
		Pins:    pins,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("quarantine: marshal store: %w", err)
	}
	raw = append(raw, '\n')

	return s.withFileLock(true, func() error {
		if err := safefs.WriteFileAtomic(s.path, raw, 0o600); err != nil {
			return fmt.Errorf("quarantine: write store atomically: %w", err)
		}
		return nil
	})
}

func readStoreFileStrict(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("quarantine store is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("quarantine store has overly permissive mode %04o (expected 0600)", info.Mode().Perm())
	}
	if info.Size() > maxStoreFileBytes {
		return nil, fmt.Errorf("quarantine store exceeds %d bytes", maxStoreFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStoreFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxStoreFileBytes {
		return nil, fmt.Errorf("quarantine store exceeds %d bytes", maxStoreFileBytes)
	}
	return data, nil
}

func (s *Store) withFileLock(exclusive bool, fn func() error) error {
	dir := filepath.Dir(s.path)
	if !exclusive {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return fn()
		}
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lockPath := s.path + ".lock"
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("quarantine: open lock file: %w", err)
	}
	defer syscall.Close(fd)
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	for {
		err = syscall.Flock(fd, how)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("quarantine: flock: %w", err)
	}
	defer syscall.Flock(fd, syscall.LOCK_UN)
	return fn()
}

func sortPins(pins []ContractPin) {
	sort.Slice(pins, func(i, j int) bool {
		if pins[i].Kind != pins[j].Kind {
			return pins[i].Kind < pins[j].Kind
		}
		return pins[i].Key < pins[j].Key
	})
}
