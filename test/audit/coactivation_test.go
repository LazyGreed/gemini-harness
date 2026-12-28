package audit_test

import (
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/audit"
)

func TestAuditBackwardsCompatibleJSONLParsing(t *testing.T) {
	legacyUnframed := `{"at":"2026-12-20T00:00:00Z","event":"tool_request","tool":"file_read","ok":true,"resp_bytes":128}`
	entry, ok := audit.VerifyLine([]byte(legacyUnframed))
	if !ok {
		t.Fatal("VerifyLine rejected legacy unframed entry without carrier fields")
	}
	if entry.Carrier != "" || len(entry.Carriers) != 0 || entry.SessionID != "" || entry.ProjectID != "" {
		t.Fatalf("expected empty provenance fields on legacy entry, got %+v", entry)
	}

	payload := `{"at":"2026-12-20T00:00:01Z","event":"tool_request","tool":"shell_exec","ok":true,"duration_ms":12}`
	sum := crc32.Checksum([]byte(payload), crc32.MakeTable(crc32.Castagnoli))
	legacyFramed := strings.TrimSuffix(payload, "}") + fmt.Sprintf(`,"frame_len":%d,"crc32c":"%08x"}`, len(payload), sum)
	if got, ok := audit.VerifyLine([]byte(legacyFramed)); !ok || got.Tool != "shell_exec" {
		t.Fatalf("VerifyLine rejected legacy framed entry: ok=%v got=%+v", ok, got)
	}

	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.New(path, 1<<20)
	if err := log.Write("tool_request", "file_read", true, time.Now(), 10); err != nil {
		t.Fatalf("Write: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, omitted := range []string{`"carrier"`, `"carriers"`, `"session_id"`, `"project_id"`} {
		if strings.Contains(string(raw), omitted) {
			t.Fatalf("Write unexpectedly emitted %s in %s", omitted, string(raw))
		}
	}

	if err := log.WriteEntry(audit.Entry{
		Event:     "carrier_activation",
		Tool:      "workspace_bootstrap",
		OK:        true,
		SessionID: "  sess-1  ",
		ProjectID: "  proj-1  ",
		Carrier:   "  Guidance ",
		Carriers:  []string{"Skill", "guidance", "  ", "pi_extension"},
	}); err != nil {
		t.Fatalf("WriteEntry: %v", err)
	}
	recent, err := log.Recent(1)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recent) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(recent))
	}
	got := recent[0]
	if got.SessionID != "sess-1" || got.ProjectID != "proj-1" || got.Carrier != "guidance" {
		t.Fatalf("unexpected normalized entry metadata: %+v", got)
	}
	wantCarriers := []string{"guidance", "pi_extension", "skill"}
	if !reflect.DeepEqual(got.Carriers, wantCarriers) {
		t.Fatalf("Carriers = %v, want %v", got.Carriers, wantCarriers)
	}
}

