package devtools

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
)

const defaultTelemetryMaxFileBytes int64 = 16 << 20

// TelemetryOptions configures read-only aggregation over tool-audit.jsonl.
type TelemetryOptions struct {
	AuditPath    string
	Since        time.Time
	Until        time.Time
	SkipRotated  bool
	MaxFileBytes int64
}

// OpTelemetry reports privacy-safe aggregated metrics for a single operation.
// Contains strictly zero hostnames, machine IDs, usernames, or fingerprinting fields.
type OpTelemetry struct {
	Op           string  `json:"op"`
	Calls        int64   `json:"calls"`
	Errors       int64   `json:"errors"`
	ErrorRate    float64 `json:"error_rate"`
	P50LatencyMS int64   `json:"p50_latency_ms"`
	P95LatencyMS int64   `json:"p95_latency_ms"`
	MaxLatencyMS int64   `json:"max_latency_ms"`
	RespBytes    int64   `json:"resp_bytes"`
}

// RuntimeTelemetrySummary reports privacy-safe runtime metrics aggregated from tool-audit.jsonl.
// Contains strictly zero hostnames, machine IDs, usernames, paths, or fingerprinting fields.
type RuntimeTelemetrySummary struct {
	TotalCalls     int64         `json:"total_calls"`
	TotalErrors    int64         `json:"total_errors"`
	TotalRespBytes int64         `json:"total_resp_bytes"`
	P50LatencyMS   int64         `json:"p50_latency_ms"`
	P95LatencyMS   int64         `json:"p95_latency_ms"`
	WindowStart    *time.Time    `json:"window_start,omitempty"`
	WindowEnd      *time.Time    `json:"window_end,omitempty"`
	MalformedLines int64         `json:"malformed_lines,omitempty"`
	Ops            []OpTelemetry `json:"ops"`
}

// RuntimeTelemetry is a read-only aggregator over tool-audit.jsonl.
type RuntimeTelemetry struct {
	auditPath    string
	maxFileBytes int64
}

// NewRuntimeTelemetry creates a read-only RuntimeTelemetry aggregator for auditPath.
func NewRuntimeTelemetry(auditPath string) *RuntimeTelemetry {
	return &RuntimeTelemetry{
		auditPath:    strings.TrimSpace(auditPath),
		maxFileBytes: defaultTelemetryMaxFileBytes,
	}
}

// Aggregate computes per-op call counts, p50/p95 latencies, cumulative resp_bytes,
// and error counts from tool-audit.jsonl (and its rotated .1 sibling unless skipped).
func (t *RuntimeTelemetry) Aggregate(opts TelemetryOptions) (RuntimeTelemetrySummary, error) {
	if opts.AuditPath == "" && t != nil {
		opts.AuditPath = t.auditPath
	}
	if opts.MaxFileBytes <= 0 && t != nil && t.maxFileBytes > 0 {
		opts.MaxFileBytes = t.maxFileBytes
	}
	return AggregateRuntimeTelemetry(opts)
}

