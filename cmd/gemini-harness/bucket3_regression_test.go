package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMonitorKindChoicesIncludesHTTP(t *testing.T) {
	var monitorOp operation
	found := false
	for _, op := range harnessCatalog(60) {
		if op.Name == "monitor" {
			monitorOp = op
			found = true
			break
		}
	}
	if !found {
		t.Fatal("monitor operation not found in catalog")
	}
	kindArg := monitorOp.Arguments["kind"]
	if kindArg.enumAction != "" {
		t.Fatalf("monitor.kind enumAction = %q, want empty", kindArg.enumAction)
	}
	want := []string{"http", "tcp", "file", "log", "pid"}
	if !slices.Equal(kindArg.Enum, want) {
		t.Fatalf("monitor.kind enum = %v, want %v", kindArg.Enum, want)
	}
	schema := decodeTestSchema(t, monitorOp.schema())
	props := schema["properties"].(map[string]any)
	kindField := props["kind"].(map[string]any)
	rawEnum, ok := kindField["enum"].([]any)
	if !ok || len(rawEnum) != len(want) {
		t.Fatalf("monitor.kind schema enum = %v, want %v", kindField["enum"], want)
	}
	if rawEnum[0] != "http" {
		t.Fatalf("monitor.kind schema first enum = %v, want http", rawEnum[0])
	}
}

func TestApplyPatchEditedPathsUncappedForHooks(t *testing.T) {
	files := make([]any, 0, 7)
	for i := 1; i <= 7; i++ {
		files = append(files, map[string]any{
			"path":    filepath.Join("pkg", "f"+string(rune('0'+i))+".go"),
			"deleted": false,
		})
	}
	res := map[string]any{"files": files}

	allPaths := editedPaths("apply_patch", nil, res, 0)
	if len(allPaths) != 7 {
		t.Fatalf("editedPaths(limit=0) returned %d paths, want 7: %v", len(allPaths), allPaths)
	}
	diagPaths := editedPathsForDiagnostics("apply_patch", nil, res)
	if len(diagPaths) != 5 {
		t.Fatalf("editedPathsForDiagnostics returned %d paths, want 5: %v", len(diagPaths), diagPaths)
	}
}

func TestUpdatePolicyValidatesCDPURLBeforeMutatingCompute(t *testing.T) {
	cfg := defaultConfig()
	cfg.ExecutionMode = "sandbox"
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := app.updatePolicy("host", true, true, true, "http://example.com:9222", false)
	if err == nil {
		t.Fatal("expected non-loopback cdpURL to fail updatePolicy")
	}
	if got := app.currentConfig().ExecutionMode; got != "sandbox" {
		t.Fatalf("config ExecutionMode mutated to %q after failed updatePolicy", got)
	}
	// Verify compute policy was NOT mutated to host mode (outside path must still be rejected).
	if _, err := app.compute.Call(context.Background(), "file_read", map[string]any{"path": outsideFile}); err == nil {
		t.Fatal("compute policy was mutated to host mode despite invalid cdpURL")
	}
}

func TestDescribeCompactAndCodeRunOutputSchema(t *testing.T) {
	cfg := defaultConfig()
	cfg.StructuredOutput = true
	app := runtimeFixture(t, cfg)
	var listing struct {
		Tools []struct {
			Name         string
			OutputSchema json.RawMessage
		}
	}
	appRPC(t, app, "tools/list", map[string]any{}, &listing)

	var describeOut, codeRunOut map[string]any
	for _, tool := range listing.Tools {
		switch tool.Name {
		case "describe":
			describeOut = decodeTestSchema(t, tool.OutputSchema)
		case "code_run":
			codeRunOut = decodeTestSchema(t, tool.OutputSchema)
		}
	}
	if describeOut == nil || codeRunOut == nil {
		t.Fatal("missing describe or code_run in tools/list")
	}

	// Verify describe outputSchema includes a compact variant allowing {name, description, read_only}.
	anyOf := describeOut["anyOf"].([]any)
	foundCompact := false
	for _, raw := range anyOf {
		variant, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		props, _ := variant["properties"].(map[string]any)
		ops, _ := props["operations"].(map[string]any)
		if ops == nil {
			continue
		}
		item, _ := ops["items"].(map[string]any)
		req, _ := item["required"].([]any)
		if len(req) == 3 && slices.Contains(req, "name") && slices.Contains(req, "description") && slices.Contains(req, "read_only") {
			foundCompact = true
			break
		}
	}
	if !foundCompact {
		t.Fatalf("describe outputSchema missing compact variant: %v", describeOut)
	}

	// Verify code_run outputSchema does not require compacted/omitted fields.
	crVariant := codeRunOut["anyOf"].([]any)[0].(map[string]any)
	crReq := crVariant["required"].([]any)
	for _, optionalKey := range []string{"canceled", "timed_out", "truncated", "used_systemd_scope", "read_only", "spill_path", "stderr"} {
		if slices.Contains(crReq, any(optionalKey)) {
			t.Fatalf("code_run outputSchema must not require compacted key %q (required=%v)", optionalKey, crReq)
		}
	}
	for _, alwaysKey := range []string{"ok", "exit_code", "duration_sec", "cwd", "stdout", "allow_network", "allow_gpu"} {
		if !slices.Contains(crReq, any(alwaysKey)) {
			t.Fatalf("code_run outputSchema missing required key %q (required=%v)", alwaysKey, crReq)
		}
	}
}

func TestResolveProjectRootLongPathNotTruncated(t *testing.T) {
	cfg := defaultConfig()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	ctx := context.Background()

	// Build a relative path > 180 bytes so fieldText's 160-byte cap would have truncated it.
	seg := strings.Repeat("deepsegment", 3) // 33 bytes
	longRel := filepath.Join(seg, seg, seg, seg, seg, "proj")
	if len(longRel) <= 160 {
		t.Fatalf("test path too short: %d", len(longRel))
	}
	absDir := filepath.Join(app.currentConfig().WorkspaceRoot, longRel)
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := app.workflow.Call(ctx, "project_manage", map[string]any{
		"action":     "upsert",
		"project_id": "long-proj",
		"name":       "Long Project",
		"root_path":  longRel,
	}); err != nil {
		t.Fatalf("project_manage upsert: %v", err)
	}
	got, err := app.resolveProjectRoot(ctx, "long-proj")
	if err != nil {
		t.Fatalf("resolveProjectRoot: %v", err)
	}
	if got != longRel {
		t.Fatalf("resolveProjectRoot truncated path: got %q (len %d), want %q (len %d)", got, len(got), longRel, len(longRel))
	}
}

func TestSnapshotEditBackupsSkipsSymlinksAndOversized(t *testing.T) {
	root := t.TempDir()
	regPath := filepath.Join(root, "regular.txt")
	if err := os.WriteFile(regPath, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "link.txt")
	if err := os.Symlink(regPath, linkPath); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(root, "big.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxEditBackupBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	backups := snapshotEditBackups(root, []string{"regular.txt", "link.txt", "big.bin", "new.txt"}, false)
	var rels []string
	for _, b := range backups {
		rels = append(rels, b.rel)
	}
	if !slices.Contains(rels, "regular.txt") || !slices.Contains(rels, "new.txt") {
		t.Fatalf("expected regular.txt and new.txt in backups, got %v", rels)
	}
	if slices.Contains(rels, "link.txt") {
		t.Fatalf("symlink link.txt must be skipped in snapshotEditBackups: %v", rels)
	}
	if slices.Contains(rels, "big.bin") {
		t.Fatalf("oversized big.bin must be skipped in snapshotEditBackups: %v", rels)
	}
}
