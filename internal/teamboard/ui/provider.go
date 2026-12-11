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

// Capabilities advertises which mutations the active UI server supports.
type Capabilities struct {
	Post         bool `json:"post"`
	RevokeClaim  bool `json:"revoke_claim"`
	RevokeMember bool `json:"revoke_member"`
	AddMember    bool `json:"add_member"`
}

// PostRequest carries a human/operator chat message posted from the UI.
type PostRequest struct {
	Profile string
	Board   string
	Handle  string
	Body    string
	Kind    string
	To      string
	ReplyTo int64
}

// BoardView is the normalized payload returned by GET /api/board.
type BoardView struct {
	OK          bool                    `json:"ok"`
	Mode        string                  `json:"mode"`
	Profile     string                  `json:"profile,omitempty"`
	ProfileRole string                  `json:"profile_role,omitempty"`
	CanPost     bool                    `json:"can_post"`
	HumanHandle string                  `json:"human_handle,omitempty"`
	Board       string                  `json:"board"`
	Boards      []string                `json:"boards"`
	Snapshot    teamboard.BoardSnapshot `json:"snapshot"`
	Blockers    []teamboard.Message     `json:"blockers"`
	GeneratedAt time.Time               `json:"generated_at"`
}

// Provider supplies Team Board data and real-time update notifications to UIServer.
type Provider interface {
	Mode() string
	DefaultProfile() string
	DefaultBoard() string
	Profiles() []teamboard.CredentialProfileSummary
	Snapshot(ctx context.Context, profile, board string) (BoardView, error)
	Subscribe(ctx context.Context, profile, board string) (<-chan struct{}, func())
}

// PostActions is implemented by providers that support posting chat/decision messages.
type PostActions interface {
	Post(ctx context.Context, req PostRequest) (teamboard.Message, error)
}

// OperatorActions is implemented only by local providers to expose operator-only mutations.
type OperatorActions interface {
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
		CanPost:     true,
		HumanHandle: "Operator",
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

func (p *LocalProvider) Post(_ context.Context, req PostRequest) (teamboard.Message, error) {
	handle := strings.TrimSpace(req.Handle)
	if handle == "" {
		handle = "Operator"
	}
	return p.mgr.OperatorPostEx(req.Board, handle, req.Body, req.Kind, req.To, req.ReplyTo)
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
	humanHandle    string
	writable       bool
	pollInterval   time.Duration
	httpClient     *http.Client

	mu             sync.Mutex
	participantIDs map[string]string // "profile|board|handle" -> participant_id
}

// RemoteOptions configures a RemoteProvider.
type RemoteOptions struct {
	DefaultProfile string
	DefaultBoard   string
	HumanHandle    string
	Writable       bool
	PollInterval   time.Duration
	HTTPClient     *http.Client
}

// NewRemoteProvider creates a remote board viewer (and optional human chat client) backed by store.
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
	handle := strings.TrimSpace(opts.HumanHandle)
	if handle == "" {
		handle = "Human"
	}
	return &RemoteProvider{
		store:          store,
		defaultProfile: strings.TrimSpace(opts.DefaultProfile),
		defaultBoard:   strings.TrimSpace(opts.DefaultBoard),
		humanHandle:    handle,
		writable:       opts.Writable,
		pollInterval:   poll,
		httpClient:     opts.HTTPClient,
		participantIDs: make(map[string]string),
	}, nil
}

func (p *RemoteProvider) Mode() string           { return ModeRemote }
func (p *RemoteProvider) DefaultProfile() string { return p.defaultProfile }
func (p *RemoteProvider) DefaultBoard() string   { return p.defaultBoard }

func (p *RemoteProvider) Profiles() []teamboard.CredentialProfileSummary {
	return p.store.List()
}

func (p *RemoteProvider) canPostProfile(prof teamboard.CredentialProfile) bool {
	return p.writable || strings.EqualFold(strings.TrimSpace(prof.Role), "human")
}

