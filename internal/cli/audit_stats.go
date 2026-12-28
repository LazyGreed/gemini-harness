package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
)

const (
	maxAuditStatsLineBytes   = 1 << 20
	auditStatsScanBufferSize = 64 << 10
)

type auditStatsOp struct {
	Op           string  `json:"op"`
	Calls        int64   `json:"calls"`
	Errors       int64   `json:"errors"`
	ErrorRate    float64 `json:"error_rate"`
	P50LatencyMS int64   `json:"p50_latency_ms"`
	P95LatencyMS int64   `json:"p95_latency_ms"`
	MaxLatencyMS int64   `json:"max_latency_ms"`
	RespBytes    int64   `json:"resp_bytes"`
	Tokens       int64   `json:"tokens,omitempty"`
}

type auditStatsOutput struct {
	AuditLog         string                    `json:"audit_log"`
	TotalCalls       int64                     `json:"total_calls"`
	TotalErrors      int64                     `json:"total_errors"`
	TotalRespBytes   int64                     `json:"total_resp_bytes"`
	TotalTokens      int64                     `json:"total_tokens,omitempty"`
	P50LatencyMS     int64                     `json:"p50_latency_ms"`
	P95LatencyMS     int64                     `json:"p95_latency_ms"`
	MaxLatencyMS     int64                     `json:"max_latency_ms"`
	WindowStart      *time.Time                `json:"window_start,omitempty"`
	WindowEnd        *time.Time                `json:"window_end,omitempty"`
	SkippedMalformed int                       `json:"skipped_malformed"`
	Ops              []auditStatsOp            `json:"ops"`
	CarrierSummary   audit.CoactivationSummary `json:"carrier_summary"`
}

type auditStatsRecord struct {
	entry  audit.Entry
	tokens int64
}

func runAuditStats(workspaceRoot, configPath string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness audit-stats", flag.ContinueOnError)
	flags.SetOutput(stderr)
	asJSON := flags.Bool("json", false, "output JSON")
	auditLogFlag := flags.String("audit-log", "", "optional audit log path overriding <state_dir>/tool-audit.jsonl")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	auditPath, err := resolveQuarantineAuditLogPath(workspaceRoot, configPath, *auditLogFlag)
	if err != nil {
		return 1, err
	}
	summary, err := summarizeAuditStatsFiles(auditPath)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		raw, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			return 1, fmt.Errorf("encode audit-stats JSON: %w", err)
		}
		fmt.Fprintln(stdout, string(raw))
		return 0, nil
	}
	if err := writeAuditStatsText(stdout, summary); err != nil {
		return 1, err
	}
	return 0, nil
}

func summarizeAuditStatsFiles(auditPath string) (auditStatsOutput, error) {
	var records []auditStatsRecord
	skipped := 0
	for _, path := range []string{auditPath + ".1", auditPath} {
		fileRecords, fileSkipped, err := readVerifiedAuditStatsFile(path)
		if err != nil {
			return auditStatsOutput{}, err
		}
		records = append(records, fileRecords...)
		skipped += fileSkipped
	}
	return buildAuditStatsSummary(auditPath, records, skipped), nil
}

func buildAuditStatsSummary(auditPath string, records []auditStatsRecord, skipped int) auditStatsOutput {
	type opAcc struct {
		calls     int64
		errors    int64
		respBytes int64
		tokens    int64
		maxLat    int64
		latencies []int64
	}
	entries := make([]audit.Entry, len(records))
	byOp := make(map[string]*opAcc)
	allLatencies := make([]int64, 0, len(records))

	out := auditStatsOutput{
		AuditLog:         auditPath,
		SkippedMalformed: skipped,
		Ops:              []auditStatsOp{},
	}

	for i, rec := range records {
		entry := rec.entry
		entries[i] = entry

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
			out.TotalErrors++
		}
		acc.respBytes += respBytes
		acc.tokens += rec.tokens
		if dur > acc.maxLat {
			acc.maxLat = dur
		}
		acc.latencies = append(acc.latencies, dur)
		allLatencies = append(allLatencies, dur)

		out.TotalCalls++
		out.TotalRespBytes += respBytes
		out.TotalTokens += rec.tokens
		if dur > out.MaxLatencyMS {
			out.MaxLatencyMS = dur
		}
		if !entry.At.IsZero() {
			ts := entry.At.UTC()
			if out.WindowStart == nil || ts.Before(*out.WindowStart) {
				cp := ts
				out.WindowStart = &cp
			}
			if out.WindowEnd == nil || ts.After(*out.WindowEnd) {
				cp := ts
				out.WindowEnd = &cp
			}
		}
	}

	if len(allLatencies) > 0 {
		slices.Sort(allLatencies)
		out.P50LatencyMS = auditStatsPercentile(allLatencies, 0.50)
		out.P95LatencyMS = auditStatsPercentile(allLatencies, 0.95)
	}

	opNames := make([]string, 0, len(byOp))
	for op := range byOp {
		opNames = append(opNames, op)
	}
	sort.Strings(opNames)

	out.Ops = make([]auditStatsOp, 0, len(opNames))
	for _, op := range opNames {
		acc := byOp[op]
		slices.Sort(acc.latencies)
		errRate := 0.0
		if acc.calls > 0 {
			errRate = math.Round((float64(acc.errors)/float64(acc.calls))*10000) / 10000
		}
		out.Ops = append(out.Ops, auditStatsOp{
			Op:           op,
			Calls:        acc.calls,
			Errors:       acc.errors,
			ErrorRate:    errRate,
			P50LatencyMS: auditStatsPercentile(acc.latencies, 0.50),
			P95LatencyMS: auditStatsPercentile(acc.latencies, 0.95),
			MaxLatencyMS: acc.maxLat,
			RespBytes:    acc.respBytes,
			Tokens:       acc.tokens,
		})
	}

	carrierSummary := audit.SummarizeCoactivation(entries)
	carrierSummary.SkippedMalformed = skipped
	out.CarrierSummary = carrierSummary
	return out
}

