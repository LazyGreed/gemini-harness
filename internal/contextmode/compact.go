package contextmode

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const maxActionableSnippetBytes = 160

var actionableTokens = []string{
	"error",
	"fail",
	"panic",
	"fatal",
	"warn",
	"exception",
	"timeout",
	"exit ",
	"status=",
	"assert",
}

// CompactSequence folds older principal-scoped entries into a single deterministic,
// prefix-stable digest entry while retaining the newest KeepRecent entries untouched.
// Already-compacted digest entries (metadata["kind"] == "compact_digest") are excluded,
// and original .raw/.idx.json files remain immutable and queryable.
func (s *Store) CompactSequence(ctx context.Context, req CompactRequest) (CompactResult, error) {
	if err := ctx.Err(); err != nil {
		return CompactResult{}, fmt.Errorf("contextmode: compact canceled: %w", err)
	}
	for _, id := range req.EntryIDs {
		if err := id.Validate(); err != nil {
			return CompactResult{}, err
		}
	}
	if req.KeepRecent < 0 {
		return CompactResult{}, fmt.Errorf("%w: keep_recent must be >= 0", ErrInvalidRequest)
	}
	keepRecent := req.KeepRecent
	if keepRecent == 0 {
		keepRecent = defaultCompactKeepRecent
	}
	if req.MaxSummaryBytes < 0 {
		return CompactResult{}, fmt.Errorf("%w: max_summary_bytes must be >= 0", ErrInvalidRequest)
	}
	maxSummaryBytes := req.MaxSummaryBytes
	if maxSummaryBytes == 0 {
		maxSummaryBytes = defaultCompactMaxSummaryBytes
	}
	digestSource := strings.TrimSpace(req.DigestSource)
	if digestSource == "" {
		digestSource = compactDigestSourceDefault
	}

	principal := principalFromContext(ctx)

	s.mu.RLock()
	if s.root == nil {
		s.mu.RUnlock()
		return CompactResult{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	var targetIDs []EntryID
	if len(req.EntryIDs) > 0 {
		seen := make(map[EntryID]struct{}, len(req.EntryIDs))
		targetIDs = make([]EntryID, 0, len(req.EntryIDs))
		for _, id := range req.EntryIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			targetIDs = append(targetIDs, id)
		}
	} else {
		var err error
		targetIDs, err = s.listIDsLocked()
		if err != nil {
			s.mu.RUnlock()
			return CompactResult{}, err
		}
	}

	matched := make([]persistedIndex, 0, len(targetIDs))
	for _, id := range targetIDs {
		if err := ctx.Err(); err != nil {
			s.mu.RUnlock()
			return CompactResult{}, fmt.Errorf("contextmode: compact canceled: %w", err)
		}
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) && len(req.EntryIDs) == 0 {
				continue
			}
			s.mu.RUnlock()
			return CompactResult{}, err
		}
		if !allowedForPrincipal(idx.Entry, principal) {
			if len(req.EntryIDs) > 0 {
				s.mu.RUnlock()
				return CompactResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
			}
			continue
		}
		if req.SourcePrefix != "" && !strings.HasPrefix(idx.Entry.Source, req.SourcePrefix) {
			continue
		}
		if idx.Entry.Metadata["kind"] == compactDigestKind {
			continue
		}
		matched = append(matched, idx)
	}

	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].Entry.CreatedAt.Equal(matched[j].Entry.CreatedAt) {
			return matched[i].Entry.CreatedAt.Before(matched[j].Entry.CreatedAt)
		}
		return matched[i].Entry.ID < matched[j].Entry.ID
	})

	if len(matched) <= keepRecent {
		s.mu.RUnlock()
		return CompactResult{
			RetainedCount: len(matched),
			Skipped:       true,
		}, nil
	}

	toCompact := matched[:len(matched)-keepRecent]
	compactedIDs := make([]EntryID, len(toCompact))
	digestLines := make([]string, 0, len(toCompact))

	for i, idx := range toCompact {
		if err := ctx.Err(); err != nil {
			s.mu.RUnlock()
			return CompactResult{}, fmt.Errorf("contextmode: compact canceled: %w", err)
		}
		raw, err := s.readRawLocked(idx.Entry.ID)
		if err != nil {
			s.mu.RUnlock()
			return CompactResult{}, err
		}
		compactedIDs[i] = idx.Entry.ID
		digestLines = append(digestLines, formatDigestLine(idx.Entry, raw))
	}
	s.mu.RUnlock()

	digestText := buildCappedDigest(digestLines, maxSummaryBytes)
	meta := map[string]string{
		"kind":            compactDigestKind,
		"compacted_count": strconv.Itoa(len(toCompact)),
	}
	digestEntry, err := s.Index(ctx, digestSource, digestText, meta)
	if err != nil {
		return CompactResult{}, err
	}

	return CompactResult{
		DigestEntry:    digestEntry,
		CompactedCount: len(toCompact),
		RetainedCount:  keepRecent,
		CompactedIDs:   compactedIDs,
		Skipped:        false,
	}, nil
}

func formatDigestLine(entry Entry, raw string) string {
	shortSHA := entry.SHA256
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	snippet := firstActionableSnippet(raw)
	ts := entry.CreatedAt.UTC().Format(time.RFC3339)
	return fmt.Sprintf(
		"[%s] [ref entry_id=%s source=%s lines=%d bytes=%d sha256=%s] %s",
		ts, entry.ID, entry.Source, entry.LineCount, entry.ContentBytes, shortSHA, snippet,
	)
}

func firstActionableSnippet(raw string) string {
	fallback := ""
	start := 0
	for start < len(raw) {
		end := strings.IndexByte(raw[start:], '\n')
		var line string
		if end < 0 {
			line = raw[start:]
			start = len(raw)
		} else {
			line = raw[start : start+end]
			start += end + 1
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if fallback == "" {
			fallback = trimmed
		}
		for _, tok := range actionableTokens {
			if containsFoldLower(trimmed, tok) {
				return normalizeSnippet(trimmed)
			}
		}
	}
	if fallback == "" {
		return "(empty)"
	}
	return normalizeSnippet(fallback)
}

func normalizeSnippet(s string) string {
	compact := strings.Join(strings.Fields(s), " ")
	if len(compact) > maxActionableSnippetBytes {
		return safefs.TruncateUTF8(compact, maxActionableSnippetBytes)
	}
	return compact
}

func buildCappedDigest(lines []string, maxBytes int) string {
	if len(lines) == 0 || maxBytes <= 0 {
		return ""
	}
	var b strings.Builder
	for i, line := range lines {
		needed := len(line)
		if i > 0 {
			needed++
		}
		if b.Len()+needed > maxBytes {
			if b.Len() == 0 {
				return safefs.TruncateUTF8(line, maxBytes)
			}
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	if b.Len() < maxBytes {
		b.WriteByte('\n')
	}
	return b.String()
}
