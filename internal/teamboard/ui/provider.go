// Package ui serves the dedicated loopback Team Board dashboard on its own port
// (default 127.0.0.1:8768), keeping the agent JSON API port (:8767) free of browser state.
package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

const (
	ModeLocal  = "local"
	ModeRemote = "remote"
)

// Capabilities advertises which operator mutations the active UI server supports.
type Capabilities struct {
	Post         bool `json:"post"`
	RevokeClaim  bool `json:"revoke_claim"`
	RevokeMember bool `json:"revoke_member"`
	AddMember    bool `json:"add_member"`
}

// BoardView is the normalized payload returned by GET /api/board.
type BoardView struct {
	OK          bool                    `json:"ok"`
	Mode        string                  `json:"mode"`
	Profile     string                  `json:"profile,omitempty"`
	Board       string                  `json:"board"`
	Boards      []string                `json:"boards"`
	Snapshot    teamboard.BoardSnapshot `json:"snapshot"`
	Blockers    []teamboard.Message     `json:"blockers"`
	GeneratedAt time.Time               `json:"generated_at"`
}

// Provider supplies read-only Team Board data and update notifications to UIServer.
type Provider interface {
	Mode() string
	DefaultProfile() string
	DefaultBoard() string
	Profiles() []teamboard.CredentialProfileSummary
	Snapshot(ctx context.Context, profile, board string) (BoardView, error)
	Subscribe(ctx context.Context, profile, board string) (<-chan struct{}, func())
}

// OperatorActions is optionally implemented by local providers to expose operator controls.
type OperatorActions interface {
	Post(board, handle, body string) (teamboard.Message, error)
	RevokeClaim(board, scope string) error
	RevokeMember(board, target string) error
	AddMember(board, principal, label string) (teamboard.Member, string, error)
}

// LocalProvider backs the dashboard with a live in-process *teamboard.Manager.
type LocalProvider struct {
	mgr          *teamboard.Manager
	defaultBoard string
}

// NewLocalProvider creates a local operator provider wrapping mgr.
func NewLocalProvider(mgr *teamboard.Manager) (*LocalProvider, error) {
	if mgr == nil {
		return nil, errors.New("teamboard ui: manager is required")
	}
	return &LocalProvider{
		mgr:          mgr,
		defaultBoard: teamboard.DefaultBoardName,
	}, nil
}

func (p *LocalProvider) Mode() string           { return ModeLocal }
func (p *LocalProvider) DefaultProfile() string { return "" }
func (p *LocalProvider) DefaultBoard() string   { return p.defaultBoard }

func (p *LocalProvider) Profiles() []teamboard.CredentialProfileSummary {
	if p.mgr == nil || p.mgr.Profiles() == nil {
		return []teamboard.CredentialProfileSummary{}
	}
	return p.mgr.Profiles().List()
}

func (p *LocalProvider) Snapshot(_ context.Context, _, board string) (BoardView, error) {
	snap := p.mgr.Snapshot()
	boardNames := make([]string, 0, len(snap.Boards))
	byName := make(map[string]teamboard.BoardSnapshot, len(snap.Boards))
	for _, b := range snap.Boards {
		boardNames = append(boardNames, b.Name)
		byName[b.Name] = b
	}
	sort.Strings(boardNames)

	selected := strings.ToLower(strings.TrimSpace(board))
	if selected == "" {
		if len(boardNames) > 0 {
			selected = boardNames[0]
		} else {
			selected = teamboard.DefaultBoardName
		}
	}

	bSnap, ok := byName[selected]
	if !ok {
		bSnap = teamboard.BoardSnapshot{
			Name:         selected,
			Participants: []teamboard.Participant{},
			Messages:     []teamboard.Message{},
			Claims:       []teamboard.Claim{},
			Members:      []teamboard.Member{},
		}
	}

	return BoardView{
		OK:          true,
		Mode:        ModeLocal,
		Board:       selected,
		Boards:      boardNames,
		Snapshot:    bSnap,
		Blockers:    extractBlockers(bSnap.Messages),
		GeneratedAt: snap.GeneratedAt,
	}, nil
}

func (p *LocalProvider) Subscribe(_ context.Context, _, _ string) (<-chan struct{}, func()) {
	return p.mgr.Subscribe()
}

func (p *LocalProvider) Post(board, handle, body string) (teamboard.Message, error) {
	if strings.TrimSpace(handle) == "" {
		handle = "Operator"
	}
	return p.mgr.OperatorPost(board, handle, body)
}

func (p *LocalProvider) RevokeClaim(board, scope string) error {
	return p.mgr.RevokeClaim(board, scope)
}

