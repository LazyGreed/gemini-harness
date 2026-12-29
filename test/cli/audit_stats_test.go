package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/cli"
)

type auditStatsOpEnvelope struct {
	Op           string  `json:"op"`
	Calls        int64   `json:"calls"`
	Errors       int64   `json:"errors"`
	ErrorRate    float64 `json:"error_rate"`
	P50LatencyMS int64   `json:"p50_latency_ms"`
	P95LatencyMS int64   `json:"p95_latency_ms"`
	MaxLatencyMS int64   `json:"max_latency_ms"`
	RespBytes    int64   `json:"resp_bytes"`
	Tokens       int64   `json:"tokens"`
}

type auditStatsEnvelope struct {
	AuditLog         string                    `json:"audit_log"`
	TotalCalls       int64                     `json:"total_calls"`
	TotalErrors      int64                     `json:"total_errors"`
	TotalRespBytes   int64                     `json:"total_resp_bytes"`
	TotalTokens      int64                     `json:"total_tokens"`
	P50LatencyMS     int64                     `json:"p50_latency_ms"`
	P95LatencyMS     int64                     `json:"p95_latency_ms"`
	MaxLatencyMS     int64                     `json:"max_latency_ms"`
	WindowStart      *time.Time                `json:"window_start"`
	WindowEnd        *time.Time                `json:"window_end"`
	SkippedMalformed int                       `json:"skipped_malformed"`
	Ops              []auditStatsOpEnvelope    `json:"ops"`
	CarrierSummary   audit.CoactivationSummary `json:"carrier_summary"`
}

