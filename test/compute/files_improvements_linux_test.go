//go:build linux

package compute_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestFileReadImageNativeMCPAndCleanJSON(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// Minimal valid headers for PNG, JPEG, GIF, WebP.
	cases := []struct {
		name string
		data []byte
		mime string
	}{
		{"img.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}, "image/png"},
		{"img.jpg", []byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, "image/jpeg"},
		{"img.gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), "image/gif"},
		{"img.webp", []byte("RIFF\x10\x00\x00\x00WEBPVP8 \x04\x00\x00\x00"), "image/webp"},
	}

	for _, tc := range cases {
		p := filepath.Join(root, tc.name)
		if err := os.WriteFile(p, tc.data, 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := e.Call(context.Background(), "file_read", map[string]any{"path": tc.name})
		if err != nil {
			t.Fatalf("file_read %s failed: %v", tc.name, err)
		}
		responder, ok := res.(interface{ MCPToolResponse() gateway.ToolResponse })
		if !ok {
			t.Fatalf("expected MCPToolResponse implementation for %s, got %T", tc.name, res)
		}
		mcpResp := responder.MCPToolResponse()
		if mcpResp.IsError {
			t.Fatalf("unexpected IsError=true for %s", tc.name)
		}
		blocks, ok := mcpResp.Content.([]map[string]any)
		if !ok || len(blocks) != 2 {
			t.Fatalf("expected 2 MCP content blocks for %s, got %#v", tc.name, mcpResp.Content)
		}
		if blocks[0]["type"] != "text" || blocks[1]["type"] != "image" {
			t.Fatalf("unexpected block types for %s: %#v", tc.name, blocks)
		}
		wantB64 := base64.StdEncoding.EncodeToString(tc.data)
		if blocks[1]["mimeType"] != tc.mime || blocks[1]["data"] != wantB64 {
			t.Fatalf("unexpected image block for %s: mime=%v dataMatch=%v", tc.name, blocks[1]["mimeType"], blocks[1]["data"] == wantB64)
		}
		// Direct JSON serialization (e.g. batch_read) must omit base64 blob.
		encoded, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), wantB64) {
			t.Fatalf("direct JSON marshal leaked base64 data for %s: %s", tc.name, string(encoded))
		}
		var meta map[string]any
		if err := json.Unmarshal(encoded, &meta); err != nil {
			t.Fatal(err)
		}
		if meta["mime_type"] != tc.mime || meta["type"] != "image" || meta["is_binary"] != true {
			t.Fatalf("unexpected direct JSON metadata for %s: %+v", tc.name, meta)
		}
	}

	// Oversized image (> 5 MiB) must not return inline base64 ImageFileResult.
	bigPNG := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0}, (5<<20)+1)...)
	if err := os.WriteFile(filepath.Join(root, "huge.png"), bigPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	bigRes, err := e.Call(context.Background(), "file_read", map[string]any{"path": "huge.png"})
	if err != nil {
		t.Fatalf("file_read huge.png failed: %v", err)
	}
	if _, isMCP := bigRes.(interface{ MCPToolResponse() gateway.ToolResponse }); isMCP {
		t.Fatalf("expected >5MiB image to fall back to metadata map, got %T", bigRes)
	}
	m, ok := bigRes.(map[string]any)
	if !ok || m["is_binary"] != true || m["mime_type"] != "image/png" {
		t.Fatalf("unexpected oversized image fallback: %#v", bigRes)
	}
}

func TestFileReadCRLFAndFileEditCRLFAdaptation(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	crlfPath := filepath.Join(root, "crlf.txt")
	lfPath := filepath.Join(root, "lf.txt")
	writeFixture(t, crlfPath, "line1\r\nline2\r\nline3\r\n")
	writeFixture(t, lfPath, "line1\nline2\nline3\n")

	rCRLF := call(t, e, "file_read", map[string]any{"path": "crlf.txt"})
	if rCRLF["eol"] != "crlf" {
		t.Fatalf("expected eol=crlf for CRLF file, got %+v", rCRLF)
	}
	rLF := call(t, e, "file_read", map[string]any{"path": "lf.txt"})
	if _, hasEOL := rLF["eol"]; hasEOL {
		t.Fatalf("expected eol omitted for LF file, got %+v", rLF)
	}

	// LF-only old_text/new_text against CRLF file adapts to CRLF and preserves line endings.
	ed := call(t, e, "file_edit", map[string]any{
		"path":     "crlf.txt",
		"old_text": "line1\nline2",
		"new_text": "LINE_ONE\nLINE_TWO",
	})
	if ed["replacements"] != 1 {
		t.Fatalf("expected 1 replacement, got %+v", ed)
	}
	got, _ := os.ReadFile(crlfPath)
	if string(got) != "LINE_ONE\r\nLINE_TWO\r\nline3\r\n" {
		t.Fatalf("expected CRLF preserved after edit, got %q", string(got))
	}

	// Non-matching LF-only old_text against CRLF file includes CRLF hint.
	_, err = e.Call(context.Background(), "file_edit", map[string]any{
		"path":     "crlf.txt",
		"old_text": "missing1\nmissing2",
		"new_text": "x",
	})
	if err == nil || !strings.Contains(err.Error(), "CRLF") {
		t.Fatalf("expected CRLF hint on mismatch, got %v", err)
	}
}