func (p *LocalProvider) RevokeMember(board, target string) error {
	return p.mgr.RevokeMember(board, target)
}

func (p *LocalProvider) AddMember(board, principal, label string) (teamboard.Member, string, error) {
	tokBytes := make([]byte, 32)
	if _, err := rand.Read(tokBytes); err != nil {
		return teamboard.Member{}, "", fmt.Errorf("generate member token: %w", err)
	}
	rawToken := "tb_" + hex.EncodeToString(tokBytes)
	mem, err := p.mgr.AddMemberWithToken(board, principal, label, rawToken)
	if err != nil {
		return teamboard.Member{}, "", err
	}
	return mem, rawToken, nil
}

// RemoteProvider backs the dashboard with a ProfileStore proxying to remote :8767 servers.
type RemoteProvider struct {
	store          *teamboard.ProfileStore
	defaultProfile string
	defaultBoard   string
	pollInterval   time.Duration
	httpClient     *http.Client
}

// RemoteOptions configures a RemoteProvider.
type RemoteOptions struct {
	DefaultProfile string
	DefaultBoard   string
	PollInterval   time.Duration
	HTTPClient     *http.Client
}

// NewRemoteProvider creates a read-only remote board viewer backed by store.
func NewRemoteProvider(store *teamboard.ProfileStore, opts RemoteOptions) (*RemoteProvider, error) {
	if store == nil {
		return nil, errors.New("teamboard ui: profile store is required")
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 3 * time.Second
	}
	if poll < 500*time.Millisecond {
		poll = 500 * time.Millisecond
	}
	return &RemoteProvider{
		store:          store,
		defaultProfile: strings.TrimSpace(opts.DefaultProfile),
		defaultBoard:   strings.TrimSpace(opts.DefaultBoard),
		pollInterval:   poll,
		httpClient:     opts.HTTPClient,
	}, nil
}

func (p *RemoteProvider) Mode() string           { return ModeRemote }
func (p *RemoteProvider) DefaultProfile() string { return p.defaultProfile }
func (p *RemoteProvider) DefaultBoard() string   { return p.defaultBoard }

func (p *RemoteProvider) Profiles() []teamboard.CredentialProfileSummary {
	return p.store.List()
}

func (p *RemoteProvider) resolveProfile(requested string) (teamboard.CredentialProfile, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = p.defaultProfile
	}
	if name == "" {
		list := p.store.List()
		if len(list) == 1 {
			name = list[0].Name
		} else if len(list) == 0 {
			return teamboard.CredentialProfile{}, fmt.Errorf("%w: no credential profiles configured (use `gemini-harness teamboard profile set`)", teamboard.ErrNotFound)
		} else {
			name = list[0].Name
		}
	}
	prof, ok := p.store.Get(name)
	if !ok {
		return teamboard.CredentialProfile{}, fmt.Errorf("%w: credential profile %q", teamboard.ErrNotFound, name)
	}
	return prof, nil
}

func (p *RemoteProvider) resolveBoard(prof teamboard.CredentialProfile, requested string) string {
	if b := strings.ToLower(strings.TrimSpace(requested)); b != "" {
		return b
	}
	if b := strings.ToLower(strings.TrimSpace(prof.Board)); b != "" {
		return b
	}
	if b := strings.ToLower(strings.TrimSpace(p.defaultBoard)); b != "" {
		return b
	}
	return teamboard.DefaultBoardName
}

