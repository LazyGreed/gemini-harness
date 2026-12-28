package contextmode

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	rawSuffix            = ".raw"
	idxSuffix            = ".idx.json"
	maxReadRangeBytes    = int64(8 << 20)
	rangeScanBufferBytes = 64 << 10
	// CarrierMetadataKey is the canonical metadata key recording deterministic
	// carrier provenance (e.g. "guidance", "skill", "pi_extension", "hook") on an Entry.
	CarrierMetadataKey = "carrier"
)

type persistedIndexWithCarrier struct {
	persistedIndex
	Carrier string `json:"carrier,omitempty"`
}

func normalizeCarrier(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func carrierFromSourcePrefix(source string) string {
	lower := strings.ToLower(strings.TrimSpace(source))
	switch {
	case strings.HasPrefix(lower, "guidance:"):
		return "guidance"
	case strings.HasPrefix(lower, "skill:"):
		return "skill"
	case strings.HasPrefix(lower, "pi_extension:"), strings.HasPrefix(lower, "pi:"):
		return "pi_extension"
	case strings.HasPrefix(lower, "hook:"):
		return "hook"
	default:
		return ""
	}
}

func resolveCarrier(source string, meta map[string]string) string {
	if meta != nil {
		if c := normalizeCarrier(meta[CarrierMetadataKey]); c != "" {
			return c
		}
	}
	return carrierFromSourcePrefix(source)
}

// EntryCarrier returns the normalized carrier provenance recorded for entry, or ""
// when no carrier provenance is attached.
func EntryCarrier(entry Entry) string {
	if entry.Metadata != nil {
		if c := normalizeCarrier(entry.Metadata[CarrierMetadataKey]); c != "" {
			return c
		}
	}
	return carrierFromSourcePrefix(entry.Source)
}

// Store persists raw tool outputs and deterministic inverted indexes under a confined state directory.
type Store struct {
	stateDir string
	root     *os.Root
	opts     IndexOptions
	now      func() time.Time
	mu       sync.RWMutex
}

// NewStore opens or creates a confined contextmode store rooted at stateDir.
func NewStore(stateDir string, opts IndexOptions) (*Store, error) {
	if strings.ContainsRune(stateDir, 0) || strings.TrimSpace(stateDir) == "" {
		return nil, fmt.Errorf("%w: state directory is required", ErrInvalidRequest)
	}
	normOpts, err := opts.Normalize()
	if err != nil {
		return nil, err
	}
	cleanDir := filepath.Clean(stateDir)
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, fmt.Errorf("contextmode: create state dir: %w", err)
	}
	root, err := safefs.OpenRoot(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("contextmode: open root: %w", err)
	}
	s := &Store{
		stateDir: cleanDir,
		root:     root,
		opts:     normOpts,
		now:      func() time.Time { return time.Now().UTC() },
	}
	s.sweepExpiredLocked()
	return s, nil
}

// SetClock overrides the clock used for entry timestamps and TTL eviction (primarily for tests).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now != nil {
		s.now = now
	}
}

func (s *Store) currentTime() time.Time {
	s.mu.RLock()
	fn := s.now
	s.mu.RUnlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

func allowedForPrincipal(entry Entry, principal string) bool {
	if principal == "" {
		return true
	}
	return entry.OwnerPrincipal == principal
}

// Close releases the underlying confined directory handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return nil
	}
	err := s.root.Close()
	s.root = nil
	if err != nil {
		return fmt.Errorf("contextmode: close root: %w", err)
	}
	return nil
}

