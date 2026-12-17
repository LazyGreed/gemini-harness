package teamboard

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

var (
	validBoardName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	validScopeRaw  = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,128}$`)
	validPathScope = regexp.MustCompile(`^path:[a-zA-Z0-9._:/?*[\]-]{1,123}$`)
)

type remoteBinding struct {
	URL           string
	ProfileName   string
	Principal     string
	Board         string
	Handle        string
	ParticipantID string
}

// Manager coordinates local Team Board state, remote board routing, bounded
// long-poll waiting, atomic scope claims, and Control Center operator actions.
type Manager struct {
	mu                 sync.Mutex
	store              *stateStore
	profiles           *ProfileStore
	httpClient         *http.Client
	maxMessages        int
	defaultLeaseTTLSec int
	participantIdleTTL time.Duration
	now                func() time.Time
	logf               func(format string, args ...any)

	// readWaiters maps boardName -> set of wakeup channels for bounded read long-polling.
	readWaiters map[string]map[chan struct{}]struct{}
	// subscribers tracks lightweight notification channels for Control Center SSE.
	subscribers map[chan struct{}]struct{}
	// remoteParticipants maps participant_id -> remoteBinding for implicit follow-up routing.
	remoteParticipants map[string]remoteBinding
	// inbox tracks active local/remote sessions for tool-response ping piggybacking.
	inbox *pingInbox
}

// New initializes a persistent Team Board Manager using the system UTC clock.
func New(workspaceRoot string, opts Options) (*Manager, error) {
	return NewWithClock(workspaceRoot, opts, nil)
}

// NewWithClock initializes a persistent Team Board Manager with an optional clock function.
func NewWithClock(workspaceRoot string, opts Options, now func() time.Time) (*Manager, error) {
	var storeDir string
	if strings.TrimSpace(opts.DataDir) != "" {
		absData, err := filepath.Abs(opts.DataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve data dir: %w", err)
		}
		storeDir = filepath.Join(absData, "teamboard")
	} else {
		if strings.TrimSpace(workspaceRoot) == "" {
			return nil, fmt.Errorf("%w: workspace root or DataDir is required", ErrInvalidArgument)
		}
		absRoot, err := filepath.Abs(workspaceRoot)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace root: %w", err)
		}
		storeDir = filepath.Join(absRoot, ".harness", "private", "teamboard")
	}

	maxMessages := opts.MaxMessages
	if maxMessages <= 0 {
		maxMessages = DefaultMaxMessages
	}
	defaultTTL := opts.DefaultLeaseTTLSec
	if defaultTTL <= 0 {
		defaultTTL = DefaultLeaseTTLSec
	}
	if defaultTTL < MinLeaseTTLSec {
		defaultTTL = MinLeaseTTLSec
	}
	if defaultTTL > MaxLeaseTTLSec {
		defaultTTL = MaxLeaseTTLSec
	}
	maxIdemp := opts.MaxIdempotencyEntries
	if maxIdemp <= 0 {
		maxIdemp = DefaultMaxIdempotencyEntries
	}
	idleTTL := opts.ParticipantIdleTTL
	if idleTTL <= 0 {
		idleTTL = DefaultParticipantIdleTTL
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	logf := opts.Logger
	if logf == nil {
		logf = log.Printf
	}

	store, err := newStateStore(storeDir, maxIdemp)
	if err != nil {
		return nil, err
	}

	profiles := opts.ProfileStore
	if profiles == nil && strings.TrimSpace(workspaceRoot) != "" {
		profiles, err = NewProfileStore(workspaceRoot)
		if err != nil {
			return nil, err
		}
	}

	m := &Manager{
		store:              store,
		profiles:           profiles,
		httpClient:         opts.HTTPClient,
		maxMessages:        maxMessages,
		defaultLeaseTTLSec: defaultTTL,
		participantIdleTTL: idleTTL,
		now:                now,
		logf:               logf,
		readWaiters:        make(map[string]map[chan struct{}]struct{}),
		subscribers:        make(map[chan struct{}]struct{}),
		remoteParticipants: make(map[string]remoteBinding),
		inbox:              newPingInbox(),
	}

	m.mu.Lock()
	if m.pruneAllExpiredLocked() {
		if err := m.store.save(); err != nil {
			m.mu.Unlock()
			return nil, err
		}
	}
	m.mu.Unlock()

	return m, nil
}

// StorePath returns the on-disk path to the persisted teamboard state JSON file.
func (m *Manager) StorePath() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.filePath
}

// Profiles returns the associated named credential ProfileStore (may be nil if constructed without workspaceRoot or ProfileStore).
func (m *Manager) Profiles() *ProfileStore {
	return m.profiles
}

// Close stops background remote ping watchers and waits for them to exit.
func (m *Manager) Close() error {
	if m != nil && m.inbox != nil {
		m.inbox.close()
	}
	return nil
}

// Call dispatches a team_board action (join, leave, status, read, post, claim, release).
func (m *Manager) Call(ctx context.Context, principal string, idempotencyKey string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	action := strings.ToLower(strings.TrimSpace(argutil.Str(args, "action", "")))
	if action == "" {
		return nil, fmt.Errorf("%w: action is required", ErrInvalidArgument)
	}
	if action == "poll" {
		action = "read"
	}

	// Route to remote board server if url/credential_profile is specified or participant_id is remote-bound.
	if remote, ok, err := m.resolveRemoteTarget(principal, action, args); err != nil {
		return nil, err
	} else if ok {
		return m.callRemote(ctx, principal, action, idempotencyKey, args, remote)
	}

	cleanPrincipal := strings.TrimSpace(principal)
	if cleanPrincipal == "" {
		return nil, fmt.Errorf("%w: principal is required", ErrUnauthorized)
	}
	cleanKey := strings.TrimSpace(idempotencyKey)

	switch action {
	case "join":
		return m.join(cleanPrincipal, cleanKey, args)
	case "leave":
		return m.leave(cleanPrincipal, cleanKey, args)
	case "status":
		return m.status(cleanPrincipal, args)
	case "read":
		return m.read(ctx, cleanPrincipal, args)
	case "post":
		return m.post(cleanPrincipal, cleanKey, args)
	case "claim":
		return m.claim(cleanPrincipal, cleanKey, args)
	case "release":
		return m.release(cleanPrincipal, cleanKey, args)
	default:
		return nil, fmt.Errorf("%w: unknown team_board action %q", ErrInvalidArgument, action)
	}
}

// IsRemoteCall reports whether args targets a remote Team Board server via
// url, credential_profile, or a previously joined remote participant_id.
func (m *Manager) IsRemoteCall(args map[string]any) bool {
	if args == nil {
		return false
	}
	action := strings.ToLower(strings.TrimSpace(argutil.Str(args, "action", "")))
	if action == "poll" {
		action = "read"
	}
	_, ok, _ := m.resolveRemoteTarget("", action, args)
	return ok
}

func (m *Manager) findRemoteMatchesLocked(principal, boardName, profileName, handle string) []remoteBinding {
	cleanPrincipal := strings.TrimSpace(principal)
	matches := make([]remoteBinding, 0)
	for pid, rb := range m.remoteParticipants {
		if rb.Board != "" && rb.Board != boardName {
			continue
		}
		if profileName != "" && rb.ProfileName != profileName {
			continue
		}
		if cleanPrincipal != "" && rb.Principal != cleanPrincipal {
			continue
		}
		if handle != "" && !strings.EqualFold(rb.Handle, handle) {
			continue
		}
		if rb.ParticipantID == "" {
			rb.ParticipantID = pid
		}
		matches = append(matches, rb)
	}
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].ParticipantID < matches[j].ParticipantID
	})
	return matches
}

func formatMultipleRemoteParticipantsErr(boardName string, matches []remoteBinding) error {
	parts := make([]string, 0, len(matches))
	for _, rb := range matches {
		parts = append(parts, fmt.Sprintf("%s (%s)", rb.ParticipantID, rb.Handle))
	}
	return fmt.Errorf("%w: multiple active participants on board %q (%s); specify participant_id or handle", ErrInvalidArgument, boardName, strings.Join(parts, ", "))
}

func (m *Manager) resolveRemoteTarget(principal, action string, args map[string]any) (remoteBinding, bool, error) {
	rawURL := strings.TrimSpace(argutil.Str(args, "url", ""))
	profileName := strings.TrimSpace(argutil.Str(args, "credential_profile", ""))
	if rawURL != "" || profileName != "" {
		return remoteBinding{URL: rawURL, ProfileName: profileName}, true, nil
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	if pid != "" {
		cleanPrincipal := strings.TrimSpace(principal)
		m.mu.Lock()
		rb, ok := m.remoteParticipants[pid]
		m.mu.Unlock()
		if ok && (cleanPrincipal == "" || rb.Principal == cleanPrincipal) {
			if rb.ParticipantID == "" {
				rb.ParticipantID = pid
			}
			return rb, true, nil
		}
		return remoteBinding{}, false, nil
	}
	if action == "join" {
		return remoteBinding{}, false, nil
	}
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return remoteBinding{}, false, nil
	}
	handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
	if handle == "" {
		handle = strings.TrimSpace(argutil.Str(args, "name", ""))
	}
	m.mu.Lock()
	matches := m.findRemoteMatchesLocked(principal, boardName, "", handle)
	m.mu.Unlock()
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	if len(matches) > 1 {
		if strings.TrimSpace(principal) == "" {
			return matches[0], true, nil
		}
		switch action {
		case "post", "claim", "release", "leave":
			return remoteBinding{}, false, formatMultipleRemoteParticipantsErr(boardName, matches)
		}
	}
	return remoteBinding{}, false, nil
}

func (m *Manager) callRemote(ctx context.Context, principal, action, idempotencyKey string, args map[string]any, target remoteBinding) (any, error) {
	if m.profiles == nil {
		return nil, fmt.Errorf("%w: credential profile store is not configured", ErrUnauthorized)
	}
	if target.ProfileName == "" {
		return nil, fmt.Errorf("%w: credential_profile is required for remote board calls", ErrInvalidArgument)
	}
	prof, ok := m.profiles.Get(target.ProfileName)
	if !ok {
		return nil, fmt.Errorf("%w: credential profile %q", ErrNotFound, target.ProfileName)
	}
	profURL := strings.TrimRight(strings.TrimSpace(prof.URL), "/")
	if target.URL != "" {
		reqURL := strings.TrimRight(strings.TrimSpace(target.URL), "/")
		if reqURL != profURL {
			return nil, fmt.Errorf("%w: url %q does not match credential profile %q url", ErrInvalidArgument, target.URL, target.ProfileName)
		}
	}
	remoteURL := profURL
	client, err := NewRemoteClient(remoteURL, prof.Token, m.httpClient)
	if err != nil {
		return nil, err
	}
	// Forward args without local-only routing fields.
	fwdArgs := make(map[string]any, len(args))
	for k, v := range args {
		if k == "url" || k == "credential_profile" {
			continue
		}
		fwdArgs[k] = v
	}

	effectivePID := strings.TrimSpace(argutil.Str(fwdArgs, "participant_id", ""))
	if effectivePID == "" {
		switch action {
		case "post", "claim", "release", "leave":
			if target.ParticipantID != "" {
				effectivePID = target.ParticipantID
			} else if boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName)); err == nil {
				handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
				if handle == "" {
					handle = strings.TrimSpace(argutil.Str(args, "name", ""))
				}
				m.mu.Lock()
				matches := m.findRemoteMatchesLocked(principal, boardName, target.ProfileName, handle)
				m.mu.Unlock()
				if len(matches) == 1 {
					effectivePID = matches[0].ParticipantID
				} else if len(matches) > 1 {
					return nil, formatMultipleRemoteParticipantsErr(boardName, matches)
				}
			}
			if effectivePID != "" {
				fwdArgs["participant_id"] = effectivePID
			}
		}
	}

	res, err := client.Call(ctx, action, idempotencyKey, fwdArgs)
	if err != nil {
		return nil, err
	}
	switch action {
	case "join":
		if rm, ok := res.(map[string]any); ok {
			if pid, ok := rm["participant_id"].(string); ok && pid != "" {
				boardName := strings.ToLower(strings.TrimSpace(argutil.Str(rm, "board", argutil.Str(args, "board", DefaultBoardName))))
				if boardName == "" {
					boardName = DefaultBoardName
				}
				handle := strings.TrimSpace(argutil.Str(args, "handle", argutil.Str(args, "name", "")))
				if partMap, ok := rm["participant"].(map[string]any); ok {
					if h, ok := partMap["handle"].(string); ok && strings.TrimSpace(h) != "" {
						handle = strings.TrimSpace(h)
					}
				}
				m.mu.Lock()
				m.remoteParticipants[pid] = remoteBinding{
					URL:           remoteURL,
					ProfileName:   target.ProfileName,
					Principal:     strings.TrimSpace(principal),
					Board:         boardName,
					Handle:        handle,
					ParticipantID: pid,
				}
				m.mu.Unlock()
				m.inbox.registerRemote(principal, boardName, pid, handle, remoteURL, target.ProfileName, prof.Token, m.httpClient, 0)
			}
		}
	case "read":
		if pid := effectivePID; pid != "" {
			var seen int64
			if c, err := argutil.ParseInt64(args, "cursor", 0, 0, 1<<62); err == nil && c > seen {
				seen = c
			}
			if rm, ok := res.(map[string]any); ok {
				if nc, err := argutil.ParseInt64(rm, "next_cursor", 0, 0, 1<<62); err == nil && nc > seen {
					seen = nc
				}
			}
			m.ensureRemoteInbox(principal, pid, remoteURL, target.ProfileName, prof.Token, args, res, seen)
			m.inbox.markRead(pid, seen)
		}
	case "post":
		pid := effectivePID
		var seq int64
		if rm, ok := res.(map[string]any); ok {
			if msgMap, ok := rm["message"].(map[string]any); ok {
				if pid == "" {
					pid = strings.TrimSpace(argutil.Str(msgMap, "participant_id", ""))
				}
				if s, err := argutil.ParseInt64(msgMap, "seq", 0, 0, 1<<62); err == nil && s > 0 {
					seq = s
				}
			}
		}
		if pid != "" {
			m.ensureRemoteInbox(principal, pid, remoteURL, target.ProfileName, prof.Token, args, res, seq)
			if seq > 0 {
				m.inbox.markRead(pid, seq)
			}
		}
	case "status", "claim", "release":
		if pid := effectivePID; pid != "" {
			var seen int64
			if rm, ok := res.(map[string]any); ok {
				if ls, err := argutil.ParseInt64(rm, "latest_seq", 0, 0, 1<<62); err == nil && ls > 0 {
					seen = ls
				}
			}
			m.ensureRemoteInbox(principal, pid, remoteURL, target.ProfileName, prof.Token, args, res, seen)
		}
	case "leave":
		pid := effectivePID
		if pid == "" {
			if rm, ok := res.(map[string]any); ok {
				pid = strings.TrimSpace(argutil.Str(rm, "participant_id", ""))
			}
		}
		if pid != "" {
			m.mu.Lock()
			delete(m.remoteParticipants, pid)
			m.mu.Unlock()
			m.inbox.unregister(pid)
		}
	}
	return res, nil
}

func (m *Manager) ensureRemoteInbox(principal, pid, remoteURL, profileName, token string, args map[string]any, res any, initialSeq int64) {
	if pid == "" {
		return
	}
	boardName := strings.ToLower(strings.TrimSpace(argutil.Str(args, "board", DefaultBoardName)))
	handle := strings.TrimSpace(argutil.Str(args, "handle", argutil.Str(args, "name", "")))
	if rm, ok := res.(map[string]any); ok {
		if b := strings.ToLower(strings.TrimSpace(argutil.Str(rm, "board", ""))); b != "" {
			boardName = b
		}
		if handle == "" {
			if msgMap, ok := rm["message"].(map[string]any); ok {
				if h, ok := msgMap["sender_handle"].(string); ok && strings.TrimSpace(h) != "" {
					handle = strings.TrimSpace(h)
				}
			}
		}
		if handle == "" {
			if parts, ok := rm["participants"].([]any); ok {
				for _, item := range parts {
					pm, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if argutil.Str(pm, "participant_id", "") == pid {
						if h := strings.TrimSpace(argutil.Str(pm, "handle", "")); h != "" {
							handle = h
							break
						}
					}
				}
			}
		}
	}
	if boardName == "" {
		boardName = DefaultBoardName
	}
	m.mu.Lock()
	if existing, ok := m.remoteParticipants[pid]; !ok {
		m.remoteParticipants[pid] = remoteBinding{
			URL:           remoteURL,
			ProfileName:   profileName,
			Principal:     strings.TrimSpace(principal),
			Board:         boardName,
			Handle:        handle,
			ParticipantID: pid,
		}
	} else {
		if existing.Principal == "" {
			existing.Principal = strings.TrimSpace(principal)
		}
		if existing.Board == "" {
			existing.Board = boardName
		}
		if existing.Handle == "" && handle != "" {
			existing.Handle = handle
		}
		if existing.ParticipantID == "" {
			existing.ParticipantID = pid
		}
		m.remoteParticipants[pid] = existing
	}
	m.mu.Unlock()
	if m.inbox.hasSession(pid) {
		return
	}
	m.inbox.registerRemote(principal, boardName, pid, handle, remoteURL, profileName, token, m.httpClient, initialSeq)
}

func (m *Manager) join(principal, idempotencyKey string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
	if handle == "" {
		handle = strings.TrimSpace(argutil.Str(args, "name", ""))
	}
	if handle == "" {
		handle = principal
	}
	if len(handle) > MaxHandleBytes {
		return nil, fmt.Errorf("%w: handle exceeds %d bytes", ErrInvalidArgument, MaxHandleBytes)
	}
	projectID := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	machineID := strings.TrimSpace(argutil.Str(args, "machine_id", ""))
	mcpInstance := strings.TrimSpace(argutil.Str(args, "mcp_instance", ""))

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		return nil, err
	}
	if cached, hit, err := m.store.lookupIdempotency(principal, idempotencyKey); err != nil {
		return nil, err
	} else if hit {
		return cached, nil
	}

	now := m.now()
	b := m.store.getOrCreateBoard(boardName, now)
	m.pruneBoardExpiredLocked(b, now)

	// Dedupe / reuse active participants matching (board, principal, handle).
	activeMatches := make([]Participant, 0)
	for _, existing := range b.Participants {
		if existing.Status == ParticipantStatusActive &&
			existing.BoundPrincipal == principal &&
			strings.EqualFold(existing.Handle, handle) {
			activeMatches = append(activeMatches, existing)
		}
	}

	var pid string
	var p Participant
	reused := false
	initialSeq := b.NextSeq

	if len(activeMatches) > 0 {
		sort.Slice(activeMatches, func(i, j int) bool {
			if !activeMatches[i].LastSeen.Equal(activeMatches[j].LastSeen) {
				return activeMatches[i].LastSeen.After(activeMatches[j].LastSeen)
			}
			if !activeMatches[i].JoinedAt.Equal(activeMatches[j].JoinedAt) {
				return activeMatches[i].JoinedAt.After(activeMatches[j].JoinedAt)
			}
			return activeMatches[i].ID > activeMatches[j].ID
		})
		p = activeMatches[0]
		pid = p.ID
		p.Handle = handle
		p.ProjectID = projectID
		p.MachineID = machineID
		p.MCPInstance = mcpInstance
		p.LastSeen = now
		b.Participants[pid] = p
		reused = true
		initialSeq = p.LastSeenSeq

		for _, dup := range activeMatches[1:] {
			leftAt := now
			dup.Status = ParticipantStatusLeft
			dup.LeftAt = &leftAt
			b.Participants[dup.ID] = dup
			for scope, c := range b.Claims {
				if c.ParticipantID == dup.ID {
					c.ParticipantID = pid
					c.HolderHandle = p.Handle
					c.UpdatedAt = now
					b.Claims[scope] = c
				}
			}
			m.inbox.unregister(dup.ID)
		}
	} else {
		pid, err = generateParticipantID()
		if err != nil {
			return nil, err
		}
		p = Participant{
			ID:             pid,
			Board:          boardName,
			Handle:         handle,
			BoundPrincipal: principal,
			ProjectID:      projectID,
			MachineID:      machineID,
			MCPInstance:    mcpInstance,
			Status:         ParticipantStatusActive,
			JoinedAt:       now,
			LastSeen:       now,
		}
		b.Participants[pid] = p
	}
	b.UpdatedAt = now

	resp := map[string]any{
		"ok":             true,
		"board":          boardName,
		"participant_id": pid,
		"participant":    p,
	}
	if reused {
		resp["reused"] = true
	}
	if err := m.store.recordIdempotency(principal, idempotencyKey, "join", resp, now); err != nil {
		return nil, err
	}
	if err := m.store.save(); err != nil {
		return nil, err
	}
	m.inbox.registerLocal(principal, boardName, pid, handle, initialSeq)
	m.notifySubscribersLocked()
	return resp, nil
}

func (m *Manager) leave(principal, idempotencyKey string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
	if handle == "" {
		handle = strings.TrimSpace(argutil.Str(args, "name", ""))
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		return nil, err
	}
	if cached, hit, err := m.store.lookupIdempotency(principal, idempotencyKey); err != nil {
		return nil, err
	} else if hit {
		return cached, nil
	}

	now := m.now()
	b, ok := m.store.boards[boardName]
	if !ok {
		if pid == "" {
			return nil, fmt.Errorf("%w: no active participant for principal on board %q; call team_board(action=\"join\") first", ErrInvalidArgument, boardName)
		}
		return nil, fmt.Errorf("%w: board %q", ErrNotFound, boardName)
	}
	m.pruneBoardExpiredLocked(b, now)

	p, err := m.resolveParticipantLocked(b, pid, handle, principal)
	if err != nil {
		return nil, err
	}
	pid = p.ID

	released := make([]string, 0)
	for scope, c := range b.Claims {
		if c.ParticipantID == pid {
			delete(b.Claims, scope)
			released = append(released, scope)
		}
	}
	sort.Strings(released)

	leftAt := now
	p.Status = ParticipantStatusLeft
	p.LastSeen = now
	p.LeftAt = &leftAt
	b.Participants[pid] = p
	b.UpdatedAt = now

	resp := map[string]any{
		"ok":              true,
		"board":           boardName,
		"participant_id":  pid,
		"released_claims": released,
	}
	if err := m.store.recordIdempotency(principal, idempotencyKey, "leave", resp, now); err != nil {
		return nil, err
	}
	if err := m.store.save(); err != nil {
		return nil, err
	}
	m.inbox.unregister(pid)
	m.wakeBoardWaitersLocked(boardName)
	m.notifySubscribersLocked()
	return resp, nil
}

func (m *Manager) status(principal string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	cursor, err := argutil.ParseInt64(args, "cursor", 0, 0, 1<<62)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		return nil, err
	}

	now := m.now()
	b, exists := m.store.boards[boardName]
	if !exists {
		if pid != "" {
			return nil, fmt.Errorf("%w: participant %q on board %q", ErrNotFound, pid, boardName)
		}
		return map[string]any{
			"ok":              true,
			"board":           boardName,
			"latest_seq":      int64(0),
			"unread_count":    0,
			"participants":    []Participant{},
			"my_participants": []Participant{},
			"active_claims":   []Claim{},
		}, nil
	}

	dirty := m.pruneBoardExpiredLocked(b, now)
	if pid != "" {
		if _, err := m.touchParticipantAndRenewLocked(b, pid, principal, now); err != nil {
			return nil, err
		}
		dirty = true
	}
	if dirty {
		if err := m.store.save(); err != nil {
			return nil, err
		}
	}

	participants := make([]Participant, 0, len(b.Participants))
	myParticipants := make([]Participant, 0)
	for _, p := range b.Participants {
		if p.Status != ParticipantStatusActive {
			continue
		}
		participants = append(participants, p)
		if p.BoundPrincipal == principal {
			myParticipants = append(myParticipants, p)
		}
	}
	sort.Slice(participants, func(i, j int) bool { return participants[i].JoinedAt.Before(participants[j].JoinedAt) })
	sort.Slice(myParticipants, func(i, j int) bool { return myParticipants[i].JoinedAt.Before(myParticipants[j].JoinedAt) })

	claims := sortedClaims(b.Claims)
	unread := len(b.Messages) - firstMessageAfterSeq(b.Messages, cursor)

	return map[string]any{
		"ok":              true,
		"board":           boardName,
		"latest_seq":      b.NextSeq,
		"unread_count":    unread,
		"participants":    participants,
		"my_participants": myParticipants,
		"active_claims":   claims,
	}, nil
}

func (m *Manager) read(ctx context.Context, principal string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	cursor, err := argutil.ParseInt64(args, "cursor", 0, 0, 1<<62)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	limit, err := argutil.ParseInt(args, "limit", DefaultReadLimit, 1, MaxReadLimit)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	rawWait, err := argutil.ParseInt(args, "wait_sec", 0, 0, 3600)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	waitSec := rawWait
	if waitSec > MaxWaitSec {
		waitSec = MaxWaitSec
	}

	// First check and optional lease renewal.
	m.mu.Lock()
	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	now := m.now()
	if b, ok := m.store.boards[boardName]; ok {
		dirty := m.pruneBoardExpiredLocked(b, now)
		if pid != "" {
			if _, err := m.touchParticipantAndRenewLocked(b, pid, principal, now); err != nil {
				m.mu.Unlock()
				return nil, err
			}
			dirty = true
		}
		if dirty {
			if err := m.store.save(); err != nil {
				m.mu.Unlock()
				return nil, err
			}
		}
	} else if pid != "" {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: participant %q on board %q", ErrNotFound, pid, boardName)
	}

	msgs, nextCursor, hasMore := m.collectMessagesLocked(boardName, cursor, limit)
	if len(msgs) > 0 || waitSec == 0 {
		m.recordSeenReceiptLocked(boardName, pid, principal, max(cursor, nextCursor), now)
		m.mu.Unlock()
		return buildReadResponse(boardName, cursor, nextCursor, hasMore, msgs), nil
	}

	// Register waiter before releasing lock to prevent missed wakeups.
	waitCh := make(chan struct{}, 1)
	if m.readWaiters[boardName] == nil {
		m.readWaiters[boardName] = make(map[chan struct{}]struct{})
	}
	m.readWaiters[boardName][waitCh] = struct{}{}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if set := m.readWaiters[boardName]; set != nil {
			delete(set, waitCh)
			if len(set) == 0 {
				delete(m.readWaiters, boardName)
			}
		}
		m.mu.Unlock()
	}()

	timer := time.NewTimer(time.Duration(waitSec) * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			m.mu.Lock()
			if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
				m.mu.Unlock()
				return nil, err
			}
			if pid != "" {
				b, ok := m.store.boards[boardName]
				if !ok {
					m.mu.Unlock()
					return nil, fmt.Errorf("%w: participant %q on board %q", ErrNotFound, pid, boardName)
				}
				if _, err := m.verifyParticipantLocked(b, pid, principal); err != nil {
					m.mu.Unlock()
					return nil, err
				}
			}
			msgs, nextCursor, hasMore = m.collectMessagesLocked(boardName, cursor, limit)
			m.recordSeenReceiptLocked(boardName, pid, principal, max(cursor, nextCursor), m.now())
			m.mu.Unlock()
			return buildReadResponse(boardName, cursor, nextCursor, hasMore, msgs), nil
		case <-waitCh:
			m.mu.Lock()
			if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
				m.mu.Unlock()
				return nil, err
			}
			if pid != "" {
				b, ok := m.store.boards[boardName]
				if !ok {
					m.mu.Unlock()
					return nil, fmt.Errorf("%w: participant %q on board %q", ErrNotFound, pid, boardName)
				}
				if _, err := m.verifyParticipantLocked(b, pid, principal); err != nil {
					m.mu.Unlock()
					return nil, err
				}
			}
			msgs, nextCursor, hasMore = m.collectMessagesLocked(boardName, cursor, limit)
			if len(msgs) > 0 {
				m.recordSeenReceiptLocked(boardName, pid, principal, max(cursor, nextCursor), m.now())
			}
			m.mu.Unlock()
			if len(msgs) > 0 {
				return buildReadResponse(boardName, cursor, nextCursor, hasMore, msgs), nil
			}
		}
	}
}

func (m *Manager) recordSeenReceiptLocked(boardName, pid, principal string, seenSeq int64, now time.Time) {
	if pid == "" || seenSeq <= 0 {
		return
	}
	b, ok := m.store.boards[boardName]
	if !ok {
		return
	}
	p, ok := b.Participants[pid]
	if !ok || p.BoundPrincipal != principal || p.Status != ParticipantStatusActive {
		return
	}
	if seenSeq > b.NextSeq {
		seenSeq = b.NextSeq
	}
	m.inbox.markRead(pid, seenSeq)
	if seenSeq <= p.LastSeenSeq {
		return
	}
	prevSeq := p.LastSeenSeq
	p.LastSeenSeq = seenSeq
	p.LastSeen = now
	ts := now
	p.LastSeenSeqAt = &ts
	b.Participants[pid] = p
	markMessagesSeenLocked(b, p, prevSeq, seenSeq, now)
	if err := m.store.save(); err != nil && m.logf != nil {
		m.logf("teamboard: save seen receipt: %v", err)
	}
	m.notifySubscribersLocked()
}

// firstMessageAfterSeq returns the smallest index i in msgs where msgs[i].Seq > seq,
// or len(msgs) if no such message exists. msgs is strictly ordered by ascending Seq.
func firstMessageAfterSeq(msgs []Message, seq int64) int {
	return sort.Search(len(msgs), func(i int) bool {
		return msgs[i].Seq > seq
	})
}

func markMessagesSeenLocked(b *Board, p Participant, prevSeq, newSeq int64, now time.Time) {
	if b == nil || p.ID == "" || newSeq <= 0 || newSeq <= prevSeq {
		return
	}
	start := firstMessageAfterSeq(b.Messages, prevSeq)
	for i := start; i < len(b.Messages); i++ {
		msg := &b.Messages[i]
		if msg.Seq > newSeq {
			break
		}
		if msg.ParticipantID == p.ID {
			continue
		}
		already := false
		for _, r := range msg.SeenBy {
			if r.ParticipantID == p.ID {
				already = true
				break
			}
		}
		if already {
			continue
		}
		msg.SeenBy = append(msg.SeenBy, SeenReceipt{
			ParticipantID: p.ID,
			Handle:        p.Handle,
			SeenAt:        now,
		})
	}
}

func (m *Manager) collectMessagesLocked(boardName string, cursor int64, limit int) ([]Message, int64, bool) {
	b, ok := m.store.boards[boardName]
	if !ok || len(b.Messages) == 0 {
		return []Message{}, cursor, false
	}
	start := firstMessageAfterSeq(b.Messages, cursor)
	remaining := len(b.Messages) - start
	if remaining <= 0 {
		return []Message{}, cursor, false
	}
	hasMore := false
	take := remaining
	if take > limit {
		take = limit
		hasMore = true
	}
	out := make([]Message, take)
	for i := 0; i < take; i++ {
		cp := b.Messages[start+i]
		cp.UntrustedCollaborationData = true
		out[i] = cp
	}
	nextCursor := out[take-1].Seq
	return out, nextCursor, hasMore
}

func buildReadResponse(boardName string, cursor, nextCursor int64, hasMore bool, msgs []Message) map[string]any {
	return map[string]any{
		"ok":                           true,
		"board":                        boardName,
		"cursor":                       cursor,
		"next_cursor":                  nextCursor,
		"has_more":                     hasMore,
		"untrusted_collaboration_data": true,
		"messages":                     msgs,
	}
}

func (m *Manager) post(principal, idempotencyKey string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
	if handle == "" {
		handle = strings.TrimSpace(argutil.Str(args, "name", ""))
	}
	body := argutil.Str(args, "body", "")
	if body == "" {
		body = argutil.Str(args, "message", "")
	}
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("%w: body is required", ErrInvalidArgument)
	}
	if len(body) > MaxBodyBytes {
		return nil, fmt.Errorf("%w: body exceeds %d bytes", ErrInvalidArgument, MaxBodyBytes)
	}
	kind, err := ParseMessageKind(argutil.Str(args, "kind", string(MessageKindMessage)))
	if err != nil {
		return nil, err
	}
	to := strings.TrimSpace(argutil.Str(args, "to", ""))
	if len(to) > MaxScopeBytes {
		return nil, fmt.Errorf("%w: to exceeds %d bytes", ErrInvalidArgument, MaxScopeBytes)
	}
	replyTo, err := argutil.ParseInt64(args, "reply_to", 0, 0, 1<<62)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	refs, err := sanitizeRefs(args["refs"])
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		return nil, err
	}
	if cached, hit, err := m.store.lookupIdempotency(principal, idempotencyKey); err != nil {
		return nil, err
	} else if hit {
		return cached, nil
	}

	b, ok := m.store.boards[boardName]
	if !ok {
		if pid == "" {
			return nil, fmt.Errorf("%w: no active participant for principal on board %q; call team_board(action=\"join\") first", ErrInvalidArgument, boardName)
		}
		return nil, fmt.Errorf("%w: board %q", ErrNotFound, boardName)
	}
	now := m.now()
	m.pruneBoardExpiredLocked(b, now)

	resolved, err := m.resolveParticipantLocked(b, pid, handle, principal)
	if err != nil {
		return nil, err
	}
	p, err := m.touchParticipantAndRenewLocked(b, resolved.ID, principal, now)
	if err != nil {
		return nil, err
	}

	b.NextSeq++
	if b.NextSeq > p.LastSeenSeq {
		prevSeq := p.LastSeenSeq
		p.LastSeenSeq = b.NextSeq
		ts := now
		p.LastSeenSeqAt = &ts
		b.Participants[p.ID] = p
		markMessagesSeenLocked(b, p, prevSeq, b.NextSeq-1, now)
	}
	m.inbox.markRead(p.ID, b.NextSeq)
	msg := Message{
		Seq:                        b.NextSeq,
		Board:                      boardName,
		ParticipantID:              p.ID,
		SenderHandle:               p.Handle,
		SenderPrincipal:            p.BoundPrincipal,
		Kind:                       kind,
		Body:                       body,
		To:                         to,
		ReplyTo:                    replyTo,
		Refs:                       refs,
		UntrustedCollaborationData: true,
		CreatedAt:                  now,
	}
	b.Messages = append(b.Messages, msg)
	if len(b.Messages) > m.maxMessages {
		b.Messages = append([]Message(nil), b.Messages[len(b.Messages)-m.maxMessages:]...)
	}
	b.UpdatedAt = now

	resp := map[string]any{
		"ok":      true,
		"board":   boardName,
		"message": msg,
	}
	if err := m.store.recordIdempotency(principal, idempotencyKey, "post", resp, now); err != nil {
		return nil, err
	}
	if err := m.store.save(); err != nil {
		return nil, err
	}
	m.wakeBoardWaitersLocked(boardName)
	m.notifySubscribersLocked()
	return resp, nil
}

func (m *Manager) claim(principal, idempotencyKey string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
	if handle == "" {
		handle = strings.TrimSpace(argutil.Str(args, "name", ""))
	}
	scopes, multi, err := parseScopes(args)
	if err != nil {
		return nil, err
	}
	ttlSec, err := argutil.ParseInt(args, "ttl_sec", m.defaultLeaseTTLSec, MinLeaseTTLSec, MaxLeaseTTLSec)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	note := strings.TrimSpace(argutil.Str(args, "note", ""))
	if len(note) > MaxNoteBytes {
		return nil, fmt.Errorf("%w: note exceeds %d bytes", ErrInvalidArgument, MaxNoteBytes)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		return nil, err
	}
	if cached, hit, err := m.store.lookupIdempotency(principal, idempotencyKey); err != nil {
		return nil, err
	} else if hit {
		return cached, nil
	}

	b, ok := m.store.boards[boardName]
	if !ok {
		if pid == "" {
			return nil, fmt.Errorf("%w: no active participant for principal on board %q; call team_board(action=\"join\") first", ErrInvalidArgument, boardName)
		}
		return nil, fmt.Errorf("%w: board %q", ErrNotFound, boardName)
	}
	now := m.now()
	m.pruneBoardExpiredLocked(b, now)

	resolved, err := m.resolveParticipantLocked(b, pid, handle, principal)
	if err != nil {
		return nil, err
	}
	p, err := m.touchParticipantAndRenewLocked(b, resolved.ID, principal, now)
	if err != nil {
		return nil, err
	}

	// Atomic conflict check across all scopes before mutating b.Claims.
	conflicts := make([]map[string]any, 0)
	for _, scope := range scopes {
		if existing, held := b.Claims[scope]; held && existing.ParticipantID != p.ID {
			conflicts = append(conflicts, map[string]any{
				"scope":  scope,
				"holder": existing,
			})
		}
	}
	if len(conflicts) > 0 {
		resp := map[string]any{
			"ok":        false,
			"acquired":  false,
			"conflict":  true,
			"board":     boardName,
			"conflicts": conflicts,
		}
		if !multi && len(conflicts) == 1 {
			resp["scope"] = conflicts[0]["scope"]
			resp["holder"] = conflicts[0]["holder"]
		}
		if err := m.store.recordIdempotency(principal, idempotencyKey, "claim", resp, now); err != nil {
			return nil, err
		}
		if err := m.store.save(); err != nil {
			return nil, err
		}
		return resp, nil
	}

	claims := make([]Claim, 0, len(scopes))
	allRenewed := len(scopes) > 0
	for _, scope := range scopes {
		existing, held := b.Claims[scope]
		acquiredAt := now
		if held && existing.ParticipantID == p.ID {
			acquiredAt = existing.AcquiredAt
		} else {
			allRenewed = false
		}
		c := Claim{
			Scope:           scope,
			Board:           boardName,
			ParticipantID:   p.ID,
			HolderHandle:    p.Handle,
			HolderPrincipal: p.BoundPrincipal,
			ProjectID:       p.ProjectID,
			Note:            note,
			TTLSec:          ttlSec,
			AcquiredAt:      acquiredAt,
			UpdatedAt:       now,
			ExpiresAt:       now.Add(time.Duration(ttlSec) * time.Second),
		}
		b.Claims[scope] = c
		claims = append(claims, c)
	}
	b.UpdatedAt = now

	resp := map[string]any{
		"ok":       true,
		"acquired": true,
		"renewed":  allRenewed,
		"board":    boardName,
		"claims":   claims,
	}
	if !multi && len(claims) == 1 {
		resp["claim"] = claims[0]
	}
	if err := m.store.recordIdempotency(principal, idempotencyKey, "claim", resp, now); err != nil {
		return nil, err
	}
	if err := m.store.save(); err != nil {
		return nil, err
	}
	m.notifySubscribersLocked()
	return resp, nil
}

func (m *Manager) release(principal, idempotencyKey string, args map[string]any) (any, error) {
	boardName, err := normalizeBoardName(argutil.Str(args, "board", DefaultBoardName))
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(argutil.Str(args, "participant_id", ""))
	handle := strings.TrimSpace(argutil.Str(args, "handle", ""))
	if handle == "" {
		handle = strings.TrimSpace(argutil.Str(args, "name", ""))
	}
	scopes, multi, err := parseScopes(args)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkPrincipalAllowedLocked(boardName, principal); err != nil {
		return nil, err
	}
	if cached, hit, err := m.store.lookupIdempotency(principal, idempotencyKey); err != nil {
		return nil, err
	} else if hit {
		return cached, nil
	}

	b, ok := m.store.boards[boardName]
	if !ok {
		if pid == "" {
			return nil, fmt.Errorf("%w: no active participant for principal on board %q; call team_board(action=\"join\") first", ErrInvalidArgument, boardName)
		}
		return nil, fmt.Errorf("%w: board %q", ErrNotFound, boardName)
	}
	now := m.now()
	m.pruneBoardExpiredLocked(b, now)

	resolved, err := m.resolveParticipantLocked(b, pid, handle, principal)
	if err != nil {
		return nil, err
	}
	p, err := m.touchParticipantAndRenewLocked(b, resolved.ID, principal, now)
	if err != nil {
		return nil, err
	}

	// Verify ownership of all held scopes atomically before deleting any.
	released := make([]string, 0, len(scopes))
	notHeld := make([]string, 0)
	for _, scope := range scopes {
		existing, held := b.Claims[scope]
		if !held {
			notHeld = append(notHeld, scope)
			continue
		}
		if existing.ParticipantID != p.ID || existing.HolderPrincipal != principal {
			return nil, fmt.Errorf("%w: scope %q is held by %q, not %q", ErrForbidden, scope, existing.ParticipantID, p.ID)
		}
		released = append(released, scope)
	}

	for _, scope := range released {
		delete(b.Claims, scope)
	}
	if len(released) > 0 {
		b.UpdatedAt = now
	}

	resp := map[string]any{
		"ok":              true,
		"released":        len(released) > 0,
		"board":           boardName,
		"released_scopes": released,
		"not_held_scopes": notHeld,
	}
	if !multi && len(scopes) == 1 {
		resp["scope"] = scopes[0]
	}
	if err := m.store.recordIdempotency(principal, idempotencyKey, "release", resp, now); err != nil {
		return nil, err
	}
	if err := m.store.save(); err != nil {
		return nil, err
	}
	if len(released) > 0 {
		m.notifySubscribersLocked()
	}
	return resp, nil
}

// Snapshot returns a sorted, deep-copied view of all boards, participants, messages, active claims, and members.
func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil && m.logf != nil {
		m.logf("teamboard: reload state before snapshot: %v", err)
	}

	now := m.now()
	if m.pruneAllExpiredLocked() {
		if err := m.store.save(); err != nil && m.logf != nil {
			m.logf("teamboard: persist pruned snapshot: %v", err)
		}
	}

	boardNames := make([]string, 0, len(m.store.boards))
	for name := range m.store.boards {
		boardNames = append(boardNames, name)
	}
	sort.Strings(boardNames)

	boards := make([]BoardSnapshot, 0, len(boardNames))
	for _, name := range boardNames {
		b := m.store.boards[name]
		participants := make([]Participant, 0, len(b.Participants))
		for _, p := range b.Participants {
			participants = append(participants, p)
		}
		sort.Slice(participants, func(i, j int) bool { return participants[i].JoinedAt.Before(participants[j].JoinedAt) })

		members := make([]Member, 0, len(b.Members))
		for _, mem := range b.Members {
			// Redact token hashes from Control Center snapshot? Keep TokenHash empty in snapshot views for defense-in-depth.
			mem.TokenHash = ""
			members = append(members, mem)
		}
		sort.Slice(members, func(i, j int) bool { return members[i].Principal < members[j].Principal })

		msgs := make([]Message, len(b.Messages))
		for i, msg := range b.Messages {
			if len(msg.SeenBy) > 0 {
				msg.SeenBy = append([]SeenReceipt(nil), msg.SeenBy...)
			}
			msgs[i] = msg
		}

		boards = append(boards, BoardSnapshot{
			Name:         b.Name,
			NextSeq:      b.NextSeq,
			CreatedAt:    b.CreatedAt,
			UpdatedAt:    b.UpdatedAt,
			Participants: participants,
			Messages:     msgs,
			Claims:       sortedClaims(b.Claims),
			Members:      members,
		})
	}
	return Snapshot{
		Boards:      boards,
		GeneratedAt: now,
	}
}

// Summary returns a compact message count and active claim overview for workspace_bootstrap and session_handoff.
func (m *Manager) Summary(projectID string) Summary {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil && m.logf != nil {
		m.logf("teamboard: reload state before summary: %v", err)
	}

	if m.pruneAllExpiredLocked() {
		if err := m.store.save(); err != nil && m.logf != nil {
			m.logf("teamboard: persist pruned summary: %v", err)
		}
	}

	filterProject := strings.TrimSpace(projectID)
	boardNames := make([]string, 0, len(m.store.boards))
	for name := range m.store.boards {
		boardNames = append(boardNames, name)
	}
	sort.Strings(boardNames)

	out := Summary{
		ProjectID:    filterProject,
		Boards:       make([]BoardSummary, 0, len(boardNames)),
		ActiveClaims: make([]Claim, 0),
	}

	for _, name := range boardNames {
		b := m.store.boards[name]
		activeParticipants := 0
		for _, p := range b.Participants {
			if p.Status == ParticipantStatusActive {
				if filterProject == "" || p.ProjectID == filterProject {
					activeParticipants++
				}
			}
		}
		claims := make([]Claim, 0, len(b.Claims))
		for _, c := range sortedClaims(b.Claims) {
			if filterProject != "" && c.ProjectID != "" && c.ProjectID != filterProject {
				continue
			}
			claims = append(claims, c)
		}
		bs := BoardSummary{
			Name:               b.Name,
			MessageCount:       len(b.Messages),
			LatestSeq:          b.NextSeq,
			ActiveParticipants: activeParticipants,
			ActiveClaims:       claims,
		}
		out.Boards = append(out.Boards, bs)
		out.TotalMessages += len(b.Messages)
		out.TotalActiveClaims += len(claims)
		out.ActiveClaims = append(out.ActiveClaims, claims...)
	}
	return out
}

// OperatorPost posts a message directly from the local operator / Control Center.
func (m *Manager) OperatorPost(board, handle, body string) (Message, error) {
	return m.OperatorPostEx(board, handle, body, string(MessageKindMessage), "", 0)
}

// OperatorPostEx posts an operator message with explicit kind, target recipient, and optional reply_to sequence.
func (m *Manager) OperatorPostEx(board, handle, body, rawKind, to string, replyTo int64) (Message, error) {
	boardName, err := normalizeBoardName(board)
	if err != nil {
		return Message{}, err
	}
	cleanHandle := strings.TrimSpace(handle)
	if cleanHandle == "" {
		cleanHandle = "Operator"
	}
	if len(cleanHandle) > MaxHandleBytes {
		return Message{}, fmt.Errorf("%w: handle exceeds %d bytes", ErrInvalidArgument, MaxHandleBytes)
	}
	if strings.TrimSpace(body) == "" {
		return Message{}, fmt.Errorf("%w: body is required", ErrInvalidArgument)
	}
	if len(body) > MaxBodyBytes {
		return Message{}, fmt.Errorf("%w: body exceeds %d bytes", ErrInvalidArgument, MaxBodyBytes)
	}
	kind, err := ParseMessageKind(rawKind)
	if err != nil {
		return Message{}, err
	}
	cleanTo := strings.TrimSpace(to)
	if len(cleanTo) > MaxScopeBytes {
		return Message{}, fmt.Errorf("%w: to exceeds %d bytes", ErrInvalidArgument, MaxScopeBytes)
	}
	if replyTo < 0 {
		return Message{}, fmt.Errorf("%w: reply_to must be >= 0", ErrInvalidArgument)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil {
		return Message{}, err
	}

	now := m.now()
	b := m.store.getOrCreateBoard(boardName, now)
	b.NextSeq++
	msg := Message{
		Seq:                        b.NextSeq,
		Board:                      boardName,
		ParticipantID:              "operator",
		SenderHandle:               cleanHandle,
		SenderPrincipal:            "operator",
		Kind:                       kind,
		Body:                       body,
		To:                         cleanTo,
		ReplyTo:                    replyTo,
		UntrustedCollaborationData: true,
		CreatedAt:                  now,
	}
	b.Messages = append(b.Messages, msg)
	if len(b.Messages) > m.maxMessages {
		b.Messages = append([]Message(nil), b.Messages[len(b.Messages)-m.maxMessages:]...)
	}
	b.UpdatedAt = now
	if err := m.store.save(); err != nil {
		return Message{}, err
	}
	m.wakeBoardWaitersLocked(boardName)
	m.notifySubscribersLocked()
	return msg, nil
}

// RevokeClaim forcefully releases an active claim on board by scope.
func (m *Manager) RevokeClaim(board, scope string) error {
	boardName, err := normalizeBoardName(board)
	if err != nil {
		return err
	}
	cleanScope, err := normalizeScope(scope)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil {
		return err
	}

	b, ok := m.store.boards[boardName]
	if !ok {
		return fmt.Errorf("%w: board %q", ErrNotFound, boardName)
	}
	if _, held := b.Claims[cleanScope]; !held {
		return fmt.Errorf("%w: claim %q on board %q", ErrNotFound, cleanScope, boardName)
	}
	delete(b.Claims, cleanScope)
	b.UpdatedAt = m.now()
	if err := m.store.save(); err != nil {
		return err
	}
	m.notifySubscribersLocked()
	return nil
}

// RevokeMember immediately revokes a participant or principal on board and releases all their active claims.
func (m *Manager) RevokeMember(board, principalOrParticipant string) error {
	boardName, err := normalizeBoardName(board)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(principalOrParticipant)
	if target == "" {
		return fmt.Errorf("%w: principal or participant_id is required", ErrInvalidArgument)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil {
		return err
	}

	now := m.now()
	b := m.store.getOrCreateBoard(boardName, now)
	revokedPIDs := make(map[string]struct{})
	revokedPrincipals := make(map[string]struct{})

	// Case 1: target matches a participant_id.
	if p, ok := b.Participants[target]; ok {
		revAt := now
		p.Status = ParticipantStatusRevoked
		p.RevokedAt = &revAt
		p.LastSeen = now
		b.Participants[target] = p
		revokedPIDs[target] = struct{}{}
	} else {
		// Case 2: target is a principal.
		revokedPrincipals[target] = struct{}{}
		mem, exists := b.Members[target]
		if !exists {
			mem = Member{
				Board:     boardName,
				Principal: target,
				AddedAt:   now,
			}
		}
		revAt := now
		mem.Revoked = true
		mem.RevokedAt = &revAt
		b.Members[target] = mem

		for pid, p := range b.Participants {
			if p.BoundPrincipal == target && p.Status == ParticipantStatusActive {
				p.Status = ParticipantStatusRevoked
				p.RevokedAt = &revAt
				p.LastSeen = now
				b.Participants[pid] = p
				revokedPIDs[pid] = struct{}{}
			}
		}
	}

	for scope, c := range b.Claims {
		if _, matchPID := revokedPIDs[c.ParticipantID]; matchPID {
			delete(b.Claims, scope)
			continue
		}
		if _, matchPrin := revokedPrincipals[c.HolderPrincipal]; matchPrin {
			delete(b.Claims, scope)
		}
	}

	b.UpdatedAt = now
	if err := m.store.save(); err != nil {
		return err
	}
	m.wakeBoardWaitersLocked(boardName)
	m.notifySubscribersLocked()
	return nil
}

// AddMember authorizes (or re-enables) a principal on board.
func (m *Manager) AddMember(board, principal, label string) (Member, error) {
	return m.AddMemberWithToken(board, principal, label, "")
}

// AddMemberWithToken authorizes a principal on board and optionally associates a SHA-256 hashed bearer token.
func (m *Manager) AddMemberWithToken(board, principal, label, rawToken string) (Member, error) {
	boardName, err := normalizeBoardName(board)
	if err != nil {
		return Member{}, err
	}
	cleanPrincipal := strings.TrimSpace(principal)
	if cleanPrincipal == "" {
		return Member{}, fmt.Errorf("%w: principal is required", ErrInvalidArgument)
	}
	cleanLabel := strings.TrimSpace(label)
	if len(cleanLabel) > MaxHandleBytes {
		return Member{}, fmt.Errorf("%w: label exceeds %d bytes", ErrInvalidArgument, MaxHandleBytes)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil {
		return Member{}, err
	}

	now := m.now()
	b := m.store.getOrCreateBoard(boardName, now)
	mem, exists := b.Members[cleanPrincipal]
	if !exists {
		mem = Member{
			Board:     boardName,
			Principal: cleanPrincipal,
			AddedAt:   now,
		}
	}
	if cleanLabel != "" {
		mem.Label = cleanLabel
	}
	if strings.TrimSpace(rawToken) != "" {
		mem.TokenHash = HashToken(strings.TrimSpace(rawToken))
	}
	mem.Revoked = false
	mem.RevokedAt = nil
	b.Members[cleanPrincipal] = mem
	b.UpdatedAt = now

	if err := m.store.save(); err != nil {
		return Member{}, err
	}
	m.notifySubscribersLocked()
	return mem, nil
}

// Subscribe returns a lightweight notification channel (buffered 1) for SSE updates and an unsubscribe cleanup function.
func (m *Manager) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	m.subscribers[ch] = struct{}{}
	m.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.subscribers, ch)
			m.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

// authenticateMemberToken checks rawToken against stored Member token hashes
// strictly on boardName using constant-time comparison across all members.
func (m *Manager) authenticateMemberToken(boardName, rawToken string) (string, bool, bool) {
	candidate := HashToken(rawToken)
	candidateBytes := []byte(candidate)

	targetBoard := strings.ToLower(strings.TrimSpace(boardName))
	if targetBoard == "" {
		targetBoard = DefaultBoardName
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.syncStoreLocked(); err != nil {
		if m.logf != nil {
			m.logf("teamboard: reload state before member auth: %v", err)
		}
		return "", false, false
	}

	b, ok := m.store.boards[targetBoard]
	if !ok {
		return "", false, false
	}

	var matchedPrincipal string
	matched := false
	revoked := false
	for _, mem := range b.Members {
		if mem.TokenHash == "" {
			continue
		}
		if subtle.ConstantTimeCompare(candidateBytes, []byte(mem.TokenHash)) == 1 {
			matchedPrincipal = mem.Principal
			matched = true
			revoked = mem.Revoked
		}
	}
	return matchedPrincipal, matched, revoked
}

func (m *Manager) syncStoreLocked() error {
	if m == nil || m.store == nil {
		return nil
	}
	changed, err := m.store.reloadIfChanged()
	if err != nil {
		return err
	}
	if changed {
		m.notifySubscribersLocked()
	}
	return nil
}

func (m *Manager) checkPrincipalAllowedLocked(boardName, principal string) error {
	if err := m.syncStoreLocked(); err != nil {
		return err
	}
	if b, ok := m.store.boards[boardName]; ok {
		if mem, exists := b.Members[principal]; exists && mem.Revoked {
			return fmt.Errorf("%w: principal %q is revoked on board %q", ErrRevoked, principal, boardName)
		}
	}
	return nil
}

func (m *Manager) resolveParticipantLocked(b *Board, pid, handle, principal string) (Participant, error) {
	if pid != "" {
		return m.verifyParticipantLocked(b, pid, principal)
	}
	cleanHandle := strings.TrimSpace(handle)
	matches := make([]Participant, 0)
	for _, p := range b.Participants {
		if p.BoundPrincipal != principal || p.Status != ParticipantStatusActive {
			continue
		}
		if cleanHandle != "" && !strings.EqualFold(p.Handle, cleanHandle) {
			continue
		}
		matches = append(matches, p)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) == 0 {
		return Participant{}, fmt.Errorf("%w: no active participant for principal on board %q; call team_board(action=\"join\") first", ErrInvalidArgument, b.Name)
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].JoinedAt.Equal(matches[j].JoinedAt) {
			return matches[i].JoinedAt.Before(matches[j].JoinedAt)
		}
		return matches[i].ID < matches[j].ID
	})
	parts := make([]string, 0, len(matches))
	for _, p := range matches {
		parts = append(parts, fmt.Sprintf("%s (%s)", p.ID, p.Handle))
	}
	return Participant{}, fmt.Errorf("%w: multiple active participants on board %q (%s); specify participant_id or handle", ErrInvalidArgument, b.Name, strings.Join(parts, ", "))
}

func (m *Manager) verifyParticipantLocked(b *Board, pid, principal string) (Participant, error) {
	p, ok := b.Participants[pid]
	if !ok {
		return Participant{}, fmt.Errorf("%w: participant %q on board %q", ErrNotFound, pid, b.Name)
	}
	if p.BoundPrincipal != principal {
		return Participant{}, fmt.Errorf("%w: participant %q is not bound to caller principal", ErrForbidden, pid)
	}
	if p.Status == ParticipantStatusRevoked {
		return Participant{}, fmt.Errorf("%w: participant %q has been revoked", ErrRevoked, pid)
	}
	if p.Status != ParticipantStatusActive {
		return Participant{}, fmt.Errorf("%w: participant %q is not active (%s)", ErrForbidden, pid, p.Status)
	}
	return p, nil
}

// touchParticipantAndRenewLocked verifies participant ownership, updates LastSeen,
// and implicitly renews all active claim leases held by that participant.
func (m *Manager) touchParticipantAndRenewLocked(b *Board, pid, principal string, now time.Time) (Participant, error) {
	p, err := m.verifyParticipantLocked(b, pid, principal)
	if err != nil {
		return Participant{}, err
	}
	p.LastSeen = now
	b.Participants[pid] = p
	for scope, c := range b.Claims {
		if c.ParticipantID == pid {
			ttl := c.TTLSec
			if ttl < MinLeaseTTLSec {
				ttl = m.defaultLeaseTTLSec
			}
			c.UpdatedAt = now
			c.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
			b.Claims[scope] = c
		}
	}
	b.UpdatedAt = now
	return p, nil
}

func (m *Manager) pruneAllExpiredLocked() bool {
	now := m.now()
	changed := false
	for _, b := range m.store.boards {
		if m.pruneBoardExpiredLocked(b, now) {
			changed = true
		}
	}
	return changed
}

func (m *Manager) pruneBoardExpiredLocked(b *Board, now time.Time) bool {
	changed := false
	for scope, c := range b.Claims {
		if !now.Before(c.ExpiresAt) {
			delete(b.Claims, scope)
			changed = true
		}
	}
	if m.participantIdleTTL > 0 {
		claimHolders := make(map[string]struct{}, len(b.Claims))
		for _, c := range b.Claims {
			claimHolders[c.ParticipantID] = struct{}{}
		}
		for pid, p := range b.Participants {
			if p.Status != ParticipantStatusActive {
				continue
			}
			if _, holdsClaim := claimHolders[pid]; holdsClaim {
				continue
			}
			if now.Sub(p.LastSeen) >= m.participantIdleTTL {
				leftAt := now
				p.Status = ParticipantStatusLeft
				p.LeftAt = &leftAt
				b.Participants[pid] = p
				m.inbox.unregister(pid)
				changed = true
			}
		}
	}
	return changed
}

func (m *Manager) wakeBoardWaitersLocked(boardName string) {
	for ch := range m.readWaiters[boardName] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) notifySubscribersLocked() {
	for ch := range m.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func sortedClaims(claims map[string]Claim) []Claim {
	out := make([]Claim, 0, len(claims))
	for _, c := range claims {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Scope < out[j].Scope })
	return out
}

func normalizeBoardName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		return DefaultBoardName, nil
	}
	if !validBoardName.MatchString(name) {
		return "", fmt.Errorf("%w: invalid board name %q (use 1-64 chars: a-z, 0-9, ., _, -)", ErrInvalidArgument, raw)
	}
	return name, nil
}

func parseScopes(args map[string]any) (scopes []string, multi bool, err error) {
	const maxScopes = 32
	rawList := make([]string, 0)
	if rawScope := strings.TrimSpace(argutil.Str(args, "scope", "")); rawScope != "" {
		rawList = append(rawList, rawScope)
	}
	if rawScopes, ok := args["scopes"]; ok && rawScopes != nil {
		multi = true
		switch v := rawScopes.(type) {
		case []string:
			if len(v) > maxScopes {
				return nil, false, fmt.Errorf("%w: scopes exceeds maximum of %d items", ErrInvalidArgument, maxScopes)
			}
			rawList = append(rawList, v...)
		case []any:
			if len(v) > maxScopes {
				return nil, false, fmt.Errorf("%w: scopes exceeds maximum of %d items", ErrInvalidArgument, maxScopes)
			}
			for _, item := range v {
				s, ok := item.(string)
				if !ok {
					return nil, false, fmt.Errorf("%w: scopes entries must be strings", ErrInvalidArgument)
				}
				rawList = append(rawList, s)
			}
		default:
			return nil, false, fmt.Errorf("%w: scopes must be an array of strings", ErrInvalidArgument)
		}
	}
	if len(rawList) == 0 {
		return nil, false, fmt.Errorf("%w: scope is required", ErrInvalidArgument)
	}
	seen := make(map[string]struct{}, len(rawList))
	out := make([]string, 0, len(rawList))
	for _, raw := range rawList {
		norm, err := normalizeScope(raw)
		if err != nil {
			return nil, false, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
		if len(out) > maxScopes {
			return nil, false, fmt.Errorf("%w: scopes exceeds maximum of %d items", ErrInvalidArgument, maxScopes)
		}
	}
	return out, multi, nil
}

func normalizeScope(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: scope is required", ErrInvalidArgument)
	}
	if len(s) > MaxScopeBytes {
		return "", fmt.Errorf("%w: scope exceeds %d bytes", ErrInvalidArgument, MaxScopeBytes)
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "path:") {
		norm := "path:" + s[5:]
		if !validPathScope.MatchString(norm) {
			return "", fmt.Errorf("%w: invalid path scope %q", ErrInvalidArgument, raw)
		}
		return norm, nil
	}
	if strings.HasPrefix(lower, "task:") {
		s = "task:" + s[5:]
	} else if strings.HasPrefix(lower, "resource:") {
		s = "resource:" + s[9:]
	}
	if !validScopeRaw.MatchString(s) {
		return "", fmt.Errorf("%w: invalid scope %q (allowed: task:<id>, path:<glob>, resource:<name>, or [a-zA-Z0-9._:/-]{1,128})", ErrInvalidArgument, raw)
	}
	return s, nil
}

func sanitizeRefs(raw any) (any, error) {
	if raw == nil {
		return nil, nil
	}
	switch raw.(type) {
	case map[string]any, []string, []any:
	default:
		return nil, fmt.Errorf("%w: refs must be an object or array", ErrInvalidArgument)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid refs: %w", ErrInvalidArgument, err)
	}
	if len(encoded) > MaxRefsBytes {
		return nil, fmt.Errorf("%w: refs exceeds %d bytes", ErrInvalidArgument, MaxRefsBytes)
	}
	var cloned any
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return nil, fmt.Errorf("%w: clone refs: %w", ErrInvalidArgument, err)
	}
	return cloned, nil
}

func generateParticipantID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate participant_id: %w", err)
	}
	return "p_" + hex.EncodeToString(buf[:]), nil
}

// HashToken computes the lowercase SHA-256 hex digest of a bearer token.
func HashToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}
