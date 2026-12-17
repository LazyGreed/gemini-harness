package contextmode

import (
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	bm25K1          = 1.2
	bm25B           = 0.75
	exactPhraseGain = 2.0
)

type lineSpan struct {
	start int // byte offset inclusive
	end   int // byte offset exclusive (includes trailing '\n' if present)
}

// computeLineSpans returns 0-based byte spans for every line in content.
// Empty content returns nil (0 lines).
func computeLineSpans(content string) []lineSpan {
	if len(content) == 0 {
		return nil
	}
	spans := make([]lineSpan, 0, strings.Count(content, "\n")+1)
	start := 0
	for start < len(content) {
		idx := strings.IndexByte(content[start:], '\n')
		if idx < 0 {
			spans = append(spans, lineSpan{start: start, end: len(content)})
			break
		}
		end := start + idx + 1
		spans = append(spans, lineSpan{start: start, end: end})
		start = end
	}
	return spans
}

func lineOffsetsFromSpans(spans []lineSpan) []int {
	offsets := make([]int, len(spans))
	for i, sp := range spans {
		offsets[i] = sp.start
	}
	return offsets
}

// isSectionHeading detects markdown headings or structured section dividers
// to prefer clean chunk boundaries when approaching limits.
func isSectionHeading(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, "#") {
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		if hashes <= 6 && hashes < len(trimmed) && trimmed[hashes] == ' ' {
			return strings.TrimSpace(trimmed[hashes+1:]), true
		}
	}
	if strings.HasPrefix(trimmed, "=== ") || strings.HasPrefix(trimmed, "--- ") {
		return strings.Trim(trimmed, "=- "), true
	}
	return "", false
}

// buildChunks splits content deterministically into bounded chunks with optional overlap,
// builds per-chunk term frequencies, and returns the inverted token index.
func buildChunks(content string, spans []lineSpan, opts IndexOptions) ([]Chunk, map[string][]int) {
	if len(spans) == 0 {
		return []Chunk{}, map[string][]int{}
	}

	estChunks := 1
	if opts.MaxChunkLines > 0 {
		estChunks = len(spans)/opts.MaxChunkLines + 1
	}
	chunks := make([]Chunk, 0, estChunks)
	inverted := make(map[string][]int, estChunks*16)
	currentHeading := ""

	startIdx := 0
	for startIdx < len(spans) {
		endIdx := startIdx
		chunkBytes := 0
		chunkHeading := currentHeading

		for endIdx < len(spans) {
			line := content[spans[endIdx].start:spans[endIdx].end]
			lineLen := len(line)

			if h, ok := isSectionHeading(line); ok {
				// Start a new chunk at a heading if we already accumulated content.
				if endIdx > startIdx && (endIdx-startIdx >= opts.MaxChunkLines/2 || chunkBytes >= opts.MaxChunkBytes/2) {
					break
				}
				currentHeading = h
				if endIdx == startIdx {
					chunkHeading = h
				}
			}

			if endIdx > startIdx {
				if (endIdx-startIdx) >= opts.MaxChunkLines || chunkBytes+lineLen > opts.MaxChunkBytes {
					break
				}
			}

			chunkBytes += lineLen
			endIdx++
		}

		// Always make forward progress even if a single line exceeds MaxChunkBytes.
		if endIdx == startIdx {
			endIdx = startIdx + 1
		}

		byteStart := spans[startIdx].start
		byteEnd := spans[endIdx-1].end
		text := content[byteStart:byteEnd]
		tf, tokenCount := countTokens(text)

		chunkIdx := len(chunks)
		chunks = append(chunks, Chunk{
			Index:      chunkIdx,
			StartLine:  startIdx + 1,
			EndLine:    endIdx,
			ByteOffset: byteStart,
			ByteLength: byteEnd - byteStart,
			Heading:    chunkHeading,
			TokenCount: tokenCount,
			TermFreqs:  tf,
		})

		for tok := range tf {
			inverted[tok] = append(inverted[tok], chunkIdx)
		}

		if endIdx >= len(spans) {
			break
		}

		nextStart := endIdx - opts.OverlapLines
		if nextStart <= startIdx {
			nextStart = endIdx
		}
		startIdx = nextStart
	}

	// chunkIdx increases monotonically and each token is appended at most once per chunk,
	// so posting lists in inverted are already sorted in strictly ascending order.
	return chunks, inverted
}