// AggregateRuntimeTelemetry reads tool-audit.jsonl (read-only) and returns aggregated metrics.
func AggregateRuntimeTelemetry(opts TelemetryOptions) (RuntimeTelemetrySummary, error) {
	auditPath := strings.TrimSpace(opts.AuditPath)
	if auditPath == "" {
		return RuntimeTelemetrySummary{}, errors.New("devtools: audit path is required")
	}
	maxBytes := opts.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = defaultTelemetryMaxFileBytes
	}

	paths := []string{auditPath}
	if !opts.SkipRotated {
		paths = append([]string{auditPath + ".1"}, paths...)
	}

	type opAcc struct {
		calls     int64
		errors    int64
		respBytes int64
		maxLat    int64
		latencies []int64
	}
	byOp := make(map[string]*opAcc)
	var allLatencies []int64
	summary := RuntimeTelemetrySummary{
		Ops: []OpTelemetry{},
	}

	for _, path := range paths {
		entries, malformed, err := readAuditFile(path, maxBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return RuntimeTelemetrySummary{}, err
		}
		summary.MalformedLines += malformed
		for _, entry := range entries {
			if !opts.Since.IsZero() && entry.At.Before(opts.Since) {
				continue
			}
			if !opts.Until.IsZero() && entry.At.After(opts.Until) {
				continue
			}
			op := strings.TrimSpace(entry.Tool)
			if op == "" {
				op = strings.TrimSpace(entry.Event)
			}
			if op == "" {
				op = "unknown"
			}
			dur := entry.DurationMS
			if dur < 0 {
				dur = 0
			}
			respBytes := int64(entry.RespBytes)
			if respBytes < 0 {
				respBytes = 0
			}

			acc := byOp[op]
			if acc == nil {
				acc = &opAcc{}
				byOp[op] = acc
			}
			acc.calls++
			if !entry.OK {
				acc.errors++
				summary.TotalErrors++
			}
			acc.respBytes += respBytes
			if dur > acc.maxLat {
				acc.maxLat = dur
			}
			acc.latencies = append(acc.latencies, dur)
			allLatencies = append(allLatencies, dur)

			summary.TotalCalls++
			summary.TotalRespBytes += respBytes
			if !entry.At.IsZero() {
				ts := entry.At.UTC()
				if summary.WindowStart == nil || ts.Before(*summary.WindowStart) {
					cp := ts
					summary.WindowStart = &cp
				}
				if summary.WindowEnd == nil || ts.After(*summary.WindowEnd) {
					cp := ts
					summary.WindowEnd = &cp
				}
			}
		}
	}

	if len(allLatencies) > 0 {
		sort.Slice(allLatencies, func(i, j int) bool { return allLatencies[i] < allLatencies[j] })
		summary.P50LatencyMS = nearestRankPercentile(allLatencies, 0.50)
		summary.P95LatencyMS = nearestRankPercentile(allLatencies, 0.95)
	}

	opNames := make([]string, 0, len(byOp))
	for op := range byOp {
		opNames = append(opNames, op)
	}
	sort.Strings(opNames)

	summary.Ops = make([]OpTelemetry, 0, len(opNames))
	for _, op := range opNames {
		acc := byOp[op]
		sort.Slice(acc.latencies, func(i, j int) bool { return acc.latencies[i] < acc.latencies[j] })
		errRate := 0.0
		if acc.calls > 0 {
			errRate = math.Round((float64(acc.errors)/float64(acc.calls))*10000) / 10000
		}
		summary.Ops = append(summary.Ops, OpTelemetry{
			Op:           op,
			Calls:        acc.calls,
			Errors:       acc.errors,
			ErrorRate:    errRate,
			P50LatencyMS: nearestRankPercentile(acc.latencies, 0.50),
			P95LatencyMS: nearestRankPercentile(acc.latencies, 0.95),
			MaxLatencyMS: acc.maxLat,
			RespBytes:    acc.respBytes,
		})
	}
	return summary, nil
}

func readAuditFile(path string, maxBytes int64) ([]audit.Entry, int64, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("devtools: stat audit log: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, errors.New("devtools: audit log must be a regular file")
	}

	var reader io.Reader = file
	if info.Size() > maxBytes {
		start := info.Size() - maxBytes
		reader = io.NewSectionReader(file, start, maxBytes)
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)

	var entries []audit.Entry
	var malformed int64
	firstLine := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if firstLine && info.Size() > maxBytes {
			firstLine = false
			// When seeking into the tail of an oversized file, skip a potentially split leading line.
			var probe audit.Entry
			if json.Unmarshal([]byte(line), &probe) != nil {
				continue
			}
			entries = append(entries, probe)
			continue
		}
		firstLine = false
		if line == "" {
			continue
		}
		var entry audit.Entry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			malformed++
			continue
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, malformed, fmt.Errorf("devtools: read audit log: %w", err)
	}
	return entries, malformed, nil
}

func nearestRankPercentile(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}
