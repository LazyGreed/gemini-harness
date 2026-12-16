package devtools_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
)

func writeAuditJSONL(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write audit file %s: %v", path, err)
	}
}

func marshalAuditEntry(t *testing.T, e audit.Entry) string {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal audit entry: %v", err)
	}
	return string(b)
}

func TestRuntimeTelemetryAggregationAndPrivacy(t *testing.T) {
	dir := t.TempDir()
	auditPath := filepath.Join(dir, "tool-audit.jsonl")
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	// Rotated .1 file has older entries.
	writeAuditJSONL(t, auditPath+".1", []string{
		marshalAuditEntry(t, audit.Entry{At: base, Event: "tool_call", Tool: "file_read", OK: true, DurationMS: 10, RespBytes: 100}),
		marshalAuditEntry(t, audit.Entry{At: base.Add(1 * time.Second), Event: "tool_call", Tool: "file_read", OK: true, DurationMS: 20, RespBytes: 200}),
	})

	// Active file has newer entries, errors, and one malformed line.
	writeAuditJSONL(t, auditPath, []string{
		marshalAuditEntry(t, audit.Entry{At: base.Add(2 * time.Second), Event: "tool_call", Tool: "file_read", OK: true, DurationMS: 30, RespBytes: 300}),
		marshalAuditEntry(t, audit.Entry{At: base.Add(3 * time.Second), Event: "tool_call", Tool: "file_read", OK: false, DurationMS: 100, RespBytes: 50}),
		marshalAuditEntry(t, audit.Entry{At: base.Add(4 * time.Second), Event: "tool_call", Tool: "shell_exec", OK: true, DurationMS: 500, RespBytes: 1200}),
		marshalAuditEntry(t, audit.Entry{At: base.Add(5 * time.Second), Event: "tool_call", Tool: "shell_exec", OK: false, DurationMS: 1500, RespBytes: 400}),
		"not-valid-json{",
		"",
	})

	tel := devtools.NewRuntimeTelemetry(auditPath)
	summary, err := tel.Aggregate(devtools.TelemetryOptions{})
	if err != nil {
		t.Fatalf("Aggregate failed: %v", err)
	}

	if summary.TotalCalls != 6 || summary.TotalErrors != 2 || summary.TotalRespBytes != 2250 {
		t.Fatalf("unexpected totals: %+v", summary)
	}
	if summary.MalformedLines != 1 {
		t.Fatalf("expected 1 malformed line, got %d", summary.MalformedLines)
	}
	if summary.WindowStart == nil || !summary.WindowStart.Equal(base) {
		t.Fatalf("unexpected WindowStart: %v", summary.WindowStart)
	}
	if summary.WindowEnd == nil || !summary.WindowEnd.Equal(base.Add(5*time.Second)) {
		t.Fatalf("unexpected WindowEnd: %v", summary.WindowEnd)
	}

	if len(summary.Ops) != 2 {
		t.Fatalf("expected 2 ops, got %+v", summary.Ops)
	}
	// Sorted by Op name ascending: file_read, shell_exec.
	fr := summary.Ops[0]
	if fr.Op != "file_read" || fr.Calls != 4 || fr.Errors != 1 || fr.RespBytes != 650 {
		t.Fatalf("unexpected file_read metrics: %+v", fr)
	}
	// file_read latencies: [10, 20, 30, 100] -> p50=20, p95=100, max=100
	if fr.P50LatencyMS != 20 || fr.P95LatencyMS != 100 || fr.MaxLatencyMS != 100 {
		t.Fatalf("unexpected file_read latencies: %+v", fr)
	}

	se := summary.Ops[1]
	if se.Op != "shell_exec" || se.Calls != 2 || se.Errors != 1 || se.RespBytes != 1600 {
		t.Fatalf("unexpected shell_exec metrics: %+v", se)
	}
	if se.P50LatencyMS != 500 || se.P95LatencyMS != 1500 {
		t.Fatalf("unexpected shell_exec latencies: %+v", se)
	}

	// Time window + SkipRotated filtering.
	filtered, err := tel.Aggregate(devtools.TelemetryOptions{
		Since:       base.Add(4 * time.Second),
		SkipRotated: true,
	})
	if err != nil {
		t.Fatalf("filtered Aggregate failed: %v", err)
	}
	if filtered.TotalCalls != 2 || len(filtered.Ops) != 1 || filtered.Ops[0].Op != "shell_exec" {
		t.Fatalf("unexpected filtered summary: %+v", filtered)
	}

	// Strictly zero hostnames, machine-ids, usernames, or file paths in JSON output.
	rawJSON, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	text := strings.ToLower(string(rawJSON))
	for _, forbidden := range []string{"hostname", "machine_id", "username", "user", "boot_id", "audit_path", dir} {
		if strings.Contains(text, strings.ToLower(forbidden)) {
			t.Fatalf("telemetry JSON leaked forbidden field/value %q: %s", forbidden, string(rawJSON))
		}
	}
}

func TestRuntimeTelemetryMissingFileAndSymlinkRejection(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "does-not-exist.jsonl")
	summary, err := devtools.AggregateRuntimeTelemetry(devtools.TelemetryOptions{AuditPath: missing})
	if err != nil {
		t.Fatalf("expected missing audit file to return empty summary, got error: %v", err)
	}
	if summary.TotalCalls != 0 || len(summary.Ops) != 0 {
		t.Fatalf("expected empty summary for missing file, got %+v", summary)
	}

	// Symlink must be rejected (O_NOFOLLOW).
	target := filepath.Join(dir, "real.jsonl")
	writeAuditJSONL(t, target, []string{`{"at":"2026-12-16T10:00:00Z","event":"tool_call","tool":"x","ok":true}`})
	link := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := devtools.AggregateRuntimeTelemetry(devtools.TelemetryOptions{AuditPath: link}); err == nil {
		t.Fatal("expected symlink audit path to be rejected")
	}
}