// isASCIITokenByte reports whether b is an ASCII letter, digit, or underscore.
func isASCIITokenByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// forEachToken invokes fn for each lowercase alphanumeric/identifier token in text.
// Uses a zero-allocation ASCII fast path for already-lowercase tokens.
func forEachToken(text string, fn func(tok string)) {
	n := len(text)
	var buf []byte
	i := 0
	for i < n {
		b := text[i]
		if b < utf8.RuneSelf {
			if !isASCIITokenByte(b) {
				i++
				continue
			}
			start := i
			hasUpper := false
			hasNonASCII := false
			for i < n {
				c := text[i]
				if c < utf8.RuneSelf {
					if !isASCIITokenByte(c) {
						break
					}
					if c >= 'A' && c <= 'Z' {
						hasUpper = true
					}
					i++
				} else {
					hasNonASCII = true
					break
				}
			}
			if !hasNonASCII {
				tokLen := i - start
				if tokLen >= 2 || (tokLen == 1 && text[start] >= '0' && text[start] <= '9') {
					if !hasUpper {
						fn(text[start:i])
					} else {
						if cap(buf) < tokLen {
							buf = make([]byte, tokLen)
						} else {
							buf = buf[:tokLen]
						}
						for j := 0; j < tokLen; j++ {
							c := text[start+j]
							if c >= 'A' && c <= 'Z' {
								c += 'a' - 'A'
							}
							buf[j] = c
						}
						fn(string(buf))
					}
				}
				continue
			}
			// Rewind to start of mixed ASCII+UTF-8 token and handle via rune path.
			i = start
		}

		// Unicode fallback path for non-ASCII runes.
		var sb strings.Builder
		for i < n {
			r, size := utf8.DecodeRuneInString(text[i:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				sb.WriteRune(unicode.ToLower(r))
				i += size
			} else {
				if sb.Len() == 0 {
					i += size
				}
				break
			}
		}
		if sb.Len() > 0 {
			tok := sb.String()
			if len(tok) >= 2 || isDigitOnly(tok) {
				fn(tok)
			}
		}
	}
}

// countTokens builds a term-frequency map and total token count directly without allocating an intermediate token slice.
func countTokens(text string) (map[string]int, int) {
	tf := make(map[string]int, min(len(text)/8+1, 256))
	total := 0
	forEachToken(text, func(tok string) {
		tf[tok]++
		total++
	})
	return tf, total
}

// tokenize splits text into lowercase alphanumeric/identifier tokens deterministically.
func tokenize(text string) []string {
	tokens := make([]string, 0, len(text)/6+1)
	forEachToken(text, func(tok string) {
		tokens = append(tokens, tok)
	})
	return tokens
}

// containsFoldLower reports whether text contains lowerNeedle (which must already be lowercase)
// using a zero-allocation ASCII case-insensitive fast path.
func containsFoldLower(text, lowerNeedle string) bool {
	if lowerNeedle == "" {
		return true
	}
	if len(lowerNeedle) > len(text) {
		return false
	}
	// Check if needle is pure ASCII.
	for i := 0; i < len(lowerNeedle); i++ {
		if lowerNeedle[i] >= utf8.RuneSelf {
			return strings.Contains(strings.ToLower(text), lowerNeedle)
		}
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	maxStart := len(text) - len(lowerNeedle)
	for i := 0; i <= maxStart; i++ {
		c := text[i]
		if c != first && c != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < len(lowerNeedle); j++ {
			tc := text[i+j]
			if tc >= 'A' && tc <= 'Z' {
				tc += 'a' - 'A'
			}
			if tc != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func isDigitOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func uniqueTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// precomputeIDFs computes Okapi BM25 IDF values once per query term across the corpus.
func precomputeIDFs(queryTerms []string, docFreq map[string]int, totalDocs int) []float64 {
	idfs := make([]float64, len(queryTerms))
	if totalDocs <= 0 {
		return idfs
	}
	n := float64(totalDocs)
	for i, term := range queryTerms {
		df := float64(docFreq[term])
		idfs[i] = math.Log(1.0 + (n-df+0.5)/(df+0.5))
	}
	return idfs
}

// bm25ScorePrecomputed computes Okapi BM25 using precomputed IDFs and sorted queryTerms.
func bm25ScorePrecomputed(chunk Chunk, queryTerms []string, idfs []float64, avgDocLen float64, exactMatch bool) (float64, []string) {
	if len(idfs) == 0 && !exactMatch {
		return 0, nil
	}
	if avgDocLen <= 0 {
		avgDocLen = 1
	}

	dl := float64(chunk.TokenCount)
	if dl == 0 {
		dl = 1
	}
	lenNorm := bm25K1 * (1.0 - bm25B + bm25B*(dl/avgDocLen))

	var score float64
	var matched []string
	for i, term := range queryTerms {
		tf := chunk.TermFreqs[term]
		if tf == 0 {
			continue
		}
		if matched == nil {
			matched = make([]string, 0, len(queryTerms))
		}
		matched = append(matched, term)
		tfF := float64(tf)
		score += idfs[i] * ((tfF * (bm25K1 + 1.0)) / (tfF + lenNorm))
	}

	if exactMatch {
		score += exactPhraseGain
	}
	// queryTerms is already sorted by uniqueTokens, so matched is strictly sorted.
	return score, matched
}
