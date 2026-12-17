package bench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/bench"
)

func hasHiddenPathSegment(p string) bool {
	for _, seg := range strings.Split(path.Clean(p), "/") {
		if seg != "." && seg != ".." && strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func mockToolSchema(name string, props ...string) map[string]any {
	properties := map[string]any{}
	for _, p := range props {
		properties[p] = map[string]any{"type": "string"}
	}
	return map[string]any{
		"name": name,
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": properties,
		},
	}
}

func TestFixtureDirIsNonHidden(t *testing.T) {
	if bench.FixtureDir != "bench_fixture" {
		t.Fatalf("FixtureDir = %q, want %q", bench.FixtureDir, "bench_fixture")
	}
	if hasHiddenPathSegment(bench.FixtureDir) {
		t.Fatalf("FixtureDir %q must not be dot-prefixed", bench.FixtureDir)
	}
}

func TestPrepareFixturesLocalDirAndCleanup(t *testing.T) {
	ws := t.TempDir()
	want1 := path.Join(bench.FixtureDir, bench.FirstFile)
	want2 := path.Join(bench.FixtureDir, bench.SecondFile)
	if hasHiddenPathSegment(want1) || hasHiddenPathSegment(want2) {
		t.Fatalf("fixture paths must not contain hidden segments: %q, %q", want1, want2)
	}

	var mu sync.Mutex
	var checkedLocal bool
	var localErr error

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":true,"status":"ok"}`)
			return
		}
		var req struct {
			Method string  `json:"method"`
			ID     uint64  `json:"id"`
			Params jsonObj `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}

		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "bench-session")
			reply["result"] = map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "mock", "version": "1"},
			}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			reply["result"] = map[string]any{
				"tools": []any{
					mockToolSchema("file_read", "path"),
					mockToolSchema("file_search", "pattern", "path"),
				},
			}
		case "tools/call":
			name, _ := field[string](req.Params, "name")
			args, _ := field[jsonObj](req.Params, "arguments")
			rel, _ := field[string](args, "path")

			var payload map[string]any
			if name == "file_search" {
				pat, _ := field[string](args, "pattern")
				data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
				if err == nil && strings.Contains(string(data), pat) {
					payload = map[string]any{
						"ok":    true,
						"count": 1,
						"matches": []any{
							map[string]any{"path": rel, "line": 1, "text": strings.TrimSpace(string(data))},
						},
					}
				} else {
					payload = map[string]any{"ok": true, "count": 0, "matches": []any{}}
				}
			} else {
				mu.Lock()
				if !checkedLocal {
					checkedLocal = true
					got1, err1 := os.ReadFile(filepath.Join(ws, filepath.FromSlash(want1)))
					got2, err2 := os.ReadFile(filepath.Join(ws, filepath.FromSlash(want2)))
					switch {
					case rel != want1:
						localErr = fmt.Errorf("file_read path = %q, want %q", rel, want1)
					case err1 != nil || strings.TrimSpace(string(got1)) != bench.Marker:
						localErr = fmt.Errorf("first fixture content = %q, err = %v, want %q", string(got1), err1, bench.Marker)
					case err2 != nil || strings.TrimSpace(string(got2)) != bench.SecondMarker:
						localErr = fmt.Errorf("second fixture content = %q, err = %v, want %q", string(got2), err2, bench.SecondMarker)
					}
				}
				mu.Unlock()

				data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
				if err != nil {
					payload = map[string]any{"ok": false, "error": err.Error()}
				} else {
					payload = map[string]any{"ok": true, "path": rel, "content": string(data)}
				}
			}
			raw, _ := json.Marshal(payload)
			reply["result"] = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": string(raw)}},
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()

	var out, diagnostics bytes.Buffer
	code := bench.Run(context.Background(), []string{"-url", server.URL, "-iterations", "1", "-concurrency", "1", "-fixture-dir", ws}, &out, &diagnostics)
	if code != 0 {
		t.Fatalf("Run exited %d, want 0\nstdout: %s\nstderr: %s", code, out.String(), diagnostics.String())
	}
	if !checkedLocal {
		t.Fatal("expected file_read call to verify prepared local fixtures")
	}
	if localErr != nil {
		t.Fatal(localErr)
	}
	if _, err := os.Stat(filepath.Join(ws, bench.FixtureDir)); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed by cleanup, stat err = %v", bench.FixtureDir, err)
	}
}

func TestSearchWorkloadWithDefaultNonHiddenFileSearch(t *testing.T) {
	for _, mode := range []string{"fixture-dir", "mcp-auto"} {
		t.Run(mode, func(t *testing.T) {
			ws := t.TempDir()
			var mu sync.Mutex
			cleaned := false
			searchCalls := 0

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/healthz" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"ok":true,"status":"ok"}`)
					return
				}
				var req struct {
					Method string  `json:"method"`
					ID     uint64  `json:"id"`
					Params jsonObj `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}

				switch req.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "bench-session")
					reply["result"] = map[string]any{
						"protocolVersion": "2025-06-18",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]string{"name": "mock", "version": "1"},
					}
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
					return
				case "tools/list":
					reply["result"] = map[string]any{
						"tools": []any{
							mockToolSchema("file_read", "path"),
							mockToolSchema("file_write", "path", "content"),
							mockToolSchema("file_search", "pattern", "path"),
							mockToolSchema("shell_exec", "command"),
						},
					}
				case "tools/call":
					name, _ := field[string](req.Params, "name")
					args, _ := field[jsonObj](req.Params, "arguments")
					var payload map[string]any

					mu.Lock()
					switch name {
					case "file_write":
						rel, _ := field[string](args, "path")
						content, _ := field[string](args, "content")
						full := filepath.Join(ws, filepath.FromSlash(rel))
						_ = os.MkdirAll(filepath.Dir(full), 0o755)
						_ = os.WriteFile(full, []byte(content), 0o644)
						payload = map[string]any{"ok": true, "path": rel}
					case "file_read":
						rel, _ := field[string](args, "path")
						data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
						if err != nil {
							payload = map[string]any{"ok": false, "error": "not found"}
						} else {
							payload = map[string]any{"ok": true, "path": rel, "content": string(data)}
						}
					case "file_search":
						searchCalls++
						rel, _ := field[string](args, "path")
						pat, _ := field[string](args, "pattern")
						// Mirror default ripgrep/file_search behavior: skip dot-prefixed paths.
						if hasHiddenPathSegment(rel) {
							payload = map[string]any{"ok": true, "count": 0, "matches": []any{}}
						} else if data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel))); err == nil && strings.Contains(string(data), pat) {
							payload = map[string]any{
								"ok":    true,
								"count": 1,
								"matches": []any{
									map[string]any{"path": rel, "line": 1, "text": strings.TrimSpace(string(data))},
								},
							}
						} else {
							payload = map[string]any{"ok": true, "count": 0, "matches": []any{}}
						}
					case "shell_exec":
						cmd, _ := field[string](args, "command")
						if cmd == "rm -rf "+bench.FixtureDir {
							_ = os.RemoveAll(filepath.Join(ws, bench.FixtureDir))
							cleaned = true
						}
						payload = map[string]any{"ok": true, "exit_code": 0, "stdout": ""}
					}
					mu.Unlock()

					raw, _ := json.Marshal(payload)
					reply["result"] = map[string]any{
						"content": []any{map[string]any{"type": "text", "text": string(raw)}},
					}
				}

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer server.Close()

			args := []string{"-url", server.URL, "-iterations", "3", "-concurrency", "2"}
			if mode == "fixture-dir" {
				args = append(args, "-fixture-dir", ws)
			}

			var out, diagnostics bytes.Buffer
			code := bench.Run(context.Background(), args, &out, &diagnostics)
			if code != 0 {
				t.Fatalf("Run exited %d, want 0\nstdout: %s\nstderr: %s", code, out.String(), diagnostics.String())
			}

			var report bench.Report
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("decode report: %v", err)
			}
			foundSearch := 0
			for _, row := range report.Rows {
				if row.Operation == "search" {
					foundSearch++
					if row.Successes != row.Samples {
						t.Fatalf("search row (workers=%d): successes=%d/%d errors=%v", row.Workers, row.Successes, row.Samples, row.Errors)
					}
				}
			}
			if foundSearch != 2 {
				t.Fatalf("expected 2 search rows (sequential + concurrent), got %d", foundSearch)
			}
			if searchCalls != 6 {
				t.Fatalf("expected 6 file_search calls, got %d", searchCalls)
			}
			if _, err := os.Stat(filepath.Join(ws, bench.FixtureDir)); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be cleaned up, stat err = %v", bench.FixtureDir, err)
			}
			if mode == "mcp-auto" && !cleaned {
				t.Fatalf("expected MCP cleanup command `rm -rf %s` to run", bench.FixtureDir)
			}
		})
	}
}
