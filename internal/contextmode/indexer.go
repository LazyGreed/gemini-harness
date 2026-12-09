package contextmode

import (
	"math"
	"sort"
	"strings"
	"unicode"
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
	var spans []lineSpan
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			spans = append(spans, lineSpan{start: start, end: i + 1})
			start = i + 1
		}
	}
	if start < len(content) {
		spans = append(spans, lineSpan{start: start, end: len(content)})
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

	var chunks []Chunk
	inverted := make(map[string][]int)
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
		tokens := tokenize(text)
		tf := make(map[string]int, len(tokens))
		for _, tok := range tokens {
			tf[tok]++
		}

		chunkIdx := len(chunks)
		chunks = append(chunks, Chunk{
			Index:      chunkIdx,
			StartLine:  startIdx + 1,
			EndLine:    endIdx,
			ByteOffset: byteStart,
			ByteLength: byteEnd - byteStart,
			Heading:    chunkHeading,
			TokenCount: len(tokens),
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

	for tok, list := range inverted {
		sort.Ints(list)
		inverted[tok] = list
	}
	return chunks, inverted
}

// tokenize splits text into lowercase alphanumeric/identifier tokens deterministically.
func tokenize(text string) []string {
	var tokens []string
	var buf strings.Builder

	flush := func() {
		if buf.Len() == 0 {
			return
		}
		tok := buf.String()
		buf.Reset()
		if len(tok) >= 2 || isDigitOnly(tok) {
			tokens = append(tokens, tok)
		}
	}

	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			buf.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return tokens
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

// bm25Score computes Okapi BM25 for a chunk given query terms, corpus stats, and optional exact phrase match.
func bm25Score(chunk Chunk, queryTerms []string, docFreq map[string]int, totalDocs int, avgDocLen float64, exactMatch bool) (float64, []string) {
	if totalDocs <= 0 {
		return 0, nil
	}
	if avgDocLen <= 0 {
		avgDocLen = 1
	}

	dl := float64(chunk.TokenCount)
	if dl == 0 {
		dl = 1
	}

	var score float64
	var matched []string
	for _, term := range queryTerms {
		tf := chunk.TermFreqs[term]
		if tf == 0 {
			continue
		}
		matched = append(matched, term)
		df := float64(docFreq[term])
		idf := math.Log(1.0 + (float64(totalDocs)-df+0.5)/(df+0.5))
		tfF := float64(tf)
		num := tfF * (bm25K1 + 1.0)
		den := tfF + bm25K1*(1.0-bm25B+bm25B*(dl/avgDocLen))
		score += idf * (num / den)
	}

	if exactMatch {
		score += exactPhraseGain
	}
	sort.Strings(matched)
	return score, matched
}
