package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const mockBearer = "mock-benchmark-token"

func mockSchema(name string, props ...string) map[string]any {
	properties := make(map[string]any)
	for _, prop := range props {
		name, kind, typed := strings.Cut(prop, ":")
		if !typed {
			kind = "string"
		}
		properties[name] = map[string]string{"type": kind}
	}
	return map[string]any{"name": name, "inputSchema": map[string]any{"type": "object", "properties": properties}}
}

func mockRead(file, content string) map[string]any {
	return map[string]any{"ok": true, "path": file, "content": "1: " + content}
}

type harnessMock struct {
	t           *testing.T
	profile     string
	sse         bool
	native      bool
	badRead     string
	neverFinish bool
	alterList   func([]any) []any
	jobResponse func(http.ResponseWriter, *http.Request, string, map[string]any) bool
	lists       atomic.Int32
	active      atomic.Int32
	peak        atomic.Int32
	jobSeq      atomic.Int32
	mu          sync.Mutex
	polls       map[string]int
}

func (m *harnessMock) reply(w http.ResponseWriter, r *http.Request, value any) {
	if !m.sse {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	_, _ = fmt.Fprint(w, ": keepalive\r\n\r\nid: retry-primer\r\ndata:\r\n\r\n")
	_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\r\n\r\n")
	payload, err := json.MarshalIndent(value, "", " ")
	if err != nil {
		m.t.Error("could not encode mock response")
		return
	}
	for _, line := range strings.Split(string(payload), "\n") {
		_, _ = fmt.Fprint(w, "data: ", line, "\r\n")
	}
	_, _ = fmt.Fprint(w, "\r\n")
	w.(http.Flusher).Flush()
	// An MCP client must finish when the matching event arrives even while the stream stays open.
	select {
	case <-r.Context().Done():
	case <-time.After(2 * time.Second):
		m.t.Error("SSE stream was left open")
	}
}

func (m *harnessMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
		if r.Header.Get("Authorization") != "" {
			m.t.Error("health request contained credential")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"status":"ok"}`)
		return
	}
	var req struct {
		Method string
		ID     uint64
		Params object
	}
	if r.URL.Path != "/mcp" || r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
		m.t.Error("unexpected request")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+mockBearer {
		m.t.Error("MCP request missing test authentication")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if req.Method != "initialize" && (r.Header.Get("Mcp-Session-Id") != "mock-session" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18") {
		m.t.Error("request missing initialized MCP headers")
	}
	response := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "mock-session")
		response["result"] = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": object{}}, "serverInfo": map[string]string{"name": "mock", "version": "1"}}
	case "notifications/initialized":
		if req.ID != 0 {
			m.t.Error("initialized notification used a request ID")
		}
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/list":
		if m.profile == "direct" {
			tools := []any{mockSchema("file_read", "path"), mockSchema("file_search"), mockSchema("shell_exec"), mockSchema("job_start"), mockSchema("job_inspect")}
			if m.alterList != nil && m.lists.Add(1) > 1 {
				tools = m.alterList(tools)
			}
			response["result"] = map[string]any{"tools": tools}
		} else {
			cursor, _ := field[string](req.Params, "cursor")
			if cursor == "" {
				args := "args_json"
				if m.native {
					args = "args:object"
				}
				response["result"] = map[string]any{"tools": []any{mockSchema("inspect", "name", args), mockSchema("act", "name", args)}, "nextCursor": "page-two"}
			} else {
				if cursor != "page-two" {
					m.t.Error("invalid pagination cursor")
				}
				calls := "calls_json"
				if m.native {
					calls = "calls:array"
				}
				tools := []any{mockSchema("batch_read", calls)}
				if m.profile == "agy" {
					tools = append(tools, mockSchema("read_file", "Path"), mockSchema("run_command", "CommandLine"))
				}
				response["result"] = map[string]any{"tools": tools}
			}
		}
	case "tools/call":
		name, _ := field[string](req.Params, "name")
		args, _ := field[object](req.Params, "arguments")
		if name == "inspect" || name == "act" {
			route := name
			name, _ = field[string](args, "name")
			var valid bool
			if m.native {
				args, valid = field[object](args, "args")
			} else {
				encoded, _ := field[string](args, "args_json")
				args, valid = jsonObject([]byte(encoded))
			}
			if !valid || ((name == "shell_exec" || name == "job_start") != (route == "act")) {
				m.t.Error("tool used incorrect compact route or arguments")
			}
		}
		if m.jobResponse != nil && (name == "job_start" || name == "job_inspect") && m.jobResponse(w, r, name, response) {
			return
		}
		payload, text := m.tool(name, args)
		if name == "file_read" && m.badRead != "" {
			switch m.badRead {
			case "id":
				response["id"] = req.ID + 1
			case "rpc":
				response["error"] = map[string]any{"code": -32603, "message": mockBearer}
				m.reply(w, r, response)
				return
			case "tool":
				payload = map[string]any{"ok": false, "error": mockBearer}
			case "isError":
				response["result"] = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": mockBearer}}}
				m.reply(w, r, response)
				return
			case "fixture":
				payload = mockRead(firstFile, "wrong fixture text")
			}
		}
		if text != "" || m.profile == "direct" {
			if text == "" {
				data, _ := json.Marshal(payload)
				text = string(data)
			}
			response["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		} else {
			response["result"] = map[string]any{"structuredContent": payload, "content": []any{}}
		}
	default:
		m.t.Error("unexpected MCP method")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	m.reply(w, r, response)
}

func (m *harnessMock) tool(name string, args object) (map[string]any, string) {
	switch name {
	case "file_read", "read_file":
		started := m.active.Add(1)
		defer m.active.Add(-1)
		for peak := m.peak.Load(); started > peak && !m.peak.CompareAndSwap(peak, started); peak = m.peak.Load() {
		}
		time.Sleep(15 * time.Millisecond)
		file, _ := field[string](args, "path")
		if name == "read_file" {
			file, _ = field[string](args, "Path")
			first, _ := field[int](args, "StartLine")
			last, _ := field[int](args, "EndLine")
			if file != "/fixtures/"+firstFile || first != 1 || last != 1 {
				m.t.Error("alias read did not use equivalent slice")
			}
			return nil, "1: " + marker
		}
		if file != firstFile {
			m.t.Error("read did not use synthetic file")
		}
		return mockRead(file, marker), ""
	case "file_search":
		pattern, _ := field[string](args, "pattern")
		file, _ := field[string](args, "path")
		if pattern != marker || file != firstFile {
			m.t.Error("search did not use synthetic fixture")
		}
		return map[string]any{"count": 1, "matches": []any{map[string]any{"path": firstFile, "line": 1, "text": marker}}}, ""
	case "batch_read":
		encoded := args["calls"]
		if !m.native {
			packed, _ := field[string](args, "calls_json")
			encoded = []byte(packed)
		}
		var calls []struct {
			Name string
			Args object
		}
		if err := json.Unmarshal(encoded, &calls); err != nil || len(calls) != 2 {
			m.t.Error("batch missed two calls")
			return nil, ""
		}
		items := []any{}
		fixtures := []string{firstFile, secondFile}
		for i, call := range calls {
			file, _ := field[string](call.Args, "path")
			if call.Name != "file_read" || file != fixtures[i] {
				m.t.Error("batch did not read intended fixtures")
			}
			items = append(items, map[string]any{"name": "file_read", "ok": true, "result": mockRead(file, []string{marker, secondMark}[i])})
		}
		return map[string]any{"ok": true, "results": items}, ""
	case "shell_exec", "run_command":
		if name == "run_command" {
			cmd, _ := field[string](args, "CommandLine")
			wait, _ := field[int](args, "WaitMsBeforeAsync")
			if cmd != command || wait != 1000 {
				m.t.Error("alias shell did not use equivalent command")
			}
			return nil, marker + "\n"
		}
		cmd, _ := field[string](args, "command")
		readOnly, _ := field[bool](args, "read_only")
		if cmd != command || !readOnly {
			m.t.Error("shell did not use fixed read-only command")
		}
		return map[string]any{"ok": true, "exit_code": 0, "timed_out": false, "stdout": marker + "\n"}, ""
	case "job_start":
		cmd, _ := field[string](args, "command")
		if cmd != jobCommand {
			m.t.Error("job did not use fixed command")
		}
		return map[string]any{"id": fmt.Sprintf("job-%d", m.jobSeq.Add(1)), "error": ""}, ""
	case "job_inspect":
		id, _ := field[string](args, "job_id")
		m.mu.Lock()
		m.polls[id]++
		poll := m.polls[id]
		m.mu.Unlock()
		if m.neverFinish || poll == 1 {
			return map[string]any{"id": id, "status": "running"}, ""
		}
		return map[string]any{"id": id, "status": "completed", "exit_code": 0, "tail": marker + "\n", "error": ""}, ""
	}
	m.t.Error("unexpected tool call")
	return nil, ""
}

func TestBenchmarkOverHTTP(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)
	for _, endpoint := range []string{"direct", "compact-packed", "compact-native", "agy"} {
		t.Run(endpoint, func(t *testing.T) {
			profile, _, _ := strings.Cut(endpoint, "-")
			mock := &harnessMock{t: t, profile: profile, sse: profile != "direct", native: endpoint == "compact-native", polls: map[string]int{}}
			server := httptest.NewServer(mock)
			defer server.Close()
			profileFlag := "auto"
			if profile == "agy" {
				profileFlag = "agy"
			}
			var out, diagnostics bytes.Buffer
			code := run(context.Background(), []string{"-url", server.URL, "-profile", profileFlag, "-agy-workspace", "/fixtures", "-iterations", "4", "-concurrency", "3", "-shell", "-jobs", "-poll-interval", "1ms"}, &out, &diagnostics)
			var result report
			if err := json.Unmarshal(out.Bytes(), &result); code != 0 || err != nil {
				t.Fatalf("unexpected benchmark result (exit %d): %s %s", code, out.String(), diagnostics.String())
			}
			if result.Profile != profile || result.Protocol != "2025-06-18" || result.Schema == nil || result.Initialize.Requests != 2 {
				t.Fatal("MCP negotiation or profile missing in report")
			}
			expectedRows, pages := 12, 1
			if mock.sse {
				expectedRows, pages = 14, 2
				if result.Schema.HTTP.ResponseBytes <= result.Schema.HTTP.JSONBytes {
					t.Fatal("SSE framing missing from body bytes")
				}
			}
			if len(result.Rows) != expectedRows || result.Schema.HTTP.Requests != pages || result.Schema.EstTokens != float64(result.Schema.HTTP.JSONBytes)/4 {
				t.Fatal("schema discovery or reporting incomplete")
			}
			for _, row := range result.Rows {
				if row.Samples != 4 || row.Attempted != 4 || row.Unstarted != 0 || row.Successes != row.Samples || row.Latency.P50 == nil || row.Latency.P95 == nil || row.Throughput <= 0 {
					t.Fatalf("missing sample data for %s", row.Operation)
				}
				if row.Operation == "job_completion" && (row.Polls != 8 || row.PollSuccess != 8 || row.Traffic.Requests != 12 || row.PollLatency == nil) {
					t.Fatal("job startup and polling were not independently counted")
				}
				if row.Operation == "batch_read" && row.FixtureReads != 2 {
					t.Fatal("batch fixture count is missing")
				}
			}
			if mock.peak.Load() < 2 || bytes.Contains(out.Bytes(), []byte(mockBearer)) {
				t.Fatal("concurrent calls did not overlap or report leaked credential")
			}
		})
	}
}

func TestTimedCatalogMatchesDiscovery(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)
	for _, test := range []struct {
		name  string
		alter func([]any) []any
		want  int
	}{
		{"empty", func([]any) []any { return []any{} }, 1},
		{"renamed", func(tools []any) []any { tools[0] = mockSchema("other_read", "path"); return tools }, 1},
		{"changed schema", func(tools []any) []any { tools[0] = mockSchema("file_read", "filename"); return tools }, 1},
		{"changed output schema", func(tools []any) []any {
			tools[0].(map[string]any)["outputSchema"] = map[string]any{"type": "object"}
			return tools
		}, 1},
		{"reordered", func(tools []any) []any { tools[0], tools[1] = tools[1], tools[0]; return tools }, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(&harnessMock{t: t, profile: "direct", alterList: test.alter})
			defer server.Close()
			var out, diagnostics bytes.Buffer
			code := run(context.Background(), []string{"-url", server.URL, "-iterations", "1"}, &out, &diagnostics)
			var result report
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != test.want || len(result.Rows) != 4 {
				t.Fatalf("exit %d, want %d, report error %v", code, test.want, err)
			}
			if result.Rows[1].Errors["catalog_changed"] != test.want {
				t.Fatalf("unexpected timed catalog errors: %v", result.Rows[1].Errors)
			}
		})
	}
}

func TestSSECountsBytesReadAhead(t *testing.T) {
	body := "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}\n\n: already buffered\n\n"
	_, consumed, payload, err := readSSE(context.Background(), strings.NewReader(body), 7)
	if err != nil || consumed != len(body) || payload != len(`{"jsonrpc":"2.0","id":7,"result":{}}`) {
		t.Fatalf("consumed %d of %d, JSON bytes %d, error %v", consumed, len(body), payload, err)
	}
}

func TestFailuresSetExitStatus(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)
	for _, test := range []struct{ kind, category string }{
		{"rpc", "rpc_error"}, {"id", string(invalidRPC)}, {"tool", string(toolFailure)}, {"isError", string(toolFailure)}, {"fixture", string(fixtureFailed)},
	} {
		t.Run(test.kind, func(t *testing.T) {
			server := httptest.NewServer(&harnessMock{t: t, profile: "direct", badRead: test.kind})
			defer server.Close()
			var out, diagnostics bytes.Buffer
			code := run(context.Background(), []string{"-url", server.URL, "-iterations", "1"}, &out, &diagnostics)
			if code != 1 || !strings.Contains(out.String(), `"`+test.category+`": 1`) || strings.Contains(out.String()+diagnostics.String(), mockBearer) {
				t.Fatalf("expected one redacted %s failure and exit 1, got exit %d", test.category, code)
			}
		})
	}
}

func TestJobPollBound(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)
	server := httptest.NewServer(&harnessMock{t: t, profile: "direct", neverFinish: true, polls: map[string]int{}})
	defer server.Close()
	var out, diagnostics bytes.Buffer
	code := run(context.Background(), []string{"-url", server.URL, "-iterations", "1", "-jobs", "-poll-attempts", "3", "-poll-interval", "1ms"}, &out, &diagnostics)
	var result report
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 1 || len(result.Rows) != 5 {
		t.Fatalf("expected bounded polling failure, got exit %d", code)
	}
	job := result.Rows[len(result.Rows)-1]
	if job.Operation != "job_completion" || job.Polls != 3 || job.PollSuccess != 3 || job.Errors[string(pollsExhausted)] != 1 || job.Traffic.Requests != 4 || job.Latency.P95 != nil {
		t.Fatal("job poll bound or failure accounting incorrect")
	}
	if len(job.PendingJobIDs) != 1 || job.PendingJobIDs[0] != "job-1" || job.UnknownLaunches != 0 {
		t.Fatal("acknowledged job without a terminal status was not reported")
	}
}

func TestJobCancellation(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mock := &harnessMock{t: t, profile: "direct", jobResponse: func(w http.ResponseWriter, r *http.Request, name string, reply map[string]any) bool {
		if name != "job_inspect" {
			return false
		}
		cancel()
		<-r.Context().Done()
		return true
	}}
	server := httptest.NewServer(mock)
	defer server.Close()
	var out, diagnostics bytes.Buffer
	code := run(ctx, []string{"-url", server.URL, "-iterations", "3", "-concurrency", "2", "-jobs"}, &out, &diagnostics)
	var result report
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 1 || len(result.Rows) != 10 {
		t.Fatalf("expected canceled benchmark report, got exit %d, decode error %v", code, err)
	}
	sequential, concurrent := result.Rows[8], result.Rows[9]
	if sequential.Attempted != 1 || sequential.Unstarted != 2 || sequential.Errors["canceled"] != 1 || sequential.Polls != 1 || sequential.UnknownLaunches != 0 || len(sequential.PendingJobIDs) != 1 || sequential.PendingJobIDs[0] != "job-1" {
		t.Fatalf("in-flight job and unstarted samples were not accounted for: %+v", sequential)
	}
	if concurrent.Attempted != 0 || concurrent.Unstarted != 3 || len(concurrent.Errors) != 0 || mock.jobSeq.Load() != 1 {
		t.Fatalf("canceled work was counted as attempted: %+v", concurrent)
	}
}

func TestJobLaunchAndTerminalOutcomes(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)
	for _, test := range []struct {
		name, phase, category string
		unknown               int
	}{
		{"lost launch response", "job_start", "transport_error", 1},
		{"HTTP launch error", "job_start", "http_403", 1},
		{"tool launch error", "job_start", string(toolFailure), 1},
		{"RPC launch error", "job_start", string(rpcFailure), 1},
		{"credential in job ID", "job_start", string(invalidTool), 1},
		{"observed terminal failure", "job_inspect", string(toolFailure), 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			mock := &harnessMock{t: t, profile: "direct"}
			mock.jobResponse = func(w http.ResponseWriter, r *http.Request, name string, reply map[string]any) bool {
				if name != test.phase {
					return false
				}
				switch test.name {
				case "lost launch response":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return true
					}
					_ = conn.Close()
				case "HTTP launch error":
					http.Error(w, mockBearer, http.StatusForbidden)
				case "tool launch error":
					reply["result"] = map[string]any{"structuredContent": map[string]any{"ok": false, "error": mockBearer}}
					mock.reply(w, r, reply)
				case "RPC launch error":
					reply["error"] = map[string]any{"code": -32603, "message": mockBearer}
					mock.reply(w, r, reply)
				case "credential in job ID", "observed terminal failure":
					payload := map[string]any{"id": mockBearer}
					if test.phase == "job_inspect" {
						payload = map[string]any{"id": "job-1", "status": "failed", "error": mockBearer}
					}
					reply["result"] = map[string]any{"structuredContent": payload}
					mock.reply(w, r, reply)
				}
				return true
			}
			server := httptest.NewServer(mock)
			defer server.Close()
			var out, diagnostics bytes.Buffer
			code := run(context.Background(), []string{"-url", server.URL, "-iterations", "1", "-jobs"}, &out, &diagnostics)
			var result report
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 1 || len(result.Rows) != 5 {
				t.Fatalf("expected job benchmark failure, got exit %d, decode error %v", code, err)
			}
			job := result.Rows[4]
			if job.Attempted != 1 || job.Errors[test.category] != 1 || job.UnknownLaunches != test.unknown || len(job.PendingJobIDs) != 0 || strings.Contains(out.String()+diagnostics.String(), mockBearer) {
				t.Fatal("incorrect job outcome or credential redaction")
			}
		})
	}
}

func TestJobLaunchValidationBeforeSend(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid job arguments reached the server")
	}))
	defer server.Close()
	cfg := options{endpoint: localEndpoint(server.URL), timeout: time.Second}
	c := newClient(cfg, mockBearer)
	defer c.http.CloseIdleConnections()
	start := toolCall{name: "job_start", via: "act", args: map[string]any{"command": make(chan string)}}
	sample := jobOperation(c, cfg, start, toolCall{name: "job_inspect"}).run(context.Background())
	if sample.err != benchmarkError("invalid_request") || sample.Requests != 0 || sample.unknownLaunch || sample.pendingJobID != "" {
		t.Fatalf("pre-send validation was recorded as a possible launch: %+v", sample)
	}
}

func TestRequestBoundaries(t *testing.T) {
	t.Run("redirect", func(t *testing.T) {
		dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("redirect reached another origin")
		}))
		defer dest.Close()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		c := newClient(options{endpoint: localEndpoint(server.URL), timeout: time.Second}, mockBearer)
		defer c.http.CloseIdleConnections()
		if _, counts, err := c.rpc(context.Background(), "tools/list", object{}); err != statusError(http.StatusTemporaryRedirect) || counts.ResponseBytes != 0 {
			t.Fatalf("expected rejected redirect with no body read, got %v and %d bytes", err, counts.ResponseBytes)
		}
	})
	t.Run("stalled SSE", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, ": started\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		c := newClient(options{endpoint: localEndpoint(server.URL), timeout: 50 * time.Millisecond}, "")
		defer c.http.CloseIdleConnections()
		if _, counts, err := c.rpc(context.Background(), "tools/list", object{}); err != benchmarkError("timeout") || counts.ResponseBytes != len(": started\n\n") || counts.JSONBytes != 0 {
			t.Fatalf("expected a partial body read and deadline, got %v and %+v", err, counts)
		}
	})
	t.Run("degraded health", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":false,"status":"degraded"}`)
		}))
		defer server.Close()
		c := newClient(options{endpoint: localEndpoint(server.URL), timeout: time.Second}, "")
		defer c.http.CloseIdleConnections()
		if _, err := c.health(context.Background()); err != benchmarkError("unhealthy") {
			t.Fatalf("expected failure for degraded HTTP 200, got %v", err)
		}
	})
	t.Run("endpoint and credentials", func(t *testing.T) {
		for _, address := range []string{"", "http://example.org", "http://localhost.invalid/mcp", "http://localhost/mcp?private", "http://token@127.0.0.1/mcp"} {
			if localEndpoint(address) != nil {
				t.Fatal("invalid benchmark endpoint accepted")
			}
		}
		file := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(file, []byte(mockBearer+"\n"), 0600); err != nil {
			t.Fatal("failed to create test credential file")
		}
		if token, err := bearerToken(file); err != nil || token != mockBearer {
			t.Fatal("could not read private credential file")
		}
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal("failed to empty test credential file")
		}
		if _, err := bearerToken(file); err == nil {
			t.Fatal("empty credential file was accepted")
		}
		if err := os.Chmod(file, 0644); err != nil {
			t.Fatal("could not make token file public for test")
		}
		if _, err := bearerToken(file); err == nil {
			t.Fatal("public credential file was accepted")
		}
	})
}