func TestAuditSummarizeCoactivationDeterministic(t *testing.T) {
	entries := []audit.Entry{
		// Legacy entry with no carriers.
		{Event: "tool_request", Tool: "file_read", OK: true},
		// Session s1 in proj-a: guidance + skill (repeated skill must still count once per scope).
		{Event: "activate", OK: true, SessionID: "s1", ProjectID: "proj-a", Carrier: "Guidance"},
		{Event: "activate", OK: true, SessionID: "s1", ProjectID: "proj-a", Carrier: "skill"},
		{Event: "activate", OK: true, SessionID: "s1", ProjectID: "proj-a", Carriers: []string{"SKILL", "guidance"}},
		// Same session id s1 in proj-b must not collide with proj-a:s1.
		{Event: "activate", OK: true, SessionID: "s1", ProjectID: "proj-b", Carrier: "pi_extension"},
		// Project-only scope: skill + pi_extension.
		{Event: "activate", OK: true, ProjectID: "proj-c", Carrier: "skill"},
		{Event: "activate", OK: true, ProjectID: "proj-c", Carrier: "pi_extension"},
		// Standalone multi-carrier entry forms its own scope.
		{Event: "activate", OK: true, Carriers: []string{"hook", "Guidance", "hook"}},
		// Two separate unscoped single-carrier entries must NOT falsely co-activate.
		{Event: "activate", OK: true, Carrier: "hook"},
		{Event: "activate", OK: true, Carrier: "pi_extension"},
	}

	got := audit.SummarizeCoactivation(entries)
	reversed := slices.Clone(entries)
	slices.Reverse(reversed)
	gotRev := audit.SummarizeCoactivation(reversed)
	if !reflect.DeepEqual(got, gotRev) {
		t.Fatalf("SummarizeCoactivation not order-independent:\nforward: %+v\nreverse: %+v", got, gotRev)
	}

	if got.TotalEntries != len(entries) || got.CarrierEntries != 9 || got.Scopes != 6 {
		t.Fatalf("unexpected header counts: %+v", got)
	}
	// Expected sort order: count desc, carrier asc.
	wantCarriers := []audit.CarrierCount{
		{Carrier: "pi_extension", Count: 3},
		{Carrier: "guidance", Count: 2},
		{Carrier: "hook", Count: 2},
		{Carrier: "skill", Count: 2},
	}
	if !reflect.DeepEqual(got.Carriers, wantCarriers) {
		t.Fatalf("Carriers = %+v, want %+v", got.Carriers, wantCarriers)
	}
	wantPairs := []audit.CarrierPairCount{
		{CarrierA: "guidance", CarrierB: "hook", Count: 1},
		{CarrierA: "guidance", CarrierB: "skill", Count: 1},
		{CarrierA: "pi_extension", CarrierB: "skill", Count: 1},
	}
	if !reflect.DeepEqual(got.Pairs, wantPairs) {
		t.Fatalf("Pairs = %+v, want %+v", got.Pairs, wantPairs)
	}
}

