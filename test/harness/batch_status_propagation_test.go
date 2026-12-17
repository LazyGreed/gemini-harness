package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestBatchReadRealComputeRefusalsAndMonitorTimeout(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "good.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "sample.bin"), []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}
	// PNG magic header + >5 MiB payload triggers the oversized image refusal path in compute.
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	oversizedPNG := append(pngHeader, bytes.Repeat([]byte{0x00}, (5<<20)+1024)...)
	if err := os.WriteFile(filepath.Join(workspace, "huge.png"), oversizedPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = workspace
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	val, err := app.Dispatch().Call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{"name": "file_read", "args": map[string]any{"path": "good.txt"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "sample.bin"}},
			map[string]any{"name": "file_read", "args": map[string]any{"path": "huge.png"}},
			map[string]any{"name": "monitor", "args": map[string]any{
				"kind":        "file",
				"target":      "never-created.txt",
				"timeout_sec": 1,
				"interval_ms": 100,
			}},
		},
	})
	if err != nil {
		t.Fatalf("batch_read: %v", err)
	}
	resp, ok := val.(dispatch.BatchResponse)
	if !ok {
		t.Fatalf("expected BatchResponse, got %T", val)
	}
	if resp.OK || !resp.PartialOK || resp.SucceededCount != 1 || resp.FailedCount != 3 {
		t.Fatalf("unexpected batch_read status summary: %+v", resp)
	}
	if !resp.Results[0].OK {
		t.Fatalf("expected good.txt file_read OK=true, got %+v", resp.Results[0])
	}
	for _, idx := range []int{1, 2, 3} {
		if resp.Results[idx].OK {
			t.Fatalf("expected result[%d] (%s) OK=false, got OK=true (raw=%s)", idx, resp.Results[idx].Name, string(resp.Results[idx].Result))
		}
	}

	// Direct MCP call to timed-out monitor must preserve isError=false for structured soft failures.
	var mcpResp struct {
		Content           []struct{ Text string } `json:"content"`
		StructuredContent map[string]any          `json:"structuredContent"`
		IsError           bool                    `json:"isError"`
	}
	appRPC(t, app, "tools/call", map[string]any{
		"name": "inspect",
		"arguments": map[string]any{
			"name": "monitor",
			"args": map[string]any{
				"kind":        "file",
				"target":      "never-created.txt",
				"timeout_sec": 1,
				"interval_ms": 100,
			},
		},
	}, &mcpResp)
	if mcpResp.IsError {
		t.Fatalf("expected direct MCP monitor timeout to preserve isError=false, got isError=true")
	}
	var monPayload map[string]any
	if len(mcpResp.Content) == 0 || json.Unmarshal([]byte(mcpResp.Content[0].Text), &monPayload) != nil {
		t.Fatalf("expected JSON monitor payload in MCP content, got %+v", mcpResp.Content)
	}
	if monPayload["ok"] != false || monPayload["timed_out"] != true {
		t.Fatalf("expected ok=false and timed_out=true in monitor payload, got %+v", monPayload)
	}
}
