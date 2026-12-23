package contextmode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// SampleEvenly returns deterministic uniformly spaced indices from [0, total-1].
// Returns nil when total <= 0 or maxSamples <= 0, all indices when total <= maxSamples,
// [total-1] when maxSamples == 1, and round(i*(total-1)/(maxSamples-1)) for maxSamples >= 2.
func SampleEvenly(total, maxSamples int) []int {
	if total <= 0 || maxSamples <= 0 {
		return nil
	}
	if total <= maxSamples {
		out := make([]int, total)
		for i := 0; i < total; i++ {
			out[i] = i
		}
		return out
	}
	if maxSamples == 1 {
		return []int{total - 1}
	}
	out := make([]int, maxSamples)
	span := float64(total - 1)
	denom := float64(maxSamples - 1)
	for i := 0; i < maxSamples; i++ {
		out[i] = int(math.Round(float64(i) * span / denom))
	}
	return out
}

func parseSinceExpr(expr string, now time.Time) (time.Time, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("%w: empty since_expr", ErrInvalidRequest)
	}
	if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return ts.UTC(), nil
	}
	durExpr := trimmed
	if len(durExpr) >= 5 && strings.EqualFold(durExpr[:5], "last ") {
		durExpr = strings.TrimSpace(durExpr[5:])
	}
	d, err := time.ParseDuration(durExpr)
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("%w: invalid since_expr %q", ErrInvalidRequest, expr)
	}
	return now.UTC().Add(-d), nil
}

func normalizeRecallRequest(req RecallRequest, now time.Time) (RecallRequest, error) {
	out := req
	if !out.Regex {
		out.Query = strings.TrimSpace(out.Query)
	}
	if out.Since != nil && strings.TrimSpace(out.SinceExpr) != "" {
		return RecallRequest{}, fmt.Errorf("%w: specify either since or since_expr, not both", ErrInvalidRequest)
	}
	if out.Since != nil {
		s := out.Since.UTC()
		out.Since = &s
	} else if strings.TrimSpace(out.SinceExpr) != "" {
		s, err := parseSinceExpr(out.SinceExpr, now)
		if err != nil {
			return RecallRequest{}, err
		}
		out.Since = &s
	}
	if out.Until != nil {
		u := out.Until.UTC()
		out.Until = &u
	}
	if out.Since != nil && out.Until != nil && out.Since.After(*out.Until) {
		return RecallRequest{}, fmt.Errorf("%w: since must be <= until", ErrInvalidRequest)
	}
	if out.MaxSamples < 0 {
		return RecallRequest{}, fmt.Errorf("%w: max_samples must be >= 0", ErrInvalidRequest)
	}
	if out.MaxSamples == 0 {
		out.MaxSamples = defaultMaxRecallSamples
	}
	if out.MaxSamples > maxRecallSamplesLimit {
		out.MaxSamples = maxRecallSamplesLimit
	}
	if out.MaxExcerptBytes < 0 {
		return RecallRequest{}, fmt.Errorf("%w: max_excerpt_bytes must be >= 0", ErrInvalidRequest)
	}
	if out.MaxExcerptBytes == 0 {
		out.MaxExcerptBytes = defaultMaxRecallExcerptBytes
	}
	return out, nil
}