func TestAuditSummarizeCoactivationFileSecurityAndRotation(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent", "tool-audit.jsonl")
	empty, err := audit.SummarizeCoactivationFile(missing)
	if err != nil {
		t.Fatalf("missing audit log returned error: %v", err)
	}
	if empty.TotalEntries != 0 || empty.Carriers == nil || empty.Pairs == nil || len(empty.Carriers) != 0 || len(empty.Pairs) != 0 {
		t.Fatalf("unexpected empty summary: %+v", empty)
	}
	if _, statErr := os.Stat(filepath.Dir(missing)); !os.IsNotExist(statErr) {
		t.Fatalf("read-only summarize created missing dir (statErr=%v)", statErr)
	}

	path := filepath.Join(dir, "tool-audit.jsonl")
	log := audit.New(path, 350)
	if err := log.WriteEntry(audit.Entry{Event: "a", OK: true, SessionID: "s1", Carrier: "guidance"}); err != nil {
		t.Fatal(err)
	}
	if err := log.WriteEntry(audit.Entry{Event: "b", OK: true, SessionID: "s1", Carrier: "skill"}); err != nil {
		t.Fatal(err)
	}
	if err := log.WriteEntry(audit.Entry{Event: "c", OK: true, SessionID: "s2", Carrier: "hook"}); err != nil {
		t.Fatal(err)
	}
	// Append a legacy line, a corrupt line, and an oversized line (>1 MiB) followed by a valid entry.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	oversized := `{"at":"2026-12-20T00:00:00Z","event":"huge","tool":"` + strings.Repeat("x", (1<<20)+32) + `","ok":true}` + "\n"
	if _, err := f.WriteString(
		`{"at":"2026-12-20T00:00:00Z","event":"legacy","ok":true}` + "\n" +
			`{"at":"2026-12-20T00:00:00Z","event":"bad","ok":true,"frame_len":1,"crc32c":"00000000"}` + "\n" +
			oversized,
	); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := log.WriteEntry(audit.Entry{Event: "d", OK: true, SessionID: "s2", Carrier: "skill"}); err != nil {
		t.Fatal(err)
	}

	summary, err := log.SummarizeCoactivation()
	if err != nil {
		t.Fatalf("SummarizeCoactivation: %v", err)
	}
	if summary.SkippedMalformed != 2 {
		t.Fatalf("SkippedMalformed = %d, want 2", summary.SkippedMalformed)
	}
	// Depending on rotation threshold, s1's guidance may have rotated to .1; verify rotated read works
	// by asserting s2's pair (hook, skill) and s1's pair (guidance, skill) are both counted if .1 holds them.
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("expected rotated .1 file for test coverage: %v", err)
	}
	if len(summary.Pairs) == 0 || summary.Pairs[0].CarrierA != "hook" || summary.Pairs[0].CarrierB != "skill" || summary.Pairs[0].Count != 1 {
		t.Fatalf("expected (hook, skill) pair across oversized line, got %+v", summary.Pairs)
	}

	// Reject non-0600 file.
	badPerm := filepath.Join(dir, "public.jsonl")
	if err := os.WriteFile(badPerm, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.SummarizeCoactivationFile(badPerm); err == nil || !strings.Contains(err.Error(), "private regular file") {
		t.Fatalf("expected private regular file error for 0644 file, got %v", err)
	}

	// Reject symlink.
	linkPath := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(path, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.SummarizeCoactivationFile(linkPath); err == nil {
		t.Fatal("expected symlink rejection error")
	}
}

func TestAuditSummarizeCoactivationFileOversizedLinePreservesNextLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tool-audit.jsonl")

	// Case 1: oversized line whose final fragment (<= 64 KiB) ends with '\n' (readErr == nil).
	// Case 2: oversized line crossing multiple 64 KiB buffers past 1 MiB (ErrBufferFull branch).
	// Each is followed immediately in the same file by a valid entry that must survive.
	oversizedExactFrag := `{"at":"2026-12-20T00:00:00Z","event":"huge_frag","tool":"` + strings.Repeat("a", (1<<20)+32) + `","ok":true}` + "\n"
	validAfterFrag := `{"at":"2026-12-20T00:00:01Z","event":"activate","ok":true,"session_id":"s1","carrier":"guidance"}` + "\n"
	oversizedMultiBuf := `{"at":"2026-12-20T00:00:02Z","event":"huge_multi","tool":"` + strings.Repeat("b", (1<<20)+(128<<10)) + `","ok":true}` + "\n"
	validAfterMulti := `{"at":"2026-12-20T00:00:03Z","event":"activate","ok":true,"session_id":"s1","carrier":"skill"}` + "\n"
	oversizedEOF := `{"at":"2026-12-20T00:00:04Z","event":"huge_eof","tool":"` + strings.Repeat("c", (1<<20)+16) + `","ok":true}`

	content := oversizedExactFrag + validAfterFrag + oversizedMultiBuf + validAfterMulti + oversizedEOF
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	summary, err := audit.SummarizeCoactivationFile(path)
	if err != nil {
		t.Fatalf("SummarizeCoactivationFile: %v", err)
	}
	if summary.SkippedMalformed != 3 {
		t.Fatalf("SkippedMalformed = %d, want 3", summary.SkippedMalformed)
	}
	if summary.TotalEntries != 2 || summary.CarrierEntries != 2 || summary.Scopes != 1 {
		t.Fatalf("unexpected counts after oversized lines: %+v", summary)
	}
	wantPairs := []audit.CarrierPairCount{{CarrierA: "guidance", CarrierB: "skill", Count: 1}}
	if !reflect.DeepEqual(summary.Pairs, wantPairs) {
		t.Fatalf("Pairs = %+v, want %+v", summary.Pairs, wantPairs)
	}
}