// Index splits content into bounded chunks, builds a deterministic inverted index,
// and persists both the raw content and index atomically.
func (s *Store) Index(ctx context.Context, source string, content string, meta map[string]string) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, fmt.Errorf("contextmode: index canceled: %w", err)
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return Entry{}, fmt.Errorf("%w: source is required", ErrInvalidRequest)
	}

	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])

	id, err := generateEntryID(digest)
	if err != nil {
		return Entry{}, fmt.Errorf("contextmode: generate entry id: %w", err)
	}

	spans := computeLineSpans(content)
	chunks, inverted := buildChunks(content, spans, s.opts)

	clonedMeta := cloneStringMap(meta)
	carrier := resolveCarrier(source, clonedMeta)
	if carrier != "" {
		if clonedMeta == nil {
			clonedMeta = make(map[string]string, 1)
		}
		clonedMeta[CarrierMetadataKey] = carrier
	}

	entry := Entry{
		ID:             id,
		Source:         source,
		OwnerPrincipal: principalFromContext(ctx),
		Metadata:       clonedMeta,
		ContentBytes:   len(content),
		LineCount:      len(spans),
		ChunkCount:     len(chunks),
		SHA256:         digest,
		CreatedAt:      s.currentTime(),
	}

	idxDoc := persistedIndexWithCarrier{
		persistedIndex: persistedIndex{
			Entry:         entry,
			LineOffsets:   lineOffsetsFromSpans(spans),
			Chunks:        chunks,
			InvertedIndex: inverted,
		},
		Carrier: carrier,
	}
	idxJSON, err := json.Marshal(idxDoc)
	if err != nil {
		return Entry{}, fmt.Errorf("contextmode: marshal index: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return Entry{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	rawPath := filepath.Join(s.stateDir, string(id)+rawSuffix)
	idxPath := filepath.Join(s.stateDir, string(id)+idxSuffix)

	if err := safefs.WriteFileAtomicNoSync(rawPath, []byte(content), 0o600); err != nil {
		return Entry{}, fmt.Errorf("contextmode: write raw content: %w", err)
	}
	if err := safefs.WriteFileAtomicNoSync(idxPath, idxJSON, 0o600); err != nil {
		_ = s.root.Remove(string(id) + rawSuffix)
		return Entry{}, fmt.Errorf("contextmode: write index: %w", err)
	}

	s.evictLocked(entry.ID)
	return entry, nil
}

// Get loads metadata for a single indexed entry.
func (s *Store) Get(ctx context.Context, id EntryID) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, fmt.Errorf("contextmode: get canceled: %w", err)
	}
	if err := id.Validate(); err != nil {
		return Entry{}, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return Entry{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	idx, err := s.loadIndexLocked(id)
	if err != nil {
		return Entry{}, err
	}
	if !allowedForPrincipal(idx.Entry, principalFromContext(ctx)) {
		return Entry{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return idx.Entry, nil
}

// List returns all indexed entries sorted newest-first (with EntryID tie-breaking).
func (s *Store) List(ctx context.Context) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("contextmode: list canceled: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return nil, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	ids, err := s.listIDsLocked()
	if err != nil {
		return nil, err
	}

	principal := principalFromContext(ctx)
	entries := make([]Entry, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("contextmode: list canceled: %w", err)
		}
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}
		if !allowedForPrincipal(idx.Entry, principal) {
			continue
		}
		entries = append(entries, idx.Entry)
	}

	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].CreatedAt.Equal(entries[j].CreatedAt) {
			return entries[i].CreatedAt.After(entries[j].CreatedAt)
		}
		return entries[i].ID < entries[j].ID
	})
	return entries, nil
}

// Delete removes both the raw content and persisted index for id.
func (s *Store) Delete(ctx context.Context, id EntryID) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("contextmode: delete canceled: %w", err)
	}
	if err := id.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	if principal := principalFromContext(ctx); principal != "" {
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			return err
		}
		if !allowedForPrincipal(idx.Entry, principal) {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
	}

	idxErr := s.root.Remove(string(id) + idxSuffix)
	rawErr := s.root.Remove(string(id) + rawSuffix)
	if errors.Is(idxErr, os.ErrNotExist) && errors.Is(rawErr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if idxErr != nil && !errors.Is(idxErr, os.ErrNotExist) {
		return fmt.Errorf("contextmode: remove index %s: %w", id, idxErr)
	}
	if rawErr != nil && !errors.Is(rawErr, os.ErrNotExist) {
		return fmt.Errorf("contextmode: remove raw %s: %w", id, rawErr)
	}
	return nil
}

// ReadRange retrieves exact lines [startLine, endLine] (1-based inclusive) from the stored raw output
// with default 1-based "N: " line number prefixes.
func (s *Store) ReadRange(ctx context.Context, id EntryID, startLine, endLine int) (string, error) {
	return s.ReadRangeWithOptions(ctx, id, startLine, endLine, ReadRangeOptions{})
}