func TestAuditStatsReadOnlyTextAndJSON(t *testing.T) {
	ws := t.TempDir()

	t.Run("missing default audit log is side-effect free", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"--workspace-root", ws, "audit-stats"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("audit-stats on empty workspace = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "No audit events found.") {
			t.Fatalf("unexpected empty audit-stats output: %q", stdout.String())
		}
		if _, statErr := os.Stat(filepath.Join(ws, ".harness")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("read-only audit-stats created .harness (statErr=%v)", statErr)
		}
	})

	dir := t.TempDir()
	auditPath := filepath.Join(dir, "tool-audit.jsonl")
	rotated := audit.New(auditPath+".1", 1<<20)
	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)

	if err := rotated.WriteEntry(audit.Entry{
		At:         t0,
		Event:      "call",
		Tool:       "file_read",
		OK:         true,
		DurationMS: 10,
		RespBytes:  100,
		SessionID:  "s1",
		Carrier:    "guidance",
	}); err != nil {
		t.Fatal(err)
	}

	active := audit.New(auditPath, 1<<20)
	if err := active.WriteEntry(audit.Entry{
		At:         t1,
		Event:      "call",
		Tool:       "file_read",
		OK:         false,
		DurationMS: 50,
		RespBytes:  200,
		SessionID:  "s1",
		Carrier:    "skill",
	}); err != nil {
		t.Fatal(err)
	}
	if err := active.WriteEntry(audit.Entry{
		At:         t2,
		Event:      "call",
		Tool:       "shell_exec",
		OK:         true,
		DurationMS: 30,
		RespBytes:  400,
		ProjectID:  "p1",
		Carriers:   []string{"pi_extension", "hook"},
	}); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(auditPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	oversized := `{"at":"2026-12-28T01:02:30Z","event":"call","tool":"` + strings.Repeat("x", (1<<20)+16) + `","ok":true}` + "\n"
	if _, err := f.WriteString(
		oversized +
			`{"at":"` + t3.Format(time.RFC3339) + `","event":"legacy","tool":"file_search","ok":true,"duration_ms":20,"resp_bytes":50,"tokens":125}` + "\n" +
			`{"at":"2026-12-28T01:04:00Z","event":"corrupt","ok":true,"frame_len":1,"crc32c":"deadbeef"}` + "\n",
	); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("text output includes ops latency bytes tokens and carriers", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"audit-stats", "--audit-log", auditPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("audit-stats text = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"Audit log: " + auditPath,
			"Calls:     4 (errors: 1, resp_bytes: 750, tokens: 125, malformed skipped: 2)",
			"Latency:   p50=20ms p95=50ms max=50ms",
			"OP", "TOKENS", "file_read", "file_search", "shell_exec",
			"CARRIER", "CARRIER_A", "guidance", "skill", "hook", "pi_extension",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("audit-stats text missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("JSON output matches deterministic summary", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"audit-stats", "--json", "--audit-log", auditPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("audit-stats json = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		var env auditStatsEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal audit-stats JSON: %v\n%s", err, stdout.String())
		}
		if env.AuditLog != auditPath || env.TotalCalls != 4 || env.TotalErrors != 1 || env.TotalRespBytes != 750 || env.TotalTokens != 125 || env.SkippedMalformed != 2 {
			t.Fatalf("unexpected totals: %+v", env)
		}
		if env.P50LatencyMS != 20 || env.P95LatencyMS != 50 || env.MaxLatencyMS != 50 {
			t.Fatalf("unexpected latencies: p50=%d p95=%d max=%d", env.P50LatencyMS, env.P95LatencyMS, env.MaxLatencyMS)
		}
		if env.WindowStart == nil || !env.WindowStart.Equal(t0) || env.WindowEnd == nil || !env.WindowEnd.Equal(t3) {
			t.Fatalf("unexpected window: start=%v end=%v", env.WindowStart, env.WindowEnd)
		}
		if len(env.Ops) != 3 || env.Ops[0].Op != "file_read" || env.Ops[1].Op != "file_search" || env.Ops[2].Op != "shell_exec" {
			t.Fatalf("unexpected sorted ops: %+v", env.Ops)
		}
		if env.Ops[0].Calls != 2 || env.Ops[0].Errors != 1 || env.Ops[0].ErrorRate != 0.5 || env.Ops[0].RespBytes != 300 || env.Ops[0].P50LatencyMS != 10 || env.Ops[0].P95LatencyMS != 50 {
			t.Fatalf("unexpected file_read op stats: %+v", env.Ops[0])
		}
		if env.Ops[1].Tokens != 125 {
			t.Fatalf("unexpected file_search tokens: %+v", env.Ops[1])
		}
		if env.CarrierSummary.TotalEntries != 4 || env.CarrierSummary.CarrierEntries != 3 || env.CarrierSummary.SkippedMalformed != 2 || env.CarrierSummary.Scopes != 2 {
			t.Fatalf("unexpected carrier summary: %+v", env.CarrierSummary)
		}
		if len(env.CarrierSummary.Pairs) != 2 || env.CarrierSummary.Pairs[0].CarrierA != "guidance" || env.CarrierSummary.Pairs[0].CarrierB != "skill" {
			t.Fatalf("unexpected carrier pairs: %+v", env.CarrierSummary.Pairs)
		}
	})

	t.Run("tokens omitted when absent", func(t *testing.T) {
		noTokPath := filepath.Join(t.TempDir(), "no-tok.jsonl")
		noTok := audit.New(noTokPath, 1<<20)
		if err := noTok.WriteEntry(audit.Entry{At: t0, Event: "call", Tool: "file_read", OK: true, DurationMS: 5, RespBytes: 10}); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"audit-stats", "--json", "--audit-log", noTokPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("audit-stats no-tok json = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		if strings.Contains(stdout.String(), "total_tokens") || strings.Contains(stdout.String(), `"tokens"`) {
			t.Fatalf("expected tokens fields omitted when absent, got:\n%s", stdout.String())
		}
	})

	t.Run("rejects positional arg, non-0600 file, and symlink", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"audit-stats", "extra"}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 2 || err == nil {
			t.Fatalf("expected exit 2 for positional arg, got (%d, %v)", code, err)
		}

		badPerm := filepath.Join(t.TempDir(), "bad.jsonl")
		if err := os.WriteFile(badPerm, []byte{}, 0o644); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		code, err = cli.Run(context.Background(), []string{"audit-stats", "--audit-log", badPerm}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 1 || err == nil {
			t.Fatalf("expected exit 1 for non-0600 audit log, got (%d, %v)", code, err)
		}

		linkPath := filepath.Join(t.TempDir(), "link.jsonl")
		if err := os.Symlink(auditPath, linkPath); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		code, err = cli.Run(context.Background(), []string{"audit-stats", "--audit-log", linkPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 1 || err == nil {
			t.Fatalf("expected exit 1 for symlink audit log, got (%d, %v)", code, err)
		}
	})
}

func TestAuditStatsOversizedMultiBufferAndEOF(t *testing.T) {
	t.Run("multi-buffer ErrBufferFull oversized line preserves following valid entry", func(t *testing.T) {
		auditPath := filepath.Join(t.TempDir(), "multi-buf.jsonl")
		oversizedMultiBuf := `{"at":"2026-12-28T03:00:00Z","event":"huge_multi","tool":"` + strings.Repeat("b", (1<<20)+(128<<10)) + `","ok":true}` + "\n"
		validAfter := `{"at":"2026-12-28T03:00:01Z","event":"legacy","tool":"file_read","ok":true,"duration_ms":15,"resp_bytes":80,"tokens":77}` + "\n"
		if err := os.WriteFile(auditPath, []byte(oversizedMultiBuf+validAfter), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"audit-stats", "--json", "--audit-log", auditPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("audit-stats json = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		var env auditStatsEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal audit-stats JSON: %v\n%s", err, stdout.String())
		}
		if env.SkippedMalformed != 1 || env.TotalCalls != 1 || env.TotalRespBytes != 80 || env.TotalTokens != 77 {
			t.Fatalf("unexpected totals: %+v", env)
		}
		if len(env.Ops) != 1 || env.Ops[0].Op != "file_read" || env.Ops[0].Calls != 1 || env.Ops[0].Tokens != 77 {
			t.Fatalf("unexpected ops: %+v", env.Ops)
		}
	})

	t.Run("oversized final line at EOF without trailing newline preserves prior valid entries", func(t *testing.T) {
		auditPath := filepath.Join(t.TempDir(), "oversized-eof.jsonl")
		log := audit.New(auditPath, 16<<20)
		if err := log.WriteEntry(audit.Entry{
			At:         time.Date(2026, 12, 28, 3, 1, 0, 0, time.UTC),
			Event:      "call",
			Tool:       "file_search",
			OK:         true,
			DurationMS: 12,
			RespBytes:  40,
		}); err != nil {
			t.Fatal(err)
		}
		if err := log.WriteEntry(audit.Entry{
			At:         time.Date(2026, 12, 28, 3, 1, 1, 0, time.UTC),
			Event:      "call",
			Tool:       "shell_exec",
			OK:         true,
			DurationMS: 25,
			RespBytes:  60,
		}); err != nil {
			t.Fatal(err)
		}

		f, err := os.OpenFile(auditPath, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		oversizedEOF := `{"at":"2026-12-28T03:01:02Z","event":"huge_eof","tool":"` + strings.Repeat("c", (1<<20)+16) + `","ok":true}`
		if _, err := f.WriteString(oversizedEOF); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code, err := cli.Run(context.Background(), []string{"audit-stats", "--json", "--audit-log", auditPath}, cli.DefaultBuildInfo(), &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("audit-stats json = (%d, %v), stderr=%q", code, err, stderr.String())
		}
		var env auditStatsEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal audit-stats JSON: %v\n%s", err, stdout.String())
		}
		if env.SkippedMalformed != 1 || env.TotalCalls != 2 || env.TotalRespBytes != 100 {
			t.Fatalf("unexpected totals: %+v", env)
		}
		if len(env.Ops) != 2 || env.Ops[0].Op != "file_search" || env.Ops[1].Op != "shell_exec" {
			t.Fatalf("unexpected ops: %+v", env.Ops)
		}
	})
}
