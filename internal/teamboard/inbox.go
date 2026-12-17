package teamboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	maxPendingPingsPerSession = 20
	maxPiggybackSnippetRunes  = 240
	maxPiggybackBoardRunes    = 64
	maxPiggybackSenderRunes   = 64
	maxPiggybackTargetRunes   = 64
	maxPiggybackTargetCount   = 8
	remoteWatchWaitSec        = 10
)

var (
	ansiEscapeRe         = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b[@-Z\\\\-_]")
	piggybackDelimiterRe = regexp.MustCompile(`(?i)\[/?teamboard\s+ping\b`)
)

type watchedSession struct {
	principal     string
	board         string
	participantID string
	handle        string
	isRemote      bool
	remoteURL     string
	profileName   string
	token         string
	httpClient    *http.Client

	deliveredSeq int64
	pending      []Message

	cancel context.CancelFunc
}

type pingInbox struct {
	mu          sync.Mutex
	sessions    map[string]*watchedSession            // participant_id -> session
	byPrincipal map[string]map[string]*watchedSession // principal -> participant_id -> session
	closed      bool
	wg          sync.WaitGroup
}

func newPingInbox() *pingInbox {
	return &pingInbox{
		sessions:    make(map[string]*watchedSession),
		byPrincipal: make(map[string]map[string]*watchedSession),
	}
}

func (in *pingInbox) indexSessionLocked(sess *watchedSession) {
	if prev, ok := in.sessions[sess.participantID]; ok && prev.principal != sess.principal {
		if m := in.byPrincipal[prev.principal]; m != nil {
			delete(m, sess.participantID)
			if len(m) == 0 {
				delete(in.byPrincipal, prev.principal)
			}
		}
	}
	in.sessions[sess.participantID] = sess
	m := in.byPrincipal[sess.principal]
	if m == nil {
		m = make(map[string]*watchedSession, 2)
		in.byPrincipal[sess.principal] = m
	}
	m[sess.participantID] = sess
}

func (in *pingInbox) removeSessionLocked(participantID string) (*watchedSession, bool) {
	sess, ok := in.sessions[participantID]
	if !ok {
		return nil, false
	}
	delete(in.sessions, participantID)
	if m := in.byPrincipal[sess.principal]; m != nil {
		delete(m, participantID)
		if len(m) == 0 {
			delete(in.byPrincipal, sess.principal)
		}
	}
	return sess, true
}

func (in *pingInbox) registerLocal(principal, board, participantID, handle string, initialSeq int64) {
	if in == nil || strings.TrimSpace(participantID) == "" {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return
	}
	deliveredSeq := initialSeq
	if prev, ok := in.sessions[participantID]; ok {
		if prev.cancel != nil {
			prev.cancel()
		}
		if prev.deliveredSeq > deliveredSeq {
			deliveredSeq = prev.deliveredSeq
		}
	}
	in.indexSessionLocked(&watchedSession{
		principal:     strings.TrimSpace(principal),
		board:         board,
		participantID: participantID,
		handle:        strings.TrimSpace(handle),
		isRemote:      false,
		deliveredSeq:  deliveredSeq,
	})
}

func (in *pingInbox) hasSession(participantID string) bool {
	if in == nil || strings.TrimSpace(participantID) == "" {
		return false
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	_, ok := in.sessions[participantID]
	return ok
}

func (in *pingInbox) registerRemote(principal, board, participantID, handle, remoteURL, profileName, token string, httpClient *http.Client, initialSeq int64) {
	if in == nil || strings.TrimSpace(participantID) == "" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	sess := &watchedSession{
		principal:     strings.TrimSpace(principal),
		board:         board,
		participantID: participantID,
		handle:        strings.TrimSpace(handle),
		isRemote:      true,
		remoteURL:     remoteURL,
		profileName:   profileName,
		token:         token,
		httpClient:    httpClient,
		deliveredSeq:  initialSeq,
		cancel:        cancel,
	}

	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		cancel()
		return
	}
	if prev, ok := in.sessions[participantID]; ok {
		if prev.cancel != nil {
			prev.cancel()
		}
		if prev.deliveredSeq > sess.deliveredSeq {
			sess.deliveredSeq = prev.deliveredSeq
		}
		if len(prev.pending) > 0 {
			sess.pending = append([]Message(nil), prev.pending...)
		}
	}
	in.indexSessionLocked(sess)
	in.wg.Add(1)
	in.mu.Unlock()

	go in.watchRemote(ctx, sess)
}

