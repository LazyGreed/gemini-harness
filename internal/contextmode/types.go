package contextmode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

var (
	// ErrNotFound indicates the requested context entry does not exist.
	ErrNotFound = errors.New("contextmode: entry not found")
	// ErrInvalidID indicates a malformed or unsafe entry identifier.
	ErrInvalidID = errors.New("contextmode: invalid entry id")
	// ErrInvalidRequest indicates invalid index or query parameters.
	ErrInvalidRequest = errors.New("contextmode: invalid request")
	// ErrInvalidRange indicates an invalid 1-based line range.
	ErrInvalidRange = errors.New("contextmode: invalid line range")
)

const (
	defaultMaxChunkLines = 80
	defaultMaxChunkBytes = 4096
	defaultOverlapLines  = 4
	defaultMaxHits       = 10
	defaultMaxQueryBytes = 16384
	defaultContextLines  = 3
	defaultMaxEntries    = 200
	defaultMaxTotalBytes = int64(64 << 20)
	defaultEntryTTL      = 24 * time.Hour
)

// BoolPtr returns a pointer to v for optional boolean request fields.
func BoolPtr(v bool) *bool {
	return &v
}

type principalCtxKey struct{}

// WithPrincipal attaches a caller principal to ctx for scoping contextmode operations.
// When gateway.Principal(ctx) is also set, gateway.Principal(ctx) takes precedence.
func WithPrincipal(ctx context.Context, principal string) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, strings.TrimSpace(principal))
}

func principalFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if p := strings.TrimSpace(gateway.Principal(ctx)); p != "" {
		return p
	}
	if p, ok := ctx.Value(principalCtxKey{}).(string); ok {
		return strings.TrimSpace(p)
	}
	return ""
}

// EntryID uniquely identifies an indexed tool output in a Store.
type EntryID string

// String returns the raw identifier string.
func (id EntryID) String() string {
	return string(id)
}

// Validate verifies that id is a safe single-component identifier without path separators.
func (id EntryID) Validate() error {
	s := string(id)
	if s == "" || len(s) > 128 {
		return fmt.Errorf("%w: must be 1..128 characters", ErrInvalidID)
	}
	if s == "." || s == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidID, s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return fmt.Errorf("%w: illegal character %q in %q", ErrInvalidID, c, s)
		}
	}
	return nil
}