// ReadRangeWithOptions retrieves exact lines [startLine, endLine] (1-based inclusive) from the stored raw output.
func (s *Store) ReadRangeWithOptions(ctx context.Context, id EntryID, startLine, endLine int, opts ReadRangeOptions) (string, error) {
	res, err := s.ReadRangeBounded(ctx, id, startLine, endLine, opts)
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

// ReadRangeBounded retrieves lines [startLine, endLine] (1-based inclusive), respecting opts.MaxBytes when > 0.
func (s *Store) ReadRangeBounded(ctx context.Context, id EntryID, startLine, endLine int, opts ReadRangeOptions) (ReadRangeResult, error) {
	if err := ctx.Err(); err != nil {
		return ReadRangeResult{}, fmt.Errorf("contextmode: read range canceled: %w", err)
	}
	if err := id.Validate(); err != nil {
		return ReadRangeResult{}, err
	}
	if startLine < 1 || endLine < startLine {
		return ReadRangeResult{}, fmt.Errorf("%w: start_line=%d end_line=%d", ErrInvalidRange, startLine, endLine)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return ReadRangeResult{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	idx, err := s.loadIndexLocked(id)
	if err != nil {
		return ReadRangeResult{}, err
	}
	if !allowedForPrincipal(idx.Entry, principalFromContext(ctx)) {
		return ReadRangeResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if idx.Entry.LineCount == 0 {
		return ReadRangeResult{StartLine: startLine, EndLine: startLine, TotalLines: 0}, nil
	}
	if startLine > idx.Entry.LineCount {
		return ReadRangeResult{}, fmt.Errorf("%w: start_line %d exceeds line_count %d", ErrInvalidRange, startLine, idx.Entry.LineCount)
	}
	if endLine > idx.Entry.LineCount {
		endLine = idx.Entry.LineCount
	}

	content, actualEnd, truncated, err := s.readRangeSliceLocked(id, idx.LineOffsets, startLine, endLine, opts.ShowLineNumbers(), opts.MaxBytes)
	if err != nil {
		return ReadRangeResult{}, err
	}
	res := ReadRangeResult{
		Content:    content,
		StartLine:  startLine,
		EndLine:    actualEnd,
		TotalLines: idx.Entry.LineCount,
		Truncated:  truncated,
	}
	if truncated && actualEnd < idx.Entry.LineCount {
		res.NextStartLine = actualEnd + 1
	}
	return res, nil
}

// Query executes a deterministic BM25 + exact-phrase search across matching entries
// and returns scored excerpts within req.MaxBytes.
func (s *Store) Query(ctx context.Context, req QueryRequest) (QueryResult, error) {
	if err := ctx.Err(); err != nil {
		return QueryResult{}, fmt.Errorf("contextmode: query canceled: %w", err)
	}
	normReq, err := normalizeQueryRequest(req)
	if err != nil {
		return QueryResult{}, err
	}

	var queryRE *regexp.Regexp
	if normReq.Regex {
		queryRE, err = regexp.Compile(normReq.Query)
		if err != nil {
			return QueryResult{}, fmt.Errorf("%w: invalid regex %q: %w", ErrInvalidRequest, normReq.Query, err)
		}
	}

	queryTerms := uniqueTokens(tokenize(normReq.Query))
	lowerQuery := strings.ToLower(normReq.Query)

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return QueryResult{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	var targetIDs []EntryID
	if len(normReq.EntryIDs) > 0 {
		targetIDs = normReq.EntryIDs
	} else {
		var err error
		targetIDs, err = s.listIDsLocked()
		if err != nil {
			return QueryResult{}, err
		}
	}

	type loadedEntry struct {
		idx persistedIndex
		raw string
	}
	var corpus []loadedEntry
	docFreq := make(map[string]int)
	totalChunks := 0
	totalTokens := 0

	principal := principalFromContext(ctx)
	needsFullScan := normReq.Regex || len(queryTerms) == 0 || len(normReq.EntryIDs) > 0
	for _, id := range targetIDs {
		if err := ctx.Err(); err != nil {
			return QueryResult{}, fmt.Errorf("contextmode: query canceled: %w", err)
		}
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) && len(normReq.EntryIDs) == 0 {
				continue
			}
			return QueryResult{}, err
		}
		if !allowedForPrincipal(idx.Entry, principal) {
			if len(normReq.EntryIDs) > 0 {
				return QueryResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
			}
			continue
		}
		if normReq.SourcePrefix != "" && !strings.HasPrefix(idx.Entry.Source, normReq.SourcePrefix) {
			continue
		}
		if normReq.Since != nil && idx.Entry.CreatedAt.Before(normReq.Since.UTC()) {
			continue
		}
		if normReq.Until != nil && idx.Entry.CreatedAt.After(normReq.Until.UTC()) {
			continue
		}
		for _, ch := range idx.Chunks {
			totalChunks++
			totalTokens += ch.TokenCount
		}
		hasCandidateHit := false
		for _, term := range queryTerms {
			if postings, ok := idx.InvertedIndex[term]; ok && len(postings) > 0 {
				docFreq[term] += len(postings)
				hasCandidateHit = true
			}
		}
		if !needsFullScan && !hasCandidateHit {
			continue
		}
		raw, err := s.readRawLocked(id)
		if err != nil {
			return QueryResult{}, err
		}
		corpus = append(corpus, loadedEntry{idx: idx, raw: raw})
	}

	if totalChunks == 0 {
		return QueryResult{Query: normReq.Query, Hits: []QueryHit{}}, nil
	}

	avgDocLen := float64(totalTokens) / float64(totalChunks)
	idfs := precomputeIDFs(queryTerms, docFreq, totalChunks)

	type scoredCandidate struct {
		entry      loadedEntry
		chunk      Chunk
		score      float64
		terms      []string
		matchLines []int
	}
	candidates := make([]scoredCandidate, 0, min(totalChunks, normReq.MaxHits*4))

	for _, item := range corpus {
		if normReq.Regex {
			for _, ch := range item.idx.Chunks {
				matchLines, matchedTerms, totalMatches := findRegexMatchingLines(item.raw, item.idx.LineOffsets, ch.StartLine, ch.EndLine, queryRE)
				if len(matchLines) == 0 {
					continue
				}
				score := float64(len(matchLines)) + 0.1*float64(totalMatches)
				candidates = append(candidates, scoredCandidate{
					entry:      item,
					chunk:      ch,
					score:      score,
					terms:      matchedTerms,
					matchLines: matchLines,
				})
			}
			continue
		}

		candidateChunks := make(map[int]struct{}, len(queryTerms)*4)
		for _, term := range queryTerms {
			for _, ci := range item.idx.InvertedIndex[term] {
				candidateChunks[ci] = struct{}{}
			}
		}
		// Also check chunks for exact substring match if query has punctuation/short tokens.
		for ci, ch := range item.idx.Chunks {
			chunkText := item.raw[ch.ByteOffset : ch.ByteOffset+ch.ByteLength]
			exact := containsFoldLower(chunkText, lowerQuery)
			_, hasToken := candidateChunks[ci]
			if !hasToken && !exact {
				continue
			}
			score, matched := bm25ScorePrecomputed(ch, queryTerms, idfs, avgDocLen, exact)
			if score <= 0 {
				continue
			}
			matchLines := findLiteralMatchingLines(item.raw, item.idx.LineOffsets, ch.StartLine, ch.EndLine, lowerQuery, matched)
			candidates = append(candidates, scoredCandidate{
				entry:      item,
				chunk:      ch,
				score:      score,
				terms:      matched,
				matchLines: matchLines,
			})
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].entry.idx.Entry.ID != candidates[j].entry.idx.Entry.ID {
			return candidates[i].entry.idx.Entry.ID < candidates[j].entry.idx.Entry.ID
		}
		return candidates[i].chunk.Index < candidates[j].chunk.Index
	})

	result := QueryResult{
		Query:        normReq.Query,
		Hits:         make([]QueryHit, 0, min(len(candidates), normReq.MaxHits)),
		TotalMatches: len(candidates),
	}

	windowRadius := defaultContextLines
	if normReq.ContextLines > 0 {
		windowRadius = normReq.ContextLines
	}
	showLineNumbers := normReq.ShowLineNumbers()

	remainingBytes := normReq.MaxBytes
	for _, cand := range candidates {
		if len(result.Hits) >= normReq.MaxHits {
			break
		}
		if remainingBytes <= 0 {
			result.BudgetCapped = true
			break
		}

		minBound := cand.chunk.StartLine
		maxBound := cand.chunk.EndLine
		if normReq.ContextLines > 0 {
			minBound = max(1, cand.chunk.StartLine-normReq.ContextLines)
			maxBound = min(cand.entry.idx.Entry.LineCount, cand.chunk.EndLine+normReq.ContextLines)
		}
		windows := buildMergedLineWindows(cand.matchLines, windowRadius, minBound, maxBound)
		startLine := windows[0].start
		endLine := windows[len(windows)-1].end
		excerpt := formatWindowedExcerpt(cand.entry.raw, cand.entry.idx.LineOffsets, windows, showLineNumbers)
		truncated := false
		if len(excerpt) > remainingBytes {
			excerpt = safefs.TruncateUTF8(excerpt, remainingBytes)
			truncated = true
			result.BudgetCapped = true
		}
		remainingBytes -= len(excerpt)
		result.ReturnedBytes += len(excerpt)

		result.Hits = append(result.Hits, QueryHit{
			EntryID:      cand.entry.idx.Entry.ID,
			Source:       cand.entry.idx.Entry.Source,
			ChunkIndex:   cand.chunk.Index,
			StartLine:    startLine,
			EndLine:      endLine,
			Score:        cand.score,
			MatchedTerms: cand.terms,
			Excerpt:      excerpt,
			Truncated:    truncated,
		})
	}

	if len(result.Hits) < len(candidates) && remainingBytes <= 0 {
		result.BudgetCapped = true
	}

	return result, nil
}

func (s *Store) listIDsLocked() ([]EntryID, error) {
	dirEntries, err := os.ReadDir(s.stateDir)
	if err != nil {
		return nil, fmt.Errorf("contextmode: read state dir: %w", err)
	}
	var ids []EntryID
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, idxSuffix) {
			continue
		}
		id := EntryID(strings.TrimSuffix(name, idxSuffix))
		if err := id.Validate(); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

func (s *Store) loadIndexLocked(id EntryID) (persistedIndex, error) {
	data, err := s.readFileInRootLocked(string(id) + idxSuffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return persistedIndex{}, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return persistedIndex{}, fmt.Errorf("contextmode: read index %s: %w", id, err)
	}
	var doc persistedIndexWithCarrier
	if err := json.Unmarshal(data, &doc); err != nil {
		return persistedIndex{}, fmt.Errorf("contextmode: decode index %s: %w", id, err)
	}
	carrier := normalizeCarrier(doc.Carrier)
	if carrier == "" && doc.Entry.Metadata != nil {
		carrier = normalizeCarrier(doc.Entry.Metadata[CarrierMetadataKey])
	}
	if carrier != "" {
		if doc.Entry.Metadata == nil {
			doc.Entry.Metadata = make(map[string]string, 1)
		}
		if doc.Entry.Metadata[CarrierMetadataKey] != carrier {
			doc.Entry.Metadata[CarrierMetadataKey] = carrier
		}
	}
	return doc.persistedIndex, nil
}

func (s *Store) readRawLocked(id EntryID) (string, error) {
	data, err := s.readFileInRootLocked(string(id) + rawSuffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return "", fmt.Errorf("contextmode: read raw %s: %w", id, err)
	}
	return string(data), nil
}

func (s *Store) readFileInRootLocked(name string) ([]byte, error) {
	f, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func sliceLines(raw string, lineOffsets []int, startLine, endLine int) string {
	if len(lineOffsets) == 0 || startLine < 1 || endLine < startLine {
		return ""
	}
	if startLine > len(lineOffsets) {
		return ""
	}
	if endLine > len(lineOffsets) {
		endLine = len(lineOffsets)
	}
	startByte := lineOffsets[startLine-1]
	endByte := len(raw)
	if endLine < len(lineOffsets) {
		endByte = lineOffsets[endLine]
	}
	return raw[startByte:endByte]
}

func formatNumberedLines(raw string, lineOffsets []int, startLine, endLine int) string {
	if len(lineOffsets) == 0 || startLine < 1 || endLine < startLine || startLine > len(lineOffsets) {
		return ""
	}
	if endLine > len(lineOffsets) {
		endLine = len(lineOffsets)
	}
	var b strings.Builder
	for ln := startLine; ln <= endLine; ln++ {
		fmt.Fprintf(&b, "%d: %s", ln, sliceLines(raw, lineOffsets, ln, ln))
	}
	return b.String()
}

func (s *Store) readRangeSliceLocked(id EntryID, lineOffsets []int, startLine, endLine int, numbered bool, maxBytes int) (string, int, bool, error) {
	f, err := s.root.Open(string(id) + rawSuffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", startLine, false, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return "", startLine, false, fmt.Errorf("contextmode: open raw %s: %w", id, err)
	}
	defer f.Close()

	if len(lineOffsets) >= endLine {
		info, err := f.Stat()
		if err != nil {
			return "", startLine, false, fmt.Errorf("contextmode: stat raw %s: %w", id, err)
		}
		fileSize := info.Size()
		startByte := int64(lineOffsets[startLine-1])
		if startByte < 0 || startByte > fileSize {
			return "", startLine, false, fmt.Errorf("contextmode: invalid line offset for %s at line %d", id, startLine)
		}
		endByte := fileSize
		if endLine < len(lineOffsets) {
			endByte = int64(lineOffsets[endLine])
		}
		if endByte < startByte || endByte > fileSize {
			return "", startLine, false, fmt.Errorf("contextmode: invalid line range offsets for %s lines %d-%d", id, startLine, endLine)
		}
		rangeLen := endByte - startByte
		readLen := rangeLen
		effectiveMax := maxBytes
		cappedByLimit := false
		if maxBytes > 0 {
			if limit := int64(maxBytes) + 1; readLen > limit {
				readLen = limit
			}
		} else if readLen > maxReadRangeBytes {
			readLen = maxReadRangeBytes
			effectiveMax = int(maxReadRangeBytes)
			cappedByLimit = true
		}

		data, err := io.ReadAll(io.NewSectionReader(f, startByte, readLen))
		if err != nil {
			return "", startLine, false, fmt.Errorf("contextmode: read range %s: %w", id, err)
		}
		relOffsets := make([]int, 0, endLine-startLine+1)
		for ln := startLine; ln <= endLine; ln++ {
			rel := lineOffsets[ln-1] - int(startByte)
			if rel < 0 || rel > len(data) {
				break
			}
			relOffsets = append(relOffsets, rel)
		}
		lastLine := startLine + len(relOffsets) - 1
		if lastLine < startLine {
			return "", startLine, cappedByLimit, nil
		}
		content, actualEnd, truncated := formatBoundedLinesFrom(string(data), relOffsets, startLine, lastLine, numbered, effectiveMax)
		if cappedByLimit {
			truncated = true
		}
		return content, actualEnd, truncated, nil
	}

	return readRangeSequentialBounded(f, startLine, endLine, numbered, maxBytes)
}

func readRangeSequentialBounded(r io.Reader, startLine, endLine int, numbered bool, maxBytes int) (string, int, bool, error) {
	effectiveMax := maxBytes
	if effectiveMax <= 0 {
		effectiveMax = int(maxReadRangeBytes)
	}
	br := bufio.NewReaderSize(r, rangeScanBufferBytes)
	var b strings.Builder
	lastIncluded := startLine - 1
	truncated := false
	lineNo := 1
	for lineNo <= endLine {
		var lineBuf strings.Builder
		hitEOF := false
		for {
			frag, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				if lineNo >= startLine {
					remaining := effectiveMax - b.Len() - lineBuf.Len()
					if remaining <= 0 {
						truncated = true
						break
					}
					if len(frag) > remaining {
						lineBuf.Write(frag[:remaining])
						truncated = true
						break
					}
					lineBuf.Write(frag)
				}
				continue
			}
			if lineNo >= startLine && len(frag) > 0 {
				lineBuf.Write(frag)
			}
			if err == nil {
				break
			}
			if errors.Is(err, io.EOF) {
				hitEOF = true
				break
			}
			return "", startLine, false, fmt.Errorf("contextmode: scan raw range: %w", err)
		}
		if lineNo < startLine {
			if hitEOF {
				return "", startLine, false, nil
			}
			lineNo++
			continue
		}
		if lineBuf.Len() == 0 && hitEOF {
			break
		}
		line := lineBuf.String()
		if numbered {
			line = fmt.Sprintf("%d: %s", lineNo, line)
		}
		if truncated || b.Len()+len(line) > effectiveMax {
			if b.Len() == 0 {
				b.WriteString(safefs.TruncateUTF8(line, effectiveMax))
				return b.String(), lineNo, true, nil
			}
			return b.String(), lastIncluded, true, nil
		}
		b.WriteString(line)
		lastIncluded = lineNo
		if hitEOF {
			break
		}
		lineNo++
	}
	if lastIncluded < startLine {
		return "", startLine, truncated, nil
	}
	return b.String(), lastIncluded, truncated, nil
}

func formatBoundedLines(raw string, lineOffsets []int, startLine, endLine int, numbered bool, maxBytes int) (string, int, bool) {
	if len(lineOffsets) == 0 || startLine < 1 || endLine < startLine || startLine > len(lineOffsets) {
		return "", startLine, false
	}
	if endLine > len(lineOffsets) {
		endLine = len(lineOffsets)
	}
	if maxBytes <= 0 {
		if numbered {
			return formatNumberedLines(raw, lineOffsets, startLine, endLine), endLine, false
		}
		return sliceLines(raw, lineOffsets, startLine, endLine), endLine, false
	}
	return formatBoundedLinesFrom(raw, lineOffsets[startLine-1:endLine], startLine, endLine, numbered, maxBytes)
}

func formatBoundedLinesFrom(raw string, relOffsets []int, baseLine, endLine int, numbered bool, maxBytes int) (string, int, bool) {
	if len(relOffsets) == 0 || baseLine < 1 || endLine < baseLine {
		return "", baseLine, false
	}
	maxLine := baseLine + len(relOffsets) - 1
	if endLine > maxLine {
		endLine = maxLine
	}
	sliceAt := func(ln int) string {
		idx := ln - baseLine
		start := relOffsets[idx]
		end := len(raw)
		if idx+1 < len(relOffsets) {
			end = relOffsets[idx+1]
		}
		return raw[start:end]
	}
	if maxBytes <= 0 {
		var b strings.Builder
		for ln := baseLine; ln <= endLine; ln++ {
			if numbered {
				fmt.Fprintf(&b, "%d: %s", ln, sliceAt(ln))
			} else {
				b.WriteString(sliceAt(ln))
			}
		}
		return b.String(), endLine, false
	}
	var b strings.Builder
	lastIncluded := baseLine - 1
	for ln := baseLine; ln <= endLine; ln++ {
		line := sliceAt(ln)
		if numbered {
			line = fmt.Sprintf("%d: %s", ln, line)
		}
		if b.Len()+len(line) > maxBytes {
			if b.Len() == 0 {
				b.WriteString(safefs.TruncateUTF8(line, maxBytes))
				return b.String(), ln, true
			}
			return b.String(), lastIncluded, true
		}
		b.WriteString(line)
		lastIncluded = ln
	}
	return b.String(), endLine, false
}

type lineWindow struct {
	start int
	end   int
}

func buildMergedLineWindows(matchLines []int, radius, minLine, maxLine int) []lineWindow {
	if len(matchLines) == 0 {
		return []lineWindow{{start: minLine, end: maxLine}}
	}
	windows := make([]lineWindow, 0, len(matchLines))
	for _, ln := range matchLines {
		s := max(minLine, ln-radius)
		e := min(maxLine, ln+radius)
		if len(windows) > 0 && s <= windows[len(windows)-1].end+1 {
			if e > windows[len(windows)-1].end {
				windows[len(windows)-1].end = e
			}
		} else {
			windows = append(windows, lineWindow{start: s, end: e})
		}
	}
	return windows
}

func formatWindowedExcerpt(raw string, lineOffsets []int, windows []lineWindow, lineNumbers bool) string {
	var b strings.Builder
	for i, w := range windows {
		if i > 0 {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			b.WriteString("...\n")
		}
		if lineNumbers {
			b.WriteString(formatNumberedLines(raw, lineOffsets, w.start, w.end))
		} else {
			b.WriteString(sliceLines(raw, lineOffsets, w.start, w.end))
		}
	}
	return b.String()
}

func findLiteralMatchingLines(raw string, lineOffsets []int, startLine, endLine int, lowerQuery string, matchedTerms []string) []int {
	if len(lineOffsets) == 0 || startLine < 1 || endLine < startLine {
		return nil
	}
	if endLine > len(lineOffsets) {
		endLine = len(lineOffsets)
	}
	termSet := make(map[string]struct{}, len(matchedTerms))
	for _, t := range matchedTerms {
		termSet[t] = struct{}{}
	}
	lines := make([]int, 0, min(endLine-startLine+1, 16))
	for ln := startLine; ln <= endLine; ln++ {
		line := sliceLines(raw, lineOffsets, ln, ln)
		if lowerQuery != "" && containsFoldLower(line, lowerQuery) {
			lines = append(lines, ln)
			continue
		}
		if len(termSet) == 0 {
			continue
		}
		found := false
		forEachToken(line, func(tok string) {
			if found {
				return
			}
			if _, ok := termSet[tok]; ok {
				found = true
			}
		})
		if found {
			lines = append(lines, ln)
		}
	}
	return lines
}

func findRegexMatchingLines(raw string, lineOffsets []int, startLine, endLine int, re *regexp.Regexp) ([]int, []string, int) {
	if len(lineOffsets) == 0 || startLine < 1 || endLine < startLine || re == nil {
		return nil, nil, 0
	}
	if endLine > len(lineOffsets) {
		endLine = len(lineOffsets)
	}
	var lines []int
	seen := make(map[string]struct{})
	var terms []string
	totalMatches := 0
	for ln := startLine; ln <= endLine; ln++ {
		line := strings.TrimRight(sliceLines(raw, lineOffsets, ln, ln), "\r\n")
		matches := re.FindAllString(line, -1)
		if len(matches) == 0 {
			continue
		}
		lines = append(lines, ln)
		totalMatches += len(matches)
		for _, m := range matches {
			if m == "" || len(terms) >= 16 {
				continue
			}
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			terms = append(terms, m)
		}
	}
	sort.Strings(terms)
	return lines, terms, totalMatches
}

func generateEntryID(shaHex string) (EntryID, error) {
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	prefix := shaHex
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return EntryID("ctx-" + prefix + "-" + hex.EncodeToString(rnd[:])), nil
}

func (s *Store) sweepExpiredLocked() {
	if s.opts.TTL <= 0 {
		return
	}
	ids, err := s.listIDsLocked()
	if err != nil || len(ids) == 0 {
		return
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	cutoff := now.Add(-s.opts.TTL)
	for _, id := range ids {
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			continue
		}
		if !idx.Entry.CreatedAt.After(cutoff) {
			_ = s.root.Remove(string(id) + idxSuffix)
			_ = s.root.Remove(string(id) + rawSuffix)
		}
	}
}

func (s *Store) evictLocked(keepID EntryID) {
	ids, err := s.listIDsLocked()
	if err != nil || len(ids) == 0 {
		return
	}
	type entryMeta struct {
		id             EntryID
		ownerPrincipal string
		createdAt      time.Time
		contentBytes   int64
	}
	items := make([]entryMeta, 0, len(ids))
	for _, id := range ids {
		idx, err := s.loadIndexLocked(id)
		if err != nil {
			continue
		}
		items = append(items, entryMeta{
			id:             id,
			ownerPrincipal: idx.Entry.OwnerPrincipal,
			createdAt:      idx.Entry.CreatedAt,
			contentBytes:   int64(idx.Entry.ContentBytes),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].createdAt.Equal(items[j].createdAt) {
			return items[i].createdAt.Before(items[j].createdAt)
		}
		return items[i].id < items[j].id
	})

	removeEntry := func(id EntryID) {
		_ = s.root.Remove(string(id) + idxSuffix)
		_ = s.root.Remove(string(id) + rawSuffix)
	}

	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	byPrincipal := make(map[string][]entryMeta)
	bytesByPrincipal := make(map[string]int64)
	for _, it := range items {
		if s.opts.TTL > 0 && it.id != keepID && !it.createdAt.After(now.Add(-s.opts.TTL)) {
			removeEntry(it.id)
			continue
		}
		byPrincipal[it.ownerPrincipal] = append(byPrincipal[it.ownerPrincipal], it)
		bytesByPrincipal[it.ownerPrincipal] += it.contentBytes
	}

	for principal, remaining := range byPrincipal {
		totalBytes := bytesByPrincipal[principal]
		for (s.opts.MaxEntries > 0 && len(remaining) > s.opts.MaxEntries) ||
			(s.opts.MaxTotalBytes > 0 && totalBytes > s.opts.MaxTotalBytes) {
			evictedIdx := -1
			for i, it := range remaining {
				if it.id != keepID {
					evictedIdx = i
					break
				}
			}
			if evictedIdx < 0 {
				break
			}
			removeEntry(remaining[evictedIdx].id)
			totalBytes -= remaining[evictedIdx].contentBytes
			remaining = append(remaining[:evictedIdx], remaining[evictedIdx+1:]...)
		}
	}
}