// RecallWindow filters principal-scoped entries by an inclusive [since, until] time window,
// optional SourcePrefix, and optional keyword/regex query, sorts oldest-to-newest (tie-break EntryID),
// applies deterministic uniform sampling via SampleEvenly, and returns bounded excerpts without
// mutating stored files.
func (s *Store) RecallWindow(ctx context.Context, req RecallRequest) (RecallResult, error) {
	if err := ctx.Err(); err != nil {
		return RecallResult{}, fmt.Errorf("contextmode: recall canceled: %w", err)
	}

	now := s.currentTime()
	normReq, err := normalizeRecallRequest(req, now)
	if err != nil {
		return RecallResult{}, err
	}

	var queryRE *regexp.Regexp
	if normReq.Regex && normReq.Query != "" {
		queryRE, err = regexp.Compile(normReq.Query)
		if err != nil {
			return RecallResult{}, fmt.Errorf("%w: invalid regex %q: %w", ErrInvalidRequest, normReq.Query, err)
		}
	}
	queryTerms := uniqueTokens(tokenize(normReq.Query))
	lowerQuery := strings.ToLower(normReq.Query)

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return RecallResult{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	ids, err := s.listIDsLocked()
	if err != nil {
		return RecallResult{}, err
	}

	type matchedEntry struct {
		idx       persistedIndex
		raw       string
		rawLoaded bool
	}
	principal := principalFromContext(ctx)
	var matched []matchedEntry

	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return RecallResult{}, fmt.Errorf("contextmode: recall canceled: %w", err)
		}
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return RecallResult{}, err
		}
		if !allowedForPrincipal(idx.Entry, principal) {
			continue
		}
		if normReq.Since != nil && idx.Entry.CreatedAt.Before(*normReq.Since) {
			continue
		}
		if normReq.Until != nil && idx.Entry.CreatedAt.After(*normReq.Until) {
			continue
		}
		if normReq.SourcePrefix != "" && !strings.HasPrefix(idx.Entry.Source, normReq.SourcePrefix) {
			continue
		}

		item := matchedEntry{idx: idx}
		if normReq.Query != "" {
			if normReq.Regex {
				raw, err := s.readRawLocked(id)
				if err != nil {
					return RecallResult{}, err
				}
				if !queryRE.MatchString(raw) {
					continue
				}
				item.raw = raw
				item.rawLoaded = true
			} else {
				allTokens := len(queryTerms) > 0
				for _, term := range queryTerms {
					if postings, ok := idx.InvertedIndex[term]; !ok || len(postings) == 0 {
						allTokens = false
						break
					}
				}
				if !allTokens {
					raw, err := s.readRawLocked(id)
					if err != nil {
						return RecallResult{}, err
					}
					if !containsFoldLower(raw, lowerQuery) {
						continue
					}
					item.raw = raw
					item.rawLoaded = true
				}
			}
		}
		matched = append(matched, item)
	}

	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].idx.Entry.CreatedAt.Equal(matched[j].idx.Entry.CreatedAt) {
			return matched[i].idx.Entry.CreatedAt.Before(matched[j].idx.Entry.CreatedAt)
		}
		return matched[i].idx.Entry.ID < matched[j].idx.Entry.ID
	})

	result := RecallResult{
		TotalMatched: len(matched),
		Samples:      []RecallSample{},
	}
	if normReq.Since != nil {
		ws := *normReq.Since
		result.WindowStart = &ws
	}
	if normReq.Until != nil {
		we := *normReq.Until
		result.WindowEnd = &we
	}
	if len(matched) == 0 {
		return result, nil
	}

	indices := SampleEvenly(len(matched), normReq.MaxSamples)
	result.Sampled = len(matched) > len(indices)
	result.Samples = make([]RecallSample, 0, len(indices))

	for _, pos := range indices {
		if err := ctx.Err(); err != nil {
			return RecallResult{}, fmt.Errorf("contextmode: recall canceled: %w", err)
		}
		item := matched[pos]
		if !item.rawLoaded {
			raw, err := s.readRawLocked(item.idx.Entry.ID)
			if err != nil {
				return RecallResult{}, err
			}
			item.raw = raw
		}
		excerpt, truncated := buildRecallExcerpt(item.raw, item.idx.LineOffsets, queryRE, lowerQuery, queryTerms, normReq.MaxExcerptBytes)
		result.Samples = append(result.Samples, RecallSample{
			EntryID:   item.idx.Entry.ID,
			Source:    item.idx.Entry.Source,
			CreatedAt: item.idx.Entry.CreatedAt,
			LineCount: item.idx.Entry.LineCount,
			Excerpt:   excerpt,
			Truncated: truncated,
		})
	}

	return result, nil
}

func buildRecallExcerpt(raw string, lineOffsets []int, queryRE *regexp.Regexp, lowerQuery string, queryTerms []string, maxBytes int) (string, bool) {
	text := raw
	if len(lineOffsets) > 0 && (queryRE != nil || lowerQuery != "") {
		var matchLines []int
		if queryRE != nil {
			matchLines, _, _ = findRegexMatchingLines(raw, lineOffsets, 1, len(lineOffsets), queryRE)
		} else {
			matchLines = findLiteralMatchingLines(raw, lineOffsets, 1, len(lineOffsets), lowerQuery, queryTerms)
		}
		if len(matchLines) > 0 {
			windows := buildMergedLineWindows(matchLines[:1], 1, 1, len(lineOffsets))
			text = formatWindowedExcerpt(raw, lineOffsets, windows, false)
		}
	}
	if maxBytes > 0 && len(text) > maxBytes {
		return safefs.TruncateUTF8(text, maxBytes), true
	}
	return text, false
}