func writeAuditStatsText(stdout io.Writer, summary auditStatsOutput) error {
	fmt.Fprintf(stdout, "Audit log: %s\n", summary.AuditLog)
	if summary.TotalTokens > 0 {
		fmt.Fprintf(stdout, "Calls:     %d (errors: %d, resp_bytes: %d, tokens: %d, malformed skipped: %d)\n",
			summary.TotalCalls, summary.TotalErrors, summary.TotalRespBytes, summary.TotalTokens, summary.SkippedMalformed)
	} else {
		fmt.Fprintf(stdout, "Calls:     %d (errors: %d, resp_bytes: %d, malformed skipped: %d)\n",
			summary.TotalCalls, summary.TotalErrors, summary.TotalRespBytes, summary.SkippedMalformed)
	}
	if summary.TotalCalls > 0 {
		fmt.Fprintf(stdout, "Latency:   p50=%dms p95=%dms max=%dms\n",
			summary.P50LatencyMS, summary.P95LatencyMS, summary.MaxLatencyMS)
	}
	if summary.WindowStart != nil && summary.WindowEnd != nil {
		fmt.Fprintf(stdout, "Window:    %s .. %s\n",
			summary.WindowStart.Format(time.RFC3339), summary.WindowEnd.Format(time.RFC3339))
	}
	if summary.TotalCalls == 0 {
		fmt.Fprintln(stdout, "No audit events found.")
		return nil
	}

	fmt.Fprintln(stdout)
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	if summary.TotalTokens > 0 {
		fmt.Fprintln(tw, "OP\tCALLS\tERRORS\tERR_RATE\tP50_MS\tP95_MS\tMAX_MS\tRESP_BYTES\tTOKENS")
	} else {
		fmt.Fprintln(tw, "OP\tCALLS\tERRORS\tERR_RATE\tP50_MS\tP95_MS\tMAX_MS\tRESP_BYTES")
	}
	for _, op := range summary.Ops {
		if summary.TotalTokens > 0 {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%.4f\t%d\t%d\t%d\t%d\t%d\n",
				op.Op, op.Calls, op.Errors, op.ErrorRate, op.P50LatencyMS, op.P95LatencyMS, op.MaxLatencyMS, op.RespBytes, op.Tokens)
		} else {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%.4f\t%d\t%d\t%d\t%d\n",
				op.Op, op.Calls, op.Errors, op.ErrorRate, op.P50LatencyMS, op.P95LatencyMS, op.MaxLatencyMS, op.RespBytes)
		}
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("flush audit-stats ops: %w", err)
	}

	if len(summary.CarrierSummary.Carriers) > 0 {
		fmt.Fprintln(stdout)
		tw = tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CARRIER\tSCOPES")
		for _, c := range summary.CarrierSummary.Carriers {
			fmt.Fprintf(tw, "%s\t%d\n", c.Carrier, c.Count)
		}
		if err := tw.Flush(); err != nil {
			return fmt.Errorf("flush audit-stats carriers: %w", err)
		}
	}
	if len(summary.CarrierSummary.Pairs) > 0 {
		fmt.Fprintln(stdout)
		tw = tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CARRIER_A\tCARRIER_B\tCOACTIVATIONS")
		for _, p := range summary.CarrierSummary.Pairs {
			fmt.Fprintf(tw, "%s\t%s\t%d\n", p.CarrierA, p.CarrierB, p.Count)
		}
		if err := tw.Flush(); err != nil {
			return fmt.Errorf("flush audit-stats pairs: %w", err)
		}
	}
	return nil
}

func readVerifiedAuditStatsFile(path string) ([]auditStatsRecord, int, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("audit-stats: open %s: %w", path, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("audit-stats: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, 0, errors.New("tool audit file must be a private regular file")
	}

	reader := bufio.NewReaderSize(file, auditStatsScanBufferSize)
	var records []auditStatsRecord
	skipped := 0
	for {
		line, hasNewline, tooLong, readErr := readBoundedAuditStatsLine(reader, maxAuditStatsLineBytes)
		if tooLong {
			skipped++
			if !hasNewline && !errors.Is(readErr, io.EOF) {
				if drainErr := discardAuditStatsLine(reader); drainErr != nil && !errors.Is(drainErr, io.EOF) {
					return nil, 0, fmt.Errorf("audit-stats: drain oversized line in %s: %w", path, drainErr)
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			continue
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, 0, fmt.Errorf("audit-stats: read %s: %w", path, readErr)
		}
		if len(bytes.TrimSpace(line)) > 0 {
			if entry, ok := audit.VerifyLine(line); ok {
				var tokens int64
				var extra struct {
					Tokens int64 `json:"tokens"`
				}
				if json.Unmarshal(line, &extra) == nil && extra.Tokens > 0 {
					tokens = extra.Tokens
				}
				records = append(records, auditStatsRecord{entry: entry, tokens: tokens})
			} else {
				skipped++
			}
		}
		if !hasNewline || errors.Is(readErr, io.EOF) {
			break
		}
	}
	return records, skipped, nil
}

func readBoundedAuditStatsLine(r *bufio.Reader, maxBytes int) (line []byte, hasNewline bool, tooLong bool, err error) {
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
			return nil, readErr == nil, true, readErr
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

func discardAuditStatsLine(r *bufio.Reader) error {
	for {
		_, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return err
	}
}

func auditStatsPercentile(sorted []int64, p float64) int64 {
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