func TestSelfContainedFixtures(t *testing.T) {
	t.Setenv("GEMINI_HARNESS_BENCH_TOKEN", mockBearer)

	t.Run("local fixture-dir creates and cleans up", func(t *testing.T) {
		ws := t.TempDir()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"ok":true,"status":"ok"}`)
				return
			}
			var req struct {
				Method string
				ID     uint64
				Params object
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "fs-session")
				reply["result"] = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": object{}}, "serverInfo": map[string]string{"name": "fs-mock", "version": "1"}}
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				reply["result"] = map[string]any{"tools": []any{mockSchema("file_read", "path"), mockSchema("file_search"), mockSchema("batch_read", "calls:array")}}
			case "tools/call":
				name, _ := field[string](req.Params, "name")
				args, _ := field[object](req.Params, "arguments")
				var payload map[string]any
				switch name {
				case "file_read":
					p, _ := field[string](args, "path")
					raw, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(p)))
					if err != nil {
						payload = map[string]any{"ok": false, "error": err.Error()}
					} else {
						payload = mockRead(p, strings.TrimSpace(string(raw)))
					}
				case "file_search":
					p, _ := field[string](args, "path")
					pat, _ := field[string](args, "pattern")
					raw, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(p)))
					if err != nil || !strings.Contains(string(raw), pat) {
						payload = map[string]any{"count": 0, "matches": []any{}}
					} else {
						payload = map[string]any{"count": 1, "matches": []any{map[string]any{"path": p, "line": 1, "text": strings.TrimSpace(string(raw))}}}
					}
				case "batch_read":
					var calls []struct {
						Name string
						Args object
					}
					_ = json.Unmarshal(args["calls"], &calls)
					items := make([]any, 0, len(calls))
					for _, c := range calls {
						p, _ := field[string](c.Args, "path")
						raw, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(p)))
						if err != nil {
							items = append(items, map[string]any{"name": c.Name, "ok": false, "error": err.Error()})
						} else {
							items = append(items, map[string]any{"name": c.Name, "ok": true, "result": mockRead(p, strings.TrimSpace(string(raw)))})
						}
					}
					payload = map[string]any{"ok": true, "results": items}
				}
				data, _ := json.Marshal(payload)
				reply["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": string(data)}}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
		}))
		defer server.Close()

		var out, diagnostics bytes.Buffer
		code := run(context.Background(), []string{"-url", server.URL, "-fixture-dir", ws, "-iterations", "2", "-concurrency", "2"}, &out, &diagnostics)
		if code != 0 {
			t.Fatalf("expected exit 0 with -fixture-dir, got %d: %s %s", code, out.String(), diagnostics.String())
		}
		if _, err := os.Stat(filepath.Join(ws, benchFixtureDir)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be cleaned up on exit, stat err=%v", benchFixtureDir, err)
		}
	})

	t.Run("auto-creates via MCP file_write and cleans up", func(t *testing.T) {
		var mu sync.Mutex
		files := map[string]string{}
		cleaned := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"ok":true,"status":"ok"}`)
				return
			}
			var req struct {
				Method string
				ID     uint64
				Params object
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "mcp-session")
				reply["result"] = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": object{}}, "serverInfo": map[string]string{"name": "mcp-mock", "version": "1"}}
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				reply["result"] = map[string]any{"tools": []any{
					mockSchema("file_read", "path"),
					mockSchema("file_write", "path", "content"),
					mockSchema("file_search"),
					mockSchema("shell_exec", "command"),
				}}
			case "tools/call":
				name, _ := field[string](req.Params, "name")
				args, _ := field[object](req.Params, "arguments")
				var payload map[string]any
				mu.Lock()
				switch name {
				case "file_write":
					p, _ := field[string](args, "path")
					content, _ := field[string](args, "content")
					files[p] = content
					payload = map[string]any{"ok": true, "path": p}
				case "file_read":
					p, _ := field[string](args, "path")
					if content, ok := files[p]; ok {
						payload = mockRead(p, strings.TrimSpace(content))
					} else {
						payload = map[string]any{"ok": false, "error": "not found"}
					}
				case "file_search":
					p, _ := field[string](args, "path")
					pat, _ := field[string](args, "pattern")
					if content, ok := files[p]; ok && strings.Contains(content, pat) {
						payload = map[string]any{"count": 1, "matches": []any{map[string]any{"path": p, "line": 1, "text": strings.TrimSpace(content)}}}
					} else {
						payload = map[string]any{"count": 0, "matches": []any{}}
					}
				case "shell_exec":
					cmd, _ := field[string](args, "command")
					if strings.Contains(cmd, "rm -rf "+benchFixtureDir) {
						for k := range files {
							if strings.HasPrefix(k, benchFixtureDir+"/") {
								delete(files, k)
							}
						}
						cleaned = true
					}
					payload = map[string]any{"ok": true, "exit_code": 0, "stdout": ""}
				}
				mu.Unlock()
				data, _ := json.Marshal(payload)
				reply["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": string(data)}}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
		}))
		defer server.Close()

		var out, diagnostics bytes.Buffer
		code := run(context.Background(), []string{"-url", server.URL, "-iterations", "2", "-concurrency", "1"}, &out, &diagnostics)
		if code != 0 {
			t.Fatalf("expected exit 0 with MCP auto-fixtures, got %d: %s %s", code, out.String(), diagnostics.String())
		}
		mu.Lock()
		wasCleaned := cleaned && len(files) == 0
		mu.Unlock()
		if !wasCleaned {
			t.Fatal("expected auto-created .bench_fixture/ files to be cleaned up on exit")
		}
	})
}