func TestFileReadOOBEndLineClampedAndDirectoryDefaults(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	writeFixture(t, filepath.Join(root, "short.txt"), "a\nb\n")
	writeFixture(t, filepath.Join(root, "empty.txt"), "")

	// OOB start_line clamps end_line to 0 and next_start_line to nil.
	oob := call(t, e, "file_read", map[string]any{"path": "short.txt", "start_line": 100})
	if oob["end_line"] != 0 || oob["next_start_line"] != nil || oob["content"] != "" {
		t.Fatalf("unexpected OOB file_read result: %+v", oob)
	}
	empty := call(t, e, "file_read", map[string]any{"path": "empty.txt"})
	if empty["end_line"] != 0 || empty["next_start_line"] != nil {
		t.Fatalf("unexpected empty file_read result: %+v", empty)
	}

	// Directory file_read skips default ignored dirs and respects max_entries.
	writeFixture(t, filepath.Join(root, "node_modules/pkg/index.js"), "x\n")
	writeFixture(t, filepath.Join(root, ".venv/cfg"), "x\n")
	writeFixture(t, filepath.Join(root, "a.txt"), "a\n")
	writeFixture(t, filepath.Join(root, "b.txt"), "b\n")
	writeFixture(t, filepath.Join(root, "c.txt"), "c\n")

	dirRes := call(t, e, "file_read", map[string]any{"path": "."})
	entries := dirRes["entries"].([]map[string]any)
	for _, item := range entries {
		if item["name"] == "node_modules" || item["name"] == ".venv" {
			t.Fatalf("expected ignored dir %q omitted from directory file_read: %+v", item["name"], entries)
		}
	}

	capped := call(t, e, "file_read", map[string]any{"path": ".", "max_entries": 2})
	if capped["total_entries"] != 2 || capped["truncated"] != true {
		t.Fatalf("expected max_entries=2 truncation, got %+v", capped)
	}

	// External directory file_read also skips ignored dirs and respects max_entries (host mode).
	hostEng, err := compute.New(compute.Config{Root: t.TempDir(), ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer hostEng.Close()
	extDir := t.TempDir()
	writeFixture(t, filepath.Join(extDir, "node_modules/x.js"), "x\n")
	writeFixture(t, filepath.Join(extDir, "one.txt"), "1\n")
	writeFixture(t, filepath.Join(extDir, "two.txt"), "2\n")
	writeFixture(t, filepath.Join(extDir, "three.txt"), "3\n")
	extRes := call(t, hostEng, "file_read", map[string]any{"path": extDir, "max_entries": 2})
	if extRes["total_entries"] != 2 || extRes["truncated"] != true {
		t.Fatalf("expected external dir max_entries=2 truncation, got %+v", extRes)
	}
	for _, item := range extRes["entries"].([]map[string]any) {
		if item["name"] == "node_modules" {
			t.Fatalf("expected ignored dir omitted in external directory file_read: %+v", extRes)
		}
	}
}

func TestFileTreeFormatOption(t *testing.T) {
	root := t.TempDir()
	e, err := compute.New(compute.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	writeFixture(t, filepath.Join(root, "src/app.go"), "package main\n")

	defaultTree := call(t, e, "file_tree", map[string]any{"path": "."})
	if defaultTree["tree"] == nil || defaultTree["entries"] != nil {
		t.Fatalf("expected default format=tree to include tree and omit entries: %+v", defaultTree)
	}

	both := call(t, e, "file_tree", map[string]any{"path": ".", "format": "both"})
	if both["tree"] == nil || both["entries"] == nil {
		t.Fatalf("expected format=both to include tree and entries: %+v", both)
	}

	treeOnly := call(t, e, "file_tree", map[string]any{"path": ".", "format": "tree"})
	if treeOnly["tree"] == nil || treeOnly["entries"] != nil {
		t.Fatalf("expected format=tree to include tree and omit entries: %+v", treeOnly)
	}

	jsonOnly := call(t, e, "file_tree", map[string]any{"path": ".", "format": "json"})
	if jsonOnly["entries"] == nil || jsonOnly["tree"] != nil {
		t.Fatalf("expected format=json to include entries and omit tree: %+v", jsonOnly)
	}

	if _, err := e.Call(context.Background(), "file_tree", map[string]any{"path": ".", "format": "yaml"}); err == nil {
		t.Fatal("expected invalid format to fail")
	}
}
