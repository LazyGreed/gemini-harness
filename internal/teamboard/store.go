package teamboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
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

type fileStamp struct {
	exists      bool
	size        int64
	modTimeNano int64
	dev         uint64
	ino         uint64
}

func statFileStamp(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{exists: false}, nil
	}
	if err != nil {
		return fileStamp{}, fmt.Errorf("stat teamboard state: %w", err)
	}
	st := fileStamp{
		exists:      true,
		size:        fi.Size(),
		modTimeNano: fi.ModTime().UnixNano(),
	}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok && sys != nil {
		st.dev = uint64(sys.Dev)
		st.ino = uint64(sys.Ino)
	}
	return st, nil
}

type stateStore struct {
	dir                   string
	filePath              string
	lockPath              string
	maxIdempotencyEntries int
	lastStamp             fileStamp
	lastSaved             []byte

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
		lockPath:              filepath.Join(dir, "state.lock"),
		maxIdempotencyEntries: maxIdempotencyEntries,
		boards:                make(map[string]*Board),
		idempotencyIndex:      make(map[string]json.RawMessage),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *stateStore) withFileLock(exclusive bool, fn func() error) error {
	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open teamboard state lock: %w", err)
	}
	defer func() { _ = f.Close() }()
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		return fmt.Errorf("lock teamboard state: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func parsePersistedState(data []byte, maxIdempotencyEntries int) (map[string]*Board, []idempotencyRecord, map[string]json.RawMessage, error) {
	boards := make(map[string]*Board)
	if len(strings.TrimSpace(string(data))) == 0 {
		return boards, nil, make(map[string]json.RawMessage), nil
	}
	var ps persistedState
	if err := json.Unmarshal(data, &ps); err != nil {
		return nil, nil, nil, fmt.Errorf("parse teamboard state: %w", err)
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
		boards[b.Name] = b
	}
	if len(ps.Idempotency) > maxIdempotencyEntries {
		ps.Idempotency = ps.Idempotency[len(ps.Idempotency)-maxIdempotencyEntries:]
	}
	order := make([]idempotencyRecord, 0, len(ps.Idempotency))
	idx := make(map[string]json.RawMessage, len(ps.Idempotency))
	for _, rec := range ps.Idempotency {
		if rec.Principal == "" || rec.Key == "" || len(rec.Response) == 0 {
			continue
		}
		order = append(order, rec)
		idx[idempotencyCompositeKey(rec.Principal, rec.Key)] = rec.Response
	}
	return boards, order, idx, nil
}

func (s *stateStore) load() error {
	return s.withFileLock(false, s.loadUnlocked)
}

func (s *stateStore) loadUnlocked() error {
	stamp, err := statFileStamp(s.filePath)
	if err != nil {
		return err
	}
	if !stamp.exists {
		s.boards = make(map[string]*Board)
		s.idempotencyOrder = nil
		s.idempotencyIndex = make(map[string]json.RawMessage)
		s.lastStamp = stamp
		s.lastSaved = nil
		return nil
	}
	data, err := os.ReadFile(s.filePath)
	if errors.Is(err, os.ErrNotExist) {
		s.boards = make(map[string]*Board)
		s.idempotencyOrder = nil
		s.idempotencyIndex = make(map[string]json.RawMessage)
		s.lastStamp = fileStamp{exists: false}
		s.lastSaved = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("read teamboard state: %w", err)
	}
	boards, order, idx, err := parsePersistedState(data, s.maxIdempotencyEntries)
	if err != nil {
		return err
	}
	s.boards = boards
	s.idempotencyOrder = order
	s.idempotencyIndex = idx
	s.lastStamp = stamp
	s.lastSaved = append([]byte(nil), data...)
	return nil
}

// reloadIfChanged checks whether state.json changed on disk (e.g. out-of-band CLI
// member add/revoke) and reloads it under a shared advisory lock when modified.
func (s *stateStore) reloadIfChanged() (bool, error) {
	stamp, err := statFileStamp(s.filePath)
	if err != nil {
		return false, err
	}
	if stamp == s.lastStamp {
		return false, nil
	}
	reloaded := false
	err = s.withFileLock(false, func() error {
		cur, err := statFileStamp(s.filePath)
		if err != nil {
			return err
		}
		if cur == s.lastStamp {
			return nil
		}
		if err := s.loadUnlocked(); err != nil {
			return err
		}
		reloaded = true
		return nil
	})
	return reloaded, err
}

