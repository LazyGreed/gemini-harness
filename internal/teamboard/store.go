package teamboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const stateSchemaVersion = 1

type idempotencyRecord struct {
	Principal string          `json:"principal"`
	Key       string          `json:"key"`
	Action    string          `json:"action"`
	Response  json.RawMessage `json:"response"`
	CreatedAt time.Time       `json:"created_at"`
}

type persistedState struct {
	Version     int                 `json:"version"`
	Boards      map[string]*Board   `json:"boards"`
	Idempotency []idempotencyRecord `json:"idempotency,omitempty"`
}

type stateStore struct {
	dir                   string
	filePath              string
	maxIdempotencyEntries int

	boards           map[string]*Board
	idempotencyOrder []idempotencyRecord
	idempotencyIndex map[string]json.RawMessage
}

func newStateStore(dir string, maxIdempotencyEntries int) (*stateStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: store directory is required", ErrInvalidArgument)
	}
	if maxIdempotencyEntries <= 0 {
		maxIdempotencyEntries = DefaultMaxIdempotencyEntries
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create teamboard directory: %w", err)
	}
	s := &stateStore{
		dir:                   dir,
		filePath:              filepath.Join(dir, "state.json"),
		maxIdempotencyEntries: maxIdempotencyEntries,
		boards:                make(map[string]*Board),
		idempotencyIndex:      make(map[string]json.RawMessage),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *stateStore) load() error {
	data, err := os.ReadFile(s.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read teamboard state: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var ps persistedState
	if err := json.Unmarshal(data, &ps); err != nil {
		return fmt.Errorf("parse teamboard state: %w", err)
	}
	if ps.Boards == nil {
		ps.Boards = make(map[string]*Board)
	}
	for name, b := range ps.Boards {
		if b == nil {
			continue
		}
		if b.Name == "" {
			b.Name = name
		}
		if b.Participants == nil {
			b.Participants = make(map[string]Participant)
		}
		if b.Claims == nil {
			b.Claims = make(map[string]Claim)
		}
		if b.Members == nil {
			b.Members = make(map[string]Member)
		}
		if b.Messages == nil {
			b.Messages = make([]Message, 0)
		}
		s.boards[b.Name] = b
	}
	if len(ps.Idempotency) > s.maxIdempotencyEntries {
		ps.Idempotency = ps.Idempotency[len(ps.Idempotency)-s.maxIdempotencyEntries:]
	}
	s.idempotencyOrder = make([]idempotencyRecord, 0, len(ps.Idempotency))
	s.idempotencyIndex = make(map[string]json.RawMessage, len(ps.Idempotency))
	for _, rec := range ps.Idempotency {
		if rec.Principal == "" || rec.Key == "" || len(rec.Response) == 0 {
			continue
		}
		s.idempotencyOrder = append(s.idempotencyOrder, rec)
		s.idempotencyIndex[idempotencyCompositeKey(rec.Principal, rec.Key)] = rec.Response
	}
	return nil
}

func (s *stateStore) save() error {
	ps := persistedState{
		Version:     stateSchemaVersion,
		Boards:      s.boards,
		Idempotency: s.idempotencyOrder,
	}
	data, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal teamboard state: %w", err)
	}
	if err := safefs.WriteFileAtomic(s.filePath, data, 0o600); err != nil {
		return fmt.Errorf("write teamboard state: %w", err)
	}
	return nil
}

func idempotencyCompositeKey(principal, key string) string {
	return principal + "\x00" + key
}

func (s *stateStore) lookupIdempotency(principal, key string) (any, bool, error) {
	if key == "" {
		return nil, false, nil
	}
	raw, ok := s.idempotencyIndex[idempotencyCompositeKey(principal, key)]
	if !ok {
		return nil, false, nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false, fmt.Errorf("decode cached idempotency response: %w", err)
	}
	return out, true, nil
}

func (s *stateStore) recordIdempotency(principal, key, action string, resp any, now time.Time) error {
	if key == "" {
		return nil
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("encode idempotency response: %w", err)
	}
	ck := idempotencyCompositeKey(principal, key)
	if _, exists := s.idempotencyIndex[ck]; exists {
		s.idempotencyIndex[ck] = raw
		for i := range s.idempotencyOrder {
			if s.idempotencyOrder[i].Principal == principal && s.idempotencyOrder[i].Key == key {
				s.idempotencyOrder[i].Response = raw
				s.idempotencyOrder[i].Action = action
				s.idempotencyOrder[i].CreatedAt = now
				break
			}
		}
		return nil
	}
	rec := idempotencyRecord{
		Principal: principal,
		Key:       key,
		Action:    action,
		Response:  raw,
		CreatedAt: now,
	}
	s.idempotencyOrder = append(s.idempotencyOrder, rec)
	s.idempotencyIndex[ck] = raw
	for len(s.idempotencyOrder) > s.maxIdempotencyEntries {
		evicted := s.idempotencyOrder[0]
		s.idempotencyOrder = s.idempotencyOrder[1:]
		delete(s.idempotencyIndex, idempotencyCompositeKey(evicted.Principal, evicted.Key))
	}
	return nil
}

func (s *stateStore) getOrCreateBoard(name string, now time.Time) *Board {
	b, ok := s.boards[name]
	if !ok {
		b = &Board{
			Name:         name,
			CreatedAt:    now,
			UpdatedAt:    now,
			Participants: make(map[string]Participant),
			Messages:     make([]Message, 0),
			Claims:       make(map[string]Claim),
			Members:      make(map[string]Member),
		}
		s.boards[name] = b
	}
	return b
}