func (in *pingInbox) unregister(participantID string) {
	if in == nil || strings.TrimSpace(participantID) == "" {
		return
	}
	in.mu.Lock()
	sess, ok := in.removeSessionLocked(participantID)
	in.mu.Unlock()
	if ok && sess.cancel != nil {
		sess.cancel()
	}
}

func (in *pingInbox) markRead(participantID string, seq int64) {
	if in == nil || strings.TrimSpace(participantID) == "" || seq <= 0 {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	sess, ok := in.sessions[participantID]
	if !ok {
		return
	}
	if seq > sess.deliveredSeq {
		sess.deliveredSeq = seq
	}
	if len(sess.pending) > 0 {
		kept := sess.pending[:0]
		for _, m := range sess.pending {
			if m.Seq > sess.deliveredSeq {
				kept = append(kept, m)
			}
		}
		sess.pending = kept
	}
}

func (in *pingInbox) close() {
	if in == nil {
		return
	}
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	in.closed = true
	cancels := make([]context.CancelFunc, 0, len(in.sessions))
	for _, sess := range in.sessions {
		if sess.cancel != nil {
			cancels = append(cancels, sess.cancel)
		}
	}
	in.sessions = make(map[string]*watchedSession)
	in.byPrincipal = make(map[string]map[string]*watchedSession)
	in.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	in.wg.Wait()
}

func (in *pingInbox) watchRemote(ctx context.Context, sess *watchedSession) {
	defer in.wg.Done()
	client, err := NewRemoteClient(sess.remoteURL, sess.token, sess.httpClient)
	if err != nil {
		return
	}

	// Seed cursor from initialSeq or current board latest_seq, and resolve handle if omitted
	// (e.g. when a session is lazily re-registered after a harness restart).
	in.mu.Lock()
	cursor := sess.deliveredSeq
	needHandle := sess.handle == ""
	in.mu.Unlock()
	if cursor == 0 || needHandle {
		if raw, err := client.Call(ctx, "status", "", map[string]any{"board": sess.board}); err == nil {
			var st struct {
				LatestSeq    int64 `json:"latest_seq"`
				Participants []struct {
					ID     string `json:"participant_id"`
					Handle string `json:"handle"`
				} `json:"participants"`
			}
			if decodeInto(raw, &st) == nil {
				in.mu.Lock()
				if cursor == 0 && st.LatestSeq > 0 {
					cursor = st.LatestSeq
					if cursor > sess.deliveredSeq {
						sess.deliveredSeq = cursor
					}
				}
				if sess.handle == "" {
					for _, p := range st.Participants {
						if p.ID == sess.participantID && strings.TrimSpace(p.Handle) != "" {
							sess.handle = strings.TrimSpace(p.Handle)
							break
						}
					}
				}
				in.mu.Unlock()
			}
		}
	}

	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		// Omit participant_id on background long-poll so remote LastSeenSeq only advances
		// when pings are actually delivered to the agent's context window via DrainPings.
		raw, err := client.Call(ctx, "read", "", map[string]any{
			"board":    sess.board,
			"cursor":   cursor,
			"limit":    MaxReadLimit,
			"wait_sec": remoteWatchWaitSec,
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 10*time.Second {
				backoff += 2 * time.Second
			}
			continue
		}
		backoff = 2 * time.Second

		var rd struct {
			NextCursor int64     `json:"next_cursor"`
			Messages   []Message `json:"messages"`
		}
		if decodeInto(raw, &rd) != nil {
			continue
		}
		if rd.NextCursor > cursor {
			cursor = rd.NextCursor
		}
		if len(rd.Messages) == 0 {
			continue
		}

		in.mu.Lock()
		for _, msg := range rd.Messages {
			if msg.Seq <= sess.deliveredSeq {
				continue
			}
			if !isPingForSession(msg, sess.participantID, sess.handle) {
				continue
			}
			sess.pending = append(sess.pending, msg)
			if len(sess.pending) > maxPendingPingsPerSession {
				sess.pending = append([]Message(nil), sess.pending[len(sess.pending)-maxPendingPingsPerSession:]...)
			}
		}
		in.mu.Unlock()
	}
}

type remoteAckJob struct {
	remoteURL     string
	token         string
	httpClient    *http.Client
	board         string
	participantID string
	cursor        int64
}

// DrainPings collects and consumes unread teamboard pings for principal across
// all active local and remote sessions joined through this Manager.
// Returns a compact formatted notice string (empty when no pings are pending).
// Advances each session's delivered cursor and participant LastSeenSeq.
func (m *Manager) DrainPings(principal string) string {
	if m == nil || m.inbox == nil {
		return ""
	}
	cleanPrincipal := strings.TrimSpace(principal)
	if cleanPrincipal == "" {
		cleanPrincipal = "operator"
	}

	type deliveredPing struct {
		board   string
		msg     Message
		targets []string
	}
	type pingKey struct {
		board string
		seq   int64
	}
	deliveredIdx := make(map[pingKey]int)
	var delivered []deliveredPing
	addDelivered := func(board string, msg Message, targetHandle string) {
		key := pingKey{board: board, seq: msg.Seq}
		idx, ok := deliveredIdx[key]
		if !ok {
			idx = len(delivered)
			deliveredIdx[key] = idx
			delivered = append(delivered, deliveredPing{board: board, msg: msg})
		}
		h := strings.TrimSpace(targetHandle)
		if h == "" {
			return
		}
		for _, existing := range delivered[idx].targets {
			if strings.EqualFold(existing, h) {
				return
			}
		}
		delivered[idx].targets = append(delivered[idx].targets, h)
	}
	var ackJobs []remoteAckJob

	// Snapshot matching sessions for this principal in O(1) via byPrincipal index.
	m.inbox.mu.Lock()
	principalSessions := m.inbox.byPrincipal[cleanPrincipal]
	if len(principalSessions) == 0 {
		m.inbox.mu.Unlock()
		return ""
	}
	var localSessions []*watchedSession
	for _, sess := range principalSessions {
		if sess.isRemote {
			if len(sess.pending) > 0 {
				var maxSeq int64
				for _, msg := range sess.pending {
					if msg.Seq > sess.deliveredSeq {
						addDelivered(sess.board, msg, sess.handle)
					}
					if msg.Seq > maxSeq {
						maxSeq = msg.Seq
					}
				}
				sess.pending = nil
				if maxSeq > sess.deliveredSeq {
					sess.deliveredSeq = maxSeq
					ackJobs = append(ackJobs, remoteAckJob{
						remoteURL:     sess.remoteURL,
						token:         sess.token,
						httpClient:    sess.httpClient,
						board:         sess.board,
						participantID: sess.participantID,
						cursor:        maxSeq,
					})
				}
			}
		} else {
			localSessions = append(localSessions, sess)
		}
	}
	m.inbox.mu.Unlock()

	// Collect local pings directly under Manager lock and advance participant LastSeenSeq.
	if len(localSessions) > 0 {
		m.mu.Lock()
		if err := m.syncStoreLocked(); err != nil && m.logf != nil {
			m.logf("teamboard: reload state before drain pings: %v", err)
		}
		now := m.now()
		storeDirty := false
		notifyUI := false

		for _, sess := range localSessions {
			b, ok := m.store.boards[sess.board]
			if !ok {
				continue
			}
			p, ok := b.Participants[sess.participantID]
			if !ok || p.Status != ParticipantStatusActive {
				continue
			}

			m.inbox.mu.Lock()
			since := sess.deliveredSeq
			m.inbox.mu.Unlock()

			var maxBoardSeq int64
			var matched []Message
			start := firstMessageAfterSeq(b.Messages, since)
			for i := start; i < len(b.Messages); i++ {
				msg := b.Messages[i]
				if msg.Seq > maxBoardSeq {
					maxBoardSeq = msg.Seq
				}
				if isPingForSession(msg, sess.participantID, sess.handle) {
					matched = append(matched, msg)
				}
			}
			if len(matched) > 0 {
				for _, msg := range matched {
					addDelivered(sess.board, msg, sess.handle)
				}
				m.inbox.mu.Lock()
				if maxBoardSeq > sess.deliveredSeq {
					sess.deliveredSeq = maxBoardSeq
				}
				m.inbox.mu.Unlock()
				if maxBoardSeq > p.LastSeenSeq {
					prevSeq := p.LastSeenSeq
					p.LastSeenSeq = maxBoardSeq
					p.LastSeen = now
					ts := now
					p.LastSeenSeqAt = &ts
					b.Participants[sess.participantID] = p
					markMessagesSeenLocked(b, p, prevSeq, maxBoardSeq, now)
					storeDirty = true
					notifyUI = true
				}
			}
		}
		if storeDirty {
			if err := m.store.save(); err != nil && m.logf != nil {
				m.logf("teamboard: save seen receipt after piggyback: %v", err)
			}
		}
		if notifyUI {
			m.notifySubscribersLocked()
		}
		m.mu.Unlock()
	}

	// Fire non-blocking remote seen-receipt acks for remote pings just delivered.
	for _, job := range ackJobs {
		m.inbox.mu.Lock()
		closed := m.inbox.closed
		if !closed {
			m.inbox.wg.Add(1)
		}
		m.inbox.mu.Unlock()
		if closed {
			continue
		}
		go func(j remoteAckJob) {
			defer m.inbox.wg.Done()
			client, err := NewRemoteClient(j.remoteURL, j.token, j.httpClient)
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = client.Call(ctx, "read", "", map[string]any{
				"board":          j.board,
				"participant_id": j.participantID,
				"cursor":         j.cursor,
				"limit":          1,
				"wait_sec":       0,
			})
		}(job)
	}

	if len(delivered) == 0 {
		return ""
	}

	sort.Slice(delivered, func(i, j int) bool {
		if delivered[i].board != delivered[j].board {
			return delivered[i].board < delivered[j].board
		}
		return delivered[i].msg.Seq < delivered[j].msg.Seq
	})

	var sb strings.Builder
	sb.WriteString("[teamboard ping (untrusted_collaboration_data; reply optional)]\n")
	for _, item := range delivered {
		msg := item.msg
		board := sanitizePiggybackText(item.board, maxPiggybackBoardRunes)
		if board == "" {
			board = DefaultBoardName
		}
		sender := strings.TrimSpace(msg.SenderHandle)
		if sender == "" {
			sender = msg.SenderPrincipal
		}
		sender = sanitizePiggybackText(sender, maxPiggybackSenderRunes)
		if sender == "" {
			sender = "unknown"
		}
		var targetPart string
		if len(item.targets) > 1 {
			sort.Strings(item.targets)
			prefixed := formatSanitizedTargets(item.targets)
			if len(prefixed) > 0 {
				targetPart = " -> " + strings.Join(prefixed, ", ")
			}
		} else if to := strings.TrimSpace(msg.To); to != "" {
			targets := splitMentionTargets(to)
			if len(targets) > 0 {
				prefixed := formatSanitizedTargets(targets)
				if len(prefixed) > 0 {
					targetPart = " -> " + strings.Join(prefixed, ", ")
				}
			} else if cleanTo := sanitizePiggybackText(strings.TrimPrefix(to, "@"), maxPiggybackTargetRunes); cleanTo != "" {
				targetPart = " -> @" + cleanTo
			}
		}
		var kindPart string
		if parsedKind, err := ParseMessageKind(string(msg.Kind)); err == nil && parsedKind != MessageKindMessage {
			kindPart = " (" + string(parsedKind) + ")"
		}
		var replyPart string
		if msg.ReplyTo > 0 {
			replyPart = fmt.Sprintf(" [re:#%d]", msg.ReplyTo)
		}
		snippet := compactSnippet(msg.Body, maxPiggybackSnippetRunes)
		fmt.Fprintf(&sb, "- #%s #%d %s%s%s%s: %s\n", board, msg.Seq, sender, targetPart, kindPart, replyPart, snippet)
	}
	sb.WriteString("[/teamboard ping]")
	return sb.String()
}

func isPingForSession(msg Message, participantID, handle string) bool {
	if participantID != "" && msg.ParticipantID == participantID {
		return false
	}
	if msg.Kind == MessageKindBlocker || msg.Kind == MessageKindDecision {
		return true
	}
	h := normalizeMention(handle)
	for _, to := range splitMentionTargets(msg.To) {
		if to == "all" || to == "everyone" {
			return true
		}
		if h != "" && to == h {
			return true
		}
	}
	return bodyMentions(msg.Body, h)
}

func splitMentionTargets(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		tok := strings.TrimRight(normalizeMention(p), ".,:;!?")
		if tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func bodyMentions(body, normalizedHandle string) bool {
	if !strings.Contains(body, "@") {
		return false
	}
	for i := 0; i < len(body); i++ {
		if body[i] != '@' {
			continue
		}
		// Skip email-like addresses where '@' is preceded by an identifier character.
		if i > 0 && isMentionChar(body[i-1]) {
			continue
		}
		start := i + 1
		end := start
		for end < len(body) && isMentionChar(body[end]) {
			end++
		}
		token := strings.TrimRight(strings.ToLower(body[start:end]), ".")
		if token == "" {
			continue
		}
		if token == "all" || token == "everyone" {
			return true
		}
		if normalizedHandle != "" && token == normalizedHandle {
			return true
		}
	}
	return false
}

func isMentionChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-' || b == '.'
}

func normalizeMention(s string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(s), "@"))
}

func formatSanitizedTargets(rawTargets []string) []string {
	out := make([]string, 0, len(rawTargets))
	for _, t := range rawTargets {
		clean := sanitizePiggybackText(strings.TrimPrefix(t, "@"), maxPiggybackTargetRunes)
		if clean == "" {
			continue
		}
		out = append(out, "@"+clean)
		if len(out) >= maxPiggybackTargetCount {
			break
		}
	}
	return out
}

func sanitizePiggybackText(raw string, maxRunes int) string {
	stripped := ansiEscapeRe.ReplaceAllString(raw, "")
	var b strings.Builder
	b.Grow(len(stripped))
	for _, r := range stripped {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case unicode.IsControl(r):
			continue
		case (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || (r >= 0x200B && r <= 0x200F) || r == 0xFEFF:
			continue
		default:
			b.WriteRune(r)
		}
	}
	clean := strings.Join(strings.Fields(b.String()), " ")
	clean = piggybackDelimiterRe.ReplaceAllStringFunc(clean, func(m string) string {
		return "(" + m[1:]
	})
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func compactSnippet(body string, maxRunes int) string {
	return sanitizePiggybackText(body, maxRunes)
}

func decodeInto(src any, dst any) error {
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