func (p *RemoteProvider) resolveProfile(requested string) (teamboard.CredentialProfile, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = p.defaultProfile
	}
	if name == "" {
		list := p.store.List()
		if len(list) == 0 {
			return teamboard.CredentialProfile{}, fmt.Errorf("%w: no credential profiles configured (use `gemini-harness teamboard profile set`)", teamboard.ErrNotFound)
		}
		name = list[0].Name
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

	role := strings.TrimSpace(prof.Role)
	if role == "" {
		if p.writable {
			role = "human"
		} else {
			role = "viewer"
		}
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
		ProfileRole: role,
		CanPost:     p.canPostProfile(prof),
		HumanHandle: p.humanHandle,
		Board:       board,
		Boards:      []string{board},
		Snapshot:    bSnap,
		Blockers:    extractBlockers(readResp.Messages),
		GeneratedAt: now,
	}, nil
}

// Post joins the remote board lazily as a human participant and posts a message/decision.
// Forbidden unless the selected profile has role="human" or RemoteOptions.Writable is true.
func (p *RemoteProvider) Post(ctx context.Context, req PostRequest) (teamboard.Message, error) {
	prof, err := p.resolveProfile(req.Profile)
	if err != nil {
		return teamboard.Message{}, err
	}
	if !p.canPostProfile(prof) {
		return teamboard.Message{}, fmt.Errorf("%w: posting disabled for profile %q (set --role human on profile or pass --writable)", teamboard.ErrForbidden, prof.Name)
	}
	board := p.resolveBoard(prof, req.Board)
	handle := strings.TrimSpace(req.Handle)
	if handle == "" {
		handle = p.humanHandle
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return teamboard.Message{}, fmt.Errorf("%w: body is required", teamboard.ErrInvalidArgument)
	}
	kind, err := teamboard.ParseMessageKind(req.Kind)
	if err != nil {
		return teamboard.Message{}, err
	}

	client, err := teamboard.NewRemoteClient(prof.URL, prof.Token, p.httpClient)
	if err != nil {
		return teamboard.Message{}, err
	}

	key := prof.Name + "|" + board + "|" + handle
	ensureJoined := func(force bool) (string, error) {
		p.mu.Lock()
		pid := p.participantIDs[key]
		p.mu.Unlock()
		if pid != "" && !force {
			return pid, nil
		}
		raw, err := client.Call(ctx, "join", "", map[string]any{
			"board":  board,
			"handle": handle,
		})
		if err != nil {
			return "", err
		}
		var joined struct {
			ParticipantID string `json:"participant_id"`
		}
		if err := remarshal(raw, &joined); err != nil {
			return "", fmt.Errorf("decode remote join: %w", err)
		}
		if strings.TrimSpace(joined.ParticipantID) == "" {
			return "", errors.New("remote join returned empty participant_id")
		}
		p.mu.Lock()
		p.participantIDs[key] = joined.ParticipantID
		p.mu.Unlock()
		return joined.ParticipantID, nil
	}

	doPost := func(pid string) (teamboard.Message, error) {
		args := map[string]any{
			"board":          board,
			"participant_id": pid,
			"kind":           string(kind),
			"body":           body,
		}
		if to := strings.TrimSpace(req.To); to != "" {
			args["to"] = to
		}
		if req.ReplyTo > 0 {
			args["reply_to"] = req.ReplyTo
		}
		raw, err := client.Call(ctx, "post", "", args)
		if err != nil {
			return teamboard.Message{}, err
		}
		var posted struct {
			Message teamboard.Message `json:"message"`
		}
		if err := remarshal(raw, &posted); err != nil {
			return teamboard.Message{}, fmt.Errorf("decode remote post: %w", err)
		}
		return posted.Message, nil
	}

	pid, err := ensureJoined(false)
	if err != nil {
		return teamboard.Message{}, err
	}
	msg, err := doPost(pid)
	if errors.Is(err, teamboard.ErrNotFound) {
		// Remote board may have rotated/restarted; re-join once and retry.
		pid, err = ensureJoined(true)
		if err != nil {
			return teamboard.Message{}, err
		}
		return doPost(pid)
	}
	return msg, err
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