func (p *RemoteProvider) Snapshot(ctx context.Context, profileName, boardName string) (BoardView, error) {
	prof, err := p.resolveProfile(profileName)
	if err != nil {
		return BoardView{}, err
	}
	board := p.resolveBoard(prof, boardName)
	client, err := teamboard.NewRemoteClient(prof.URL, prof.Token, p.httpClient)
	if err != nil {
		return BoardView{}, err
	}

	statusRaw, err := client.Call(ctx, "status", "", map[string]any{
		"board": board,
	})
	if err != nil {
		return BoardView{}, err
	}
	readRaw, err := client.Call(ctx, "read", "", map[string]any{
		"board":  board,
		"cursor": int64(0),
		"limit":  teamboard.MaxReadLimit,
	})
	if err != nil {
		return BoardView{}, err
	}

	var statusResp struct {
		Board        string                  `json:"board"`
		LatestSeq    int64                   `json:"latest_seq"`
		Participants []teamboard.Participant `json:"participants"`
		ActiveClaims []teamboard.Claim       `json:"active_claims"`
	}
	if err := remarshal(statusRaw, &statusResp); err != nil {
		return BoardView{}, fmt.Errorf("decode remote status: %w", err)
	}
	var readResp struct {
		Messages []teamboard.Message `json:"messages"`
	}
	if err := remarshal(readRaw, &readResp); err != nil {
		return BoardView{}, fmt.Errorf("decode remote read: %w", err)
	}
	if statusResp.Participants == nil {
		statusResp.Participants = []teamboard.Participant{}
	}
	if statusResp.ActiveClaims == nil {
		statusResp.ActiveClaims = []teamboard.Claim{}
	}
	if readResp.Messages == nil {
		readResp.Messages = []teamboard.Message{}
	}

	now := time.Now().UTC()
	bSnap := teamboard.BoardSnapshot{
		Name:         board,
		NextSeq:      statusResp.LatestSeq,
		UpdatedAt:    now,
		Participants: statusResp.Participants,
		Messages:     readResp.Messages,
		Claims:       statusResp.ActiveClaims,
		Members:      []teamboard.Member{},
	}
	return BoardView{
		OK:          true,
		Mode:        ModeRemote,
		Profile:     prof.Name,
		Board:       board,
		Boards:      []string{board},
		Snapshot:    bSnap,
		Blockers:    extractBlockers(readResp.Messages),
		GeneratedAt: now,
	}, nil
}

func (p *RemoteProvider) Subscribe(ctx context.Context, profileName, boardName string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	subCtx, cancel := context.WithCancel(ctx)
	var once sync.Once
	notify := func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}

	prof, err := p.resolveProfile(profileName)
	if err != nil {
		close(ch)
		cancel()
		return ch, func() {}
	}
	board := p.resolveBoard(prof, boardName)
	client, err := teamboard.NewRemoteClient(prof.URL, prof.Token, p.httpClient)
	if err != nil {
		close(ch)
		cancel()
		return ch, func() {}
	}

	waitSec := 10
	if sec := int(p.pollInterval / time.Second); sec >= 1 && sec < waitSec {
		waitSec = sec
	}

	var lastSeq int64
	var lastStatusDigest string

	checkStatus := func() bool {
		raw, err := client.Call(subCtx, "status", "", map[string]any{"board": board})
		if err != nil {
			return false
		}
		var st struct {
			LatestSeq    int64 `json:"latest_seq"`
			Participants any   `json:"participants"`
			ActiveClaims any   `json:"active_claims"`
		}
		if err := remarshal(raw, &st); err != nil {
			return false
		}
		digestBytes, _ := json.Marshal(map[string]any{
			"p": st.Participants,
			"c": st.ActiveClaims,
		})
		digest := string(digestBytes)
		changed := st.LatestSeq != lastSeq || (lastStatusDigest != "" && digest != lastStatusDigest)
		if st.LatestSeq > lastSeq {
			lastSeq = st.LatestSeq
		}
		lastStatusDigest = digest
		return changed
	}

	// Seed initial cursor & status digest synchronously before SSE sends "connected"
	// so any message arriving immediately after connect triggers an instant long-poll wakeup.
	_ = checkStatus()

	go func() {
		defer close(ch)
		for {
			if subCtx.Err() != nil {
				return
			}
			// True real-time push: remote :8767 read() wakes immediately via readWaiters on new message/revoke/leave.
			raw, err := client.Call(subCtx, "read", "", map[string]any{
				"board":    board,
				"cursor":   lastSeq,
				"limit":    teamboard.MaxReadLimit,
				"wait_sec": waitSec,
			})
			if err != nil {
				if subCtx.Err() != nil {
					return
				}
				select {
				case <-subCtx.Done():
					return
				case <-time.After(2 * time.Second):
				}
				continue
			}

			var rd struct {
				NextCursor int64               `json:"next_cursor"`
				Messages   []teamboard.Message `json:"messages"`
			}
			if err := remarshal(raw, &rd); err == nil {
				if rd.NextCursor > lastSeq {
					lastSeq = rd.NextCursor
				}
				if len(rd.Messages) > 0 {
					notify()
					continue
				}
			}

			// Long-poll timed out with no new messages: check for claim/participant changes.
			if checkStatus() {
				notify()
			}
		}
	}()

	return ch, func() {
		once.Do(cancel)
	}
}

func extractBlockers(messages []teamboard.Message) []teamboard.Message {
	out := make([]teamboard.Message, 0)
	for _, m := range messages {
		if m.Kind == teamboard.MessageKindBlocker {
			out = append(out, m)
		}
	}
	return out
}

func remarshal(src any, dst any) error {
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}
