// Package audit records private, bounded JSONL tool-execution audit events
// with length+CRC32C framing, commit-gated durability, and idempotent torn-tail recovery.
package audit

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxAuditLineBytes   = 1 << 20
	auditScanBufferSize = 64 << 10
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// Entry represents one tool or lifecycle event in the audit log.
type Entry struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	Tool       string    `json:"tool,omitempty"`
	OK         bool      `json:"ok"`
	DurationMS int64     `json:"duration_ms,omitempty"`
	RespBytes  int       `json:"resp_bytes,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	ProjectID  string    `json:"project_id,omitempty"`
	Carrier    string    `json:"carrier,omitempty"`
	Carriers   []string  `json:"carriers,omitempty"`
	FrameLen   int       `json:"frame_len,omitempty"`
	CRC32C     string    `json:"crc32c,omitempty"`
}

// CarrierCount records how many distinct scopes activated a single carrier.
type CarrierCount struct {
	Carrier string `json:"carrier"`
	Count   int    `json:"count"`
}

// CarrierPairCount records how many distinct scopes activated two carriers together.
// CarrierA is always lexicographically less than CarrierB.
type CarrierPairCount struct {
	CarrierA string `json:"carrier_a"`
	CarrierB string `json:"carrier_b"`
	Count    int    `json:"count"`
}

// CoactivationSummary summarizes deterministic carrier provenance and pair co-activation
// counts observed across audit log entries.
type CoactivationSummary struct {
	TotalEntries     int                `json:"total_entries"`
	CarrierEntries   int                `json:"carrier_entries"`
	SkippedMalformed int                `json:"skipped_malformed"`
	Scopes           int                `json:"scopes"`
	Carriers         []CarrierCount     `json:"carriers"`
	Pairs            []CarrierPairCount `json:"pairs"`
}

func frameEntry(entry Entry) ([]byte, error) {
	base := entry
	base.FrameLen = 0
	base.CRC32C = ""
	payload, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	entry.FrameLen = len(payload)
	entry.CRC32C = fmt.Sprintf("%08x", crc32.Checksum(payload, crc32cTable))
	return json.Marshal(entry)
}

// VerifyLine parses and validates a single audit JSONL line.
// Framed lines (with frame_len or crc32c) verify both payload length and CRC32C
// against the original raw JSON bytes with only top-level frame_len/crc32c removed,
// so unknown future fields survive verification without re-marshaling.
// Legacy unframed JSONL lines remain readable for backward compatibility.
func VerifyLine(raw []byte) (Entry, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return Entry{}, false
	}
	var entry Entry
	if err := json.Unmarshal(trimmed, &entry); err != nil {
		return Entry{}, false
	}
	payload, hasFrame, ok := stripFrameFields(trimmed)
	if !ok {
		return Entry{}, false
	}
	if !hasFrame {
		return entry, true
	}
	if entry.FrameLen <= 0 || len(payload) != entry.FrameLen {
		return Entry{}, false
	}
	if fmt.Sprintf("%08x", crc32.Checksum(payload, crc32cTable)) != entry.CRC32C {
		return Entry{}, false
	}
	return entry, true
}

type jsonMember struct {
	key       string
	start     int
	end       int
	prevComma int
}

// stripFrameFields removes top-level "frame_len" and "crc32c" members from a
// validated JSON object while preserving every other byte verbatim.
func stripFrameFields(obj []byte) (payload []byte, hasFrame bool, ok bool) {
	n := len(obj)
	i := 1
	var members []jsonMember
	seenFrameLen := false
	seenCRC32C := false

	for {
		i = skipJSONSpace(obj, i)
		if i >= n {
			return nil, false, false
		}
		if obj[i] == '}' {
			if len(members) > 0 {
				return nil, false, false
			}
			return obj, false, true
		}
		prevComma := -1
		if len(members) > 0 {
			if obj[i] != ',' {
				return nil, false, false
			}
			prevComma = i
			i = skipJSONSpace(obj, i+1)
		}
		if i >= n || obj[i] != '"' {
			return nil, false, false
		}
		keyStart := i
		keyEnd, ok := skipJSONString(obj, i)
		if !ok {
			return nil, false, false
		}
		var key string
		if err := json.Unmarshal(obj[keyStart:keyEnd], &key); err != nil {
			return nil, false, false
		}
		i = skipJSONSpace(obj, keyEnd)
		if i >= n || obj[i] != ':' {
			return nil, false, false
		}
		valStart := skipJSONSpace(obj, i+1)
		valEnd, ok := skipJSONValue(obj, valStart)
		if !ok {
			return nil, false, false
		}
		if key == "frame_len" {
			if seenFrameLen {
				return nil, false, false
			}
			seenFrameLen = true
		} else if key == "crc32c" {
			if seenCRC32C {
				return nil, false, false
			}
			seenCRC32C = true
		}
		members = append(members, jsonMember{
			key:       key,
			start:     keyStart,
			end:       valEnd,
			prevComma: prevComma,
		})
		i = skipJSONSpace(obj, valEnd)
		if i >= n {
			return nil, false, false
		}
		if obj[i] == '}' {
			break
		}
	}

	hasFrame = seenFrameLen || seenCRC32C
	if !hasFrame {
		return obj, false, true
	}

	var buf bytes.Buffer
	buf.Grow(len(obj))
	buf.WriteByte('{')
	keptCount := 0
	for _, m := range members {
		if m.key == "frame_len" || m.key == "crc32c" {
			continue
		}
		if keptCount > 0 {
			if m.prevComma >= 0 {
				buf.Write(obj[m.prevComma:m.start])
			} else {
				buf.WriteByte(',')
			}
		}
		buf.Write(obj[m.start:m.end])
		keptCount++
	}
	buf.WriteByte('}')
	return buf.Bytes(), true, true
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func skipJSONString(data []byte, i int) (int, bool) {
	if i >= len(data) || data[i] != '"' {
		return 0, false
	}
	i++
	for i < len(data) {
		switch data[i] {
		case '\\':
			i += 2
		case '"':
			return i + 1, true
		default:
			i++
		}
	}
	return 0, false
}

func skipJSONValue(data []byte, i int) (int, bool) {
	if i >= len(data) {
		return 0, false
	}
	switch data[i] {
	case '"':
		return skipJSONString(data, i)
	case '{', '[':
		depth := 0
		for i < len(data) {
			switch data[i] {
			case '"':
				next, ok := skipJSONString(data, i)
				if !ok {
					return 0, false
				}
				i = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return 0, false
	default:
		for i < len(data) {
			switch data[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return i, true
			default:
				i++
			}
		}
		return i, true
	}
}

// Log writes and rotates a 0600 JSONL audit log safely.
type Log struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
}

// New creates an audit log at path rotating when size exceeds maxBytes.
func New(path string, maxBytes int64) *Log {
	return &Log{path: path, maxBytes: maxBytes}
}

// NewForConfig creates an audit log inside cfg.AppStateDir().
func NewForConfig(cfg config.Config) *Log {
	return New(filepath.Join(cfg.AppStateDir(), "tool-audit.jsonl"), int64(cfg.AuditMaxBytes))
}

// Path returns the active audit log file path.
func (a *Log) Path() string {
	return a.path
}

// Write appends one framed audit entry, rotating to .1 if maxBytes would be exceeded.
func (a *Log) Write(event, tool string, ok bool, started time.Time, respBytes int) error {
	return a.writeEntry(Entry{
		At:         time.Now().UTC(),
		Event:      event,
		Tool:       tool,
		OK:         ok,
		DurationMS: time.Since(started).Milliseconds(),
		RespBytes:  respBytes,
	}, false)
}

// WriteDurable appends one framed audit entry and fsyncs the file (and directory on rotation)
// for commit-gated lifecycle transitions.
func (a *Log) WriteDurable(event, tool string, ok bool, started time.Time, respBytes int) error {
	return a.writeEntry(Entry{
		At:         time.Now().UTC(),
		Event:      event,
		Tool:       tool,
		OK:         ok,
		DurationMS: time.Since(started).Milliseconds(),
		RespBytes:  respBytes,
	}, true)
}

// WriteEntry appends one framed audit entry (including optional SessionID, ProjectID,
// Carrier, and Carriers provenance fields), rotating to .1 if maxBytes would be exceeded.
func (a *Log) WriteEntry(entry Entry) error {
	if entry.At.IsZero() {
		entry.At = time.Now().UTC()
	} else {
		entry.At = entry.At.UTC()
	}
	entry.SessionID = strings.TrimSpace(entry.SessionID)
	entry.ProjectID = strings.TrimSpace(entry.ProjectID)
	entry.Carrier = normalizeCarrier(entry.Carrier)
	if len(entry.Carriers) > 0 {
		entry.Carriers = normalizeCarrierList(entry.Carriers)
	}
	return a.writeEntry(entry, false)
}

func (a *Log) writeEntry(entry Entry, durable bool) error {
	line, err := frameEntry(entry)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rotated := false
	created := false
	if info, err := os.Lstat(a.path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return errors.New("tool audit file must be a private regular file")
		}
		if info.Size() > 0 && info.Size()+int64(len(line)+1) > a.maxBytes {
			if err := os.Rename(a.path, a.path+".1"); err != nil {
				return err
			}
			rotated = true
		}
	} else if errors.Is(err, os.ErrNotExist) {
		created = true
	} else {
		return err
	}
	file, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(line, '\n'))
	var syncErr error
	if durable && writeErr == nil {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if durable && (rotated || created) {
		return safefs.SyncDir(filepath.Dir(a.path))
	}
	return nil
}

// Recover streams the active audit log with a bounded line reader and truncates
// any torn, oversized, or checksum-corrupted tail frames back to the last intact
// newline-terminated record. It is idempotent.
func (a *Log) Recover() (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	file, err := os.OpenFile(a.path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return 0, errors.New("tool audit file must be a private regular file")
	}
	totalSize := info.Size()
	reader := bufio.NewReaderSize(file, auditScanBufferSize)
	var validEnd int64
	for {
		line, hasNewline, tooLong, readErr := readBoundedAuditLine(reader, maxAuditLineBytes)
		if tooLong {
			break
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return 0, fmt.Errorf("audit: read log for recovery: %w", readErr)
		}
		if !hasNewline {
			break
		}
		if len(bytes.TrimSpace(line)) == 0 {
			validEnd += int64(len(line))
			continue
		}
		if _, ok := VerifyLine(line); !ok {
			break
		}
		validEnd += int64(len(line))
	}
	truncated := totalSize - validEnd
	if truncated <= 0 {
		return 0, nil
	}
	if err := file.Truncate(validEnd); err != nil {
		return 0, fmt.Errorf("audit: truncate log: %w", err)
	}
	if err := file.Sync(); err != nil {
		return 0, fmt.Errorf("audit: sync truncated log: %w", err)
	}
	return truncated, nil
}

func readBoundedAuditLine(r *bufio.Reader, maxBytes int) (line []byte, hasNewline bool, tooLong bool, err error) {
	for {
		frag, readErr := r.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			if len(line)+len(frag) > maxBytes {
				return nil, false, true, nil
			}
			line = append(line, frag...)
			continue
		}
		if len(line)+len(frag) > maxBytes {
			if readErr == nil {
				return nil, true, true, nil
			}
			return nil, false, true, readErr
		}
		if len(frag) > 0 {
			line = append(line, frag...)
		}
		if readErr == nil {
			return line, true, false, nil
		}
		if errors.Is(readErr, io.EOF) {
			return line, false, false, io.EOF
		}
		return nil, false, false, readErr
	}
}

// Recent returns up to limit recent verified audit entries in reverse chronological order.
func (a *Log) Recent(limit int) ([]Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entries := make([]Entry, 0, limit)
	for _, path := range []string{a.path, a.path + ".1"} {
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return entries, err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			file.Close()
			return entries, errors.New("tool audit file must be a private regular file")
		}
		start := max(0, info.Size()-(64<<10))
		data, err := io.ReadAll(io.NewSectionReader(file, start, info.Size()-start))
		file.Close()
		if err != nil {
			return entries, err
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		for i := len(lines) - 1; i >= 0 && len(entries) < limit; i-- {
			if entry, ok := VerifyLine([]byte(lines[i])); ok {
				entries = append(entries, entry)
			}
		}
		if len(entries) == limit {
			break
		}
	}
	return entries, nil
}

func normalizeCarrier(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func normalizeCarrierList(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, c := range raw {
		if norm := normalizeCarrier(c); norm != "" {
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func entryCarriers(e Entry) []string {
	combined := make([]string, 0, len(e.Carriers)+1)
	if e.Carrier != "" {
		combined = append(combined, e.Carrier)
	}
	combined = append(combined, e.Carriers...)
	return normalizeCarrierList(combined)
}

func coactivationScopeKey(e Entry, index int) string {
	sessionID := strings.TrimSpace(e.SessionID)
	projectID := strings.TrimSpace(e.ProjectID)
	switch {
	case sessionID != "" && projectID != "":
		return "project:" + projectID + ":session:" + sessionID
	case sessionID != "":
		return "session:" + sessionID
	case projectID != "":
		return "project:" + projectID
	default:
		return fmt.Sprintf("entry:%d", index)
	}
}

// SummarizeCoactivation deterministically aggregates single-carrier and pairwise
// carrier co-activation counts per session/project scope (or per entry when unscoped).
// Distinct carrier pairs are counted once per scope with CarrierA < CarrierB.
func SummarizeCoactivation(entries []Entry) CoactivationSummary {
	summary := CoactivationSummary{
		TotalEntries: len(entries),
		Carriers:     []CarrierCount{},
		Pairs:        []CarrierPairCount{},
	}
	scopeSets := make(map[string]map[string]struct{})
	for i, e := range entries {
		cs := entryCarriers(e)
		if len(cs) == 0 {
			continue
		}
		summary.CarrierEntries++
		key := coactivationScopeKey(e, i)
		set, ok := scopeSets[key]
		if !ok {
			set = make(map[string]struct{}, len(cs))
			scopeSets[key] = set
		}
		for _, c := range cs {
			set[c] = struct{}{}
		}
	}
	summary.Scopes = len(scopeSets)

	type carrierPair struct {
		a string
		b string
	}
	carrierCounts := make(map[string]int)
	pairCounts := make(map[carrierPair]int)
	for _, set := range scopeSets {
		active := make([]string, 0, len(set))
		for c := range set {
			active = append(active, c)
			carrierCounts[c]++
		}
		slices.Sort(active)
		for i := 0; i < len(active); i++ {
			for j := i + 1; j < len(active); j++ {
				pairCounts[carrierPair{a: active[i], b: active[j]}]++
			}
		}
	}

	for c, count := range carrierCounts {
		summary.Carriers = append(summary.Carriers, CarrierCount{Carrier: c, Count: count})
	}
	slices.SortFunc(summary.Carriers, func(a, b CarrierCount) int {
		if d := cmp.Compare(b.Count, a.Count); d != 0 {
			return d
		}
		return cmp.Compare(a.Carrier, b.Carrier)
	})

	for p, count := range pairCounts {
		summary.Pairs = append(summary.Pairs, CarrierPairCount{
			CarrierA: p.a,
			CarrierB: p.b,
			Count:    count,
		})
	}
	slices.SortFunc(summary.Pairs, func(a, b CarrierPairCount) int {
		if d := cmp.Compare(b.Count, a.Count); d != 0 {
			return d
		}
		if d := cmp.Compare(a.CarrierA, b.CarrierA); d != 0 {
			return d
		}
		return cmp.Compare(a.CarrierB, b.CarrierB)
	})
	return summary
}

// SummarizeCoactivation reads the active audit log and its rotated .1 sibling
// read-only and aggregates deterministic carrier co-activation counts.
func (a *Log) SummarizeCoactivation() (CoactivationSummary, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return SummarizeCoactivationFile(a.path)
}

// SummarizeCoactivationFile reads path and its rotated .1 sibling read-only
// (rejecting symlinks and non-0600 files) and returns deterministic carrier
// co-activation counts. Missing files return an empty summary with a nil error.
func SummarizeCoactivationFile(path string) (CoactivationSummary, error) {
	var entries []Entry
	skipped := 0
	for _, p := range []string{path + ".1", path} {
		fileEntries, fileSkipped, err := readVerifiedAuditFile(p)
		if err != nil {
			return CoactivationSummary{}, err
		}
		entries = append(entries, fileEntries...)
		skipped += fileSkipped
	}
	summary := SummarizeCoactivation(entries)
	summary.SkippedMalformed = skipped
	return summary, nil
}

// ScanVerifiedFile reads path read-only (returning 0, nil when missing,
// rejecting symlinks and non-0600 files), invokes fn for each verified entry
// and its raw line bytes (valid for the callback duration), and returns the
// count of skipped malformed or oversized lines.
func ScanVerifiedFile(path string, fn func(Entry, []byte)) (skipped int, err error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("audit: open %s: %w", path, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("audit: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return 0, errors.New("tool audit file must be a private regular file")
	}

	skipped, err = ScanVerifiedReader(file, fn)
	if err != nil {
		return 0, fmt.Errorf("audit: scan %s: %w", path, err)
	}
	return skipped, nil
}

// ScanVerifiedReader streams JSONL audit records from r with a bounded line
// reader, invokes fn for each verified entry and its raw line bytes (valid for
// the callback duration), and returns the count of skipped malformed or
// oversized lines.
func ScanVerifiedReader(r io.Reader, fn func(Entry, []byte)) (skipped int, err error) {
	if r == nil {
		return 0, errors.New("audit: reader must not be nil")
	}
	reader := bufio.NewReaderSize(r, auditScanBufferSize)
	for {
		line, hasNewline, tooLong, readErr := readBoundedAuditLine(reader, maxAuditLineBytes)
		if tooLong {
			skipped++
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return 0, fmt.Errorf("audit: read: %w", readErr)
			}
			if !hasNewline {
				if drainErr := discardUntilNewline(reader); errors.Is(drainErr, io.EOF) {
					break
				} else if drainErr != nil {
					return 0, fmt.Errorf("audit: drain oversized line: %w", drainErr)
				}
			}
			continue
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return 0, fmt.Errorf("audit: read: %w", readErr)
		}
		if len(bytes.TrimSpace(line)) > 0 {
			if entry, ok := VerifyLine(line); ok {
				if fn != nil {
					fn(entry, line)
				}
			} else {
				skipped++
			}
		}
		if !hasNewline || errors.Is(readErr, io.EOF) {
			break
		}
	}
	return skipped, nil
}

func readVerifiedAuditFile(path string) ([]Entry, int, error) {
	var entries []Entry
	skipped, err := ScanVerifiedFile(path, func(entry Entry, _ []byte) {
		entries = append(entries, entry)
	})
	if err != nil {
		return nil, 0, err
	}
	return entries, skipped, nil
}

func discardUntilNewline(r *bufio.Reader) error {
	for {
		_, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return err
	}
}