func (s *stateStore) mergeExternalMembersLocked(diskBoards map[string]*Board) {
	for boardName, diskBoard := range diskBoards {
		if diskBoard == nil {
			continue
		}
		memBoard, ok := s.boards[boardName]
		if !ok {
			s.boards[boardName] = diskBoard
			continue
		}
		for prin, diskMem := range diskBoard.Members {
			memMem, exists := memBoard.Members[prin]
			if !exists {
				memBoard.Members[prin] = diskMem
				continue
			}
			if diskMem.Revoked && !memMem.Revoked {
				memMem.Revoked = true
				memMem.RevokedAt = diskMem.RevokedAt
				memBoard.Members[prin] = memMem
				for pid, p := range memBoard.Participants {
					if p.BoundPrincipal == prin && p.Status == ParticipantStatusActive {
						p.Status = ParticipantStatusRevoked
						p.RevokedAt = diskMem.RevokedAt
						memBoard.Participants[pid] = p
					}
				}
				for scope, c := range memBoard.Claims {
					if c.HolderPrincipal == prin {
						delete(memBoard.Claims, scope)
					}
				}
			} else if diskMem.TokenHash != memMem.TokenHash && diskMem.AddedAt.After(memMem.AddedAt) {
				memBoard.Members[prin] = diskMem
			}
		}
		for pid, diskP := range diskBoard.Participants {
			if diskP.Status == ParticipantStatusRevoked {
				if memP, ok := memBoard.Participants[pid]; ok && memP.Status != ParticipantStatusRevoked {
					memP.Status = ParticipantStatusRevoked
					memP.RevokedAt = diskP.RevokedAt
					memBoard.Participants[pid] = memP
				} else if !ok {
					memBoard.Participants[pid] = diskP
				}
				for scope, c := range memBoard.Claims {
					if c.ParticipantID == pid {
						delete(memBoard.Claims, scope)
					}
				}
				continue
			}
			if _, ok := memBoard.Participants[pid]; !ok {
				memBoard.Participants[pid] = diskP
			}
		}
		if len(diskBoard.Messages) > 0 {
			seenSeq := make(map[int64]struct{}, len(memBoard.Messages))
			for _, msg := range memBoard.Messages {
				seenSeq[msg.Seq] = struct{}{}
			}
			appended := false
			for _, msg := range diskBoard.Messages {
				if _, exists := seenSeq[msg.Seq]; !exists {
					memBoard.Messages = append(memBoard.Messages, msg)
					seenSeq[msg.Seq] = struct{}{}
					appended = true
				}
			}
			if appended && len(memBoard.Messages) > 1 {
				sort.Slice(memBoard.Messages, func(i, j int) bool {
					return memBoard.Messages[i].Seq < memBoard.Messages[j].Seq
				})
			}
			if diskBoard.NextSeq > memBoard.NextSeq {
				memBoard.NextSeq = diskBoard.NextSeq
			}
		}
		for scope, diskClaim := range diskBoard.Claims {
			if p, ok := memBoard.Participants[diskClaim.ParticipantID]; ok && p.Status == ParticipantStatusRevoked {
				continue
			}
			if p, ok := diskBoard.Participants[diskClaim.ParticipantID]; ok && p.Status == ParticipantStatusRevoked {
				continue
			}
			if m, ok := memBoard.Members[diskClaim.HolderPrincipal]; ok && m.Revoked {
				continue
			}
			if m, ok := diskBoard.Members[diskClaim.HolderPrincipal]; ok && m.Revoked {
				continue
			}
			if _, exists := memBoard.Claims[scope]; !exists {
				if memBoard.Claims == nil {
					memBoard.Claims = make(map[string]Claim)
				}
				memBoard.Claims[scope] = diskClaim
			}
		}
	}
}

func (s *stateStore) rollback() {
	boards, order, idx, err := parsePersistedState(s.lastSaved, s.maxIdempotencyEntries)
	if err != nil {
		return
	}
	s.boards = boards
	s.idempotencyOrder = order
	s.idempotencyIndex = idx
}

func (s *stateStore) save() error {
	err := s.withFileLock(true, func() error {
		diskStamp, err := statFileStamp(s.filePath)
		if err != nil {
			return err
		}
		if diskStamp != s.lastStamp && diskStamp.exists {
			data, readErr := os.ReadFile(s.filePath)
			if readErr != nil {
				return fmt.Errorf("read teamboard state for merge: %w", readErr)
			}
			diskBoards, diskOrder, _, parseErr := parsePersistedState(data, s.maxIdempotencyEntries)
			if parseErr != nil {
				return fmt.Errorf("parse teamboard state for merge: %w", parseErr)
			}
			s.mergeExternalMembersLocked(diskBoards)
			for _, rec := range diskOrder {
				if _, exists := s.idempotencyIndex[rec.Key]; !exists {
					if s.idempotencyIndex == nil {
						s.idempotencyIndex = make(map[string]json.RawMessage)
					}
					s.idempotencyIndex[rec.Key] = rec.Response
					s.idempotencyOrder = append(s.idempotencyOrder, rec)
				}
			}
			if s.maxIdempotencyEntries > 0 && len(s.idempotencyOrder) > s.maxIdempotencyEntries {
				trim := len(s.idempotencyOrder) - s.maxIdempotencyEntries
				for _, dropped := range s.idempotencyOrder[:trim] {
					delete(s.idempotencyIndex, dropped.Key)
				}
				s.idempotencyOrder = append([]idempotencyRecord(nil), s.idempotencyOrder[trim:]...)
			}
		}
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
		newStamp, err := statFileStamp(s.filePath)
		if err != nil {
			return err
		}
		s.lastStamp = newStamp
		s.lastSaved = data
		return nil
	})
	if err != nil {
		s.rollback()
		return err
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