// Entry describes an indexed tool output stored locally.
type Entry struct {
	ID             EntryID           `json:"id"`
	Source         string            `json:"source"`
	OwnerPrincipal string            `json:"owner_principal,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	ContentBytes int               `json:"content_bytes"`
	LineCount    int               `json:"line_count"`
	ChunkCount   int               `json:"chunk_count"`
	SHA256       string            `json:"sha256"`
	CreatedAt    time.Time         `json:"created_at"`
}

// Chunk represents a deterministic line-and-byte bounded slice of an indexed Entry.
type Chunk struct {
	Index      int            `json:"index"`
	StartLine  int            `json:"start_line"`
	EndLine    int            `json:"end_line"`
	ByteOffset int            `json:"byte_offset"`
	ByteLength int            `json:"byte_length"`
	Heading    string         `json:"heading,omitempty"`
	TokenCount int            `json:"token_count"`
	TermFreqs  map[string]int `json:"term_freqs,omitempty"`
}

// IndexOptions configures deterministic chunking and bounded retention for Store.
type IndexOptions struct {
	MaxChunkLines int
	MaxChunkBytes int
	OverlapLines  int
	MaxEntries    int
	MaxTotalBytes int64
	TTL           time.Duration
}

// DefaultIndexOptions returns pragmatic chunking and bounded retention defaults.
func DefaultIndexOptions() IndexOptions {
	return IndexOptions{
		MaxChunkLines: defaultMaxChunkLines,
		MaxChunkBytes: defaultMaxChunkBytes,
		OverlapLines:  defaultOverlapLines,
		MaxEntries:    defaultMaxEntries,
		MaxTotalBytes: defaultMaxTotalBytes,
		TTL:           defaultEntryTTL,
	}
}

// Normalize fills zero values with defaults and validates invariants.
func (o IndexOptions) Normalize() (IndexOptions, error) {
	out := o
	if out.MaxChunkLines == 0 {
		out.MaxChunkLines = defaultMaxChunkLines
	}
	if out.MaxChunkBytes == 0 {
		out.MaxChunkBytes = defaultMaxChunkBytes
	}
	if out.MaxEntries == 0 {
		out.MaxEntries = defaultMaxEntries
	}
	if out.MaxTotalBytes == 0 {
		out.MaxTotalBytes = defaultMaxTotalBytes
	}
	if out.TTL == 0 {
		out.TTL = defaultEntryTTL
	}
	if out.MaxChunkLines < 0 {
		return IndexOptions{}, fmt.Errorf("%w: max_chunk_lines must be >= 0", ErrInvalidRequest)
	}
	if out.MaxChunkBytes < 0 {
		return IndexOptions{}, fmt.Errorf("%w: max_chunk_bytes must be >= 0", ErrInvalidRequest)
	}
	if out.OverlapLines < 0 {
		return IndexOptions{}, fmt.Errorf("%w: overlap_lines must be >= 0", ErrInvalidRequest)
	}
	if out.MaxEntries < 0 {
		return IndexOptions{}, fmt.Errorf("%w: max_entries must be >= 0", ErrInvalidRequest)
	}
	if out.MaxTotalBytes < 0 {
		return IndexOptions{}, fmt.Errorf("%w: max_total_bytes must be >= 0", ErrInvalidRequest)
	}
	if out.TTL < 0 {
		return IndexOptions{}, fmt.Errorf("%w: ttl must be >= 0", ErrInvalidRequest)
	}
	if out.OverlapLines >= out.MaxChunkLines {
		out.OverlapLines = out.MaxChunkLines - 1
	}
	return out, nil
}

// ReadRangeOptions configures formatting and output budgeting for Store.ReadRangeWithOptions / ReadRangeBounded.
type ReadRangeOptions struct {
	LineNumbers *bool `json:"line_numbers,omitempty"`
	MaxBytes    int   `json:"max_bytes,omitempty"`
}

// ReadRangeResult holds a line-bounded and optionally byte-budgeted range slice.
type ReadRangeResult struct {
	Content       string
	StartLine     int
	EndLine       int
	TotalLines    int
	Truncated     bool
	NextStartLine int
}

// ShowLineNumbers reports whether 1-based line number prefixes ("N: ") are enabled (default true).
func (o ReadRangeOptions) ShowLineNumbers() bool {
	return o.LineNumbers == nil || *o.LineNumbers
}

// QueryRequest specifies a deterministic BM25 + exact-match or regex query across indexed entries.
type QueryRequest struct {
	Query        string    `json:"query"`
	EntryIDs     []EntryID `json:"entry_ids,omitempty"`
	SourcePrefix string    `json:"source_prefix,omitempty"`
	MaxHits      int       `json:"max_hits,omitempty"`
	MaxBytes     int       `json:"max_bytes,omitempty"`
	ContextLines int       `json:"context_lines,omitempty"`
	Regex        bool      `json:"regex,omitempty"`
	LineNumbers  *bool     `json:"line_numbers,omitempty"`
}

// ShowLineNumbers reports whether 1-based line number prefixes ("N: ") are enabled (default true).
func (r QueryRequest) ShowLineNumbers() bool {
	return r.LineNumbers == nil || *r.LineNumbers
}

// QueryHit is a single scored excerpt returned by Query.
type QueryHit struct {
	EntryID      EntryID  `json:"entry_id"`
	Source       string   `json:"source"`
	ChunkIndex   int      `json:"chunk_index"`
	StartLine    int      `json:"start_line"`
	EndLine      int      `json:"end_line"`
	Score        float64  `json:"score"`
	MatchedTerms []string `json:"matched_terms"`
	Excerpt      string   `json:"excerpt"`
	Truncated    bool     `json:"truncated,omitempty"`
}

// QueryResult summarizes all matching excerpts within the requested byte budget.
type QueryResult struct {
	Query         string     `json:"query"`
	Hits          []QueryHit `json:"hits"`
	TotalMatches  int        `json:"total_matches"`
	ReturnedBytes int        `json:"returned_bytes"`
	BudgetCapped  bool       `json:"budget_capped"`
}

type persistedIndex struct {
	Entry         Entry            `json:"entry"`
	LineOffsets   []int            `json:"line_offsets"`
	Chunks        []Chunk          `json:"chunks"`
	InvertedIndex map[string][]int `json:"inverted_index"`
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func normalizeQueryRequest(req QueryRequest) (QueryRequest, error) {
	if !req.Regex {
		req.Query = strings.TrimSpace(req.Query)
	}
	if strings.TrimSpace(req.Query) == "" {
		return QueryRequest{}, fmt.Errorf("%w: query is required", ErrInvalidRequest)
	}
	for _, id := range req.EntryIDs {
		if err := id.Validate(); err != nil {
			return QueryRequest{}, err
		}
	}
	if req.MaxHits < 0 {
		return QueryRequest{}, fmt.Errorf("%w: max_hits must be >= 0", ErrInvalidRequest)
	}
	if req.MaxHits == 0 {
		req.MaxHits = defaultMaxHits
	}
	if req.MaxBytes < 0 {
		return QueryRequest{}, fmt.Errorf("%w: max_bytes must be >= 0", ErrInvalidRequest)
	}
	if req.MaxBytes == 0 {
		req.MaxBytes = defaultMaxQueryBytes
	}
	if req.ContextLines < 0 {
		return QueryRequest{}, fmt.Errorf("%w: context_lines must be >= 0", ErrInvalidRequest)
	}
	return req, nil
}
