package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptrace"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// FirstFile is the primary benchmark fixture filename.
	FirstFile = "harness-bench.txt"
	// SecondFile is the secondary benchmark fixture filename.
	SecondFile = "harness-bench-second.txt"
	// FixtureDir is the temporary fixture directory created during self-contained runs.
	FixtureDir = "bench_fixture"
	// Marker is the expected content of FirstFile and command output.
	Marker = "harness_bench_ok"
	// SecondMarker is the expected content of SecondFile.
	SecondMarker = "harness_bench_second_ok"
	// ShellCommand is the fixed read-only command used by the shell benchmark.
	ShellCommand = "printf '%s\\n' " + Marker
	// JobCommand is the fixed detached job command used by the job benchmark.
	JobCommand = "sleep 0.15; " + ShellCommand
)

// ToolCall describes a direct or routed MCP tool invocation.
type ToolCall struct {
	Name       string
	Via        string
	Args       map[string]any
	NativeArgs bool
}

func (call ToolCall) method() string {
	if call.Via != "" {
		return "POST tools/call " + call.Via + " -> " + call.Name
	}
	return "POST tools/call " + call.Name
}

// ToolOutput holds the decoded structured or text response of an MCP tool call.
type ToolOutput struct {
	Payload map[string]json.RawMessage
	Text    string
}

func validateOK(payload jsonObj) error {
	if _, present := payload["ok"]; present {
		ok, valid := field[bool](payload, "ok")
		if !valid {
			return ErrInvalidTool
		}
		if !ok {
			return ErrToolFailure
		}
	}
	if raw := payload["error"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		message, valid := field[string](payload, "error")
		if !valid {
			return ErrInvalidTool
		}
		if message != "" {
			return ErrToolFailure
		}
	}
	return nil
}

func decodeTool(result jsonObj) (ToolOutput, error) {
	if _, present := result["isError"]; present {
		failed, valid := field[bool](result, "isError")
		if !valid {
			return ToolOutput{}, ErrInvalidTool
		}
		if failed {
			return ToolOutput{}, ErrToolFailure
		}
	}
	var texts []string
	if _, present := result["content"]; present {
		blocks, valid := field[[]jsonObj](result, "content")
		if !valid {
			return ToolOutput{}, ErrInvalidTool
		}
		for _, block := range blocks {
			kind, _ := field[string](block, "type")
			if kind == "" {
				return ToolOutput{}, ErrInvalidTool
			}
			if kind == "text" {
				text, valid := field[string](block, "text")
				if !valid {
					return ToolOutput{}, ErrInvalidTool
				}
				texts = append(texts, text)
			}
		}
	}
	if _, present := result["structuredContent"]; present {
		payload, valid := field[jsonObj](result, "structuredContent")
		if !valid {
			return ToolOutput{}, ErrInvalidTool
		}
		return ToolOutput{Payload: payload}, validateOK(payload)
	}
	if len(texts) == 0 {
		return ToolOutput{}, ErrInvalidTool
	}
	if len(texts) == 1 {
		if payload, valid := jsonObject([]byte(texts[0])); valid {
			return ToolOutput{Payload: payload}, validateOK(payload)
		}
	}
	return ToolOutput{Text: strings.Join(texts, "\n")}, nil
}

func validateRead(out ToolOutput, file, match string, alias bool) error {
	content, _ := field[string](out.Payload, "content")
	reported, _ := field[string](out.Payload, "path")
	if alias && out.Payload == nil {
		content = out.Text
	}
	if reported != file && !(alias && (reported == "" || reported == FirstFile || reported == path.Base(file))) {
		return ErrFixtureFailed
	}
	line := strings.TrimRight(content, "\r\n")
	if line != match && line != "1: "+match {
		return ErrFixtureFailed
	}
	return nil
}

func validateSearch(out ToolOutput, expectedFile string) error {
	count, valid := field[int](out.Payload, "count")
	matches, ok := field[[]jsonObj](out.Payload, "matches")
	if !valid || !ok || count != 1 || len(matches) != 1 {
		return ErrFixtureFailed
	}
	file, _ := field[string](matches[0], "path")
	line, _ := field[int](matches[0], "line")
	text, _ := field[string](matches[0], "text")
	if file != expectedFile || line != 1 || text != Marker {
		return ErrFixtureFailed
	}
	return nil
}

func validateShell(out ToolOutput, alias bool) error {
	if alias && out.Payload == nil && strings.TrimSpace(out.Text) == Marker {
		return nil
	}
	exit, validExit := field[int](out.Payload, "exit_code")
	stdout, _ := field[string](out.Payload, "stdout")
	for _, flag := range []string{"timed_out", "canceled"} {
		if _, present := out.Payload[flag]; present {
			failed, valid := field[bool](out.Payload, flag)
			if !valid || failed {
				return ErrToolFailure
			}
		}
	}
	if !validExit || exit != 0 || strings.TrimSpace(stdout) != Marker {
		return ErrFixtureFailed
	}
	return nil
}

func validateBatch(out ToolOutput, file1, file2 string) error {
	items, ok := field[[]jsonObj](out.Payload, "results")
	if !ok || len(items) != 2 {
		return ErrFixtureFailed
	}
	fixtures := []struct{ file, marker string }{{file1, Marker}, {file2, SecondMarker}}
	for i, fixture := range fixtures {
		item := items[i]
		if err := validateOK(item); err != nil {
			return err
		}
		name, _ := field[string](item, "name")
		ok, _ := field[bool](item, "ok")
		result, _ := field[jsonObj](item, "result")
		if name != "file_read" || !ok {
			return ErrInvalidTool
		}
		if err := validateOK(result); err != nil {
			return err
		}
		if err := validateRead(ToolOutput{Payload: result}, fixture.file, fixture.marker, false); err != nil {
			return err
		}
	}
	return nil
}

func jobID(payload jsonObj) (string, bool) {
	id, ok := field[string](payload, "id")
	if !ok {
		id, _ = field[string](payload, "job_id")
	}
	if len(id) == 0 || len(id) > 128 || strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) >= 0 {
		return "", false
	}
	return id, true
}

func jobStatus(payload jsonObj, expectedID string) (bool, error) {
	id, ok := jobID(payload)
	status, _ := field[string](payload, "status")
	if !ok || id != expectedID {
		return false, ErrInvalidTool
	}
	switch status {
	case "running", "queued", "pending", "starting":
		return false, nil
	case "completed", "succeeded":
		exit, ok := field[int](payload, "exit_code")
		tail, _ := field[string](payload, "tail")
		if !ok || exit != 0 || strings.TrimSpace(tail) != Marker {
			return true, ErrFixtureFailed
		}
		return true, nil
	case "failed", "killed", "canceled", "cancelled", "timed_out", "stopped", "interrupted":
		return true, ErrToolFailure
	default:
		return false, ErrInvalidTool
	}
}

type observation struct {
	Traffic
	polls         int
	pollOK        []time.Duration
	pendingJobID  string
	unknownLaunch bool
	err           error
}

type operation struct {
	name, method string
	fixtureReads int
	run          func(context.Context) observation
}

func toolOperation(c *Client, name string, call ToolCall, validate func(ToolOutput) error) operation {
	return operation{name: name, method: call.method(), run: func(ctx context.Context) observation {
		out, counts, err := c.CallTool(ctx, call)
		if err == nil {
			err = validate(out)
		}
		return observation{Traffic: counts, err: err}
	}}
}

func jobOperation(c *Client, cfg options, start, inspect ToolCall) operation {
	return operation{name: "job_completion", method: start.method() + " + poll " + inspect.method(), run: func(ctx context.Context) observation {
		var connected atomic.Bool
		launchCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
			connected.Store(true)
		}})
		out, counts, err := c.CallTool(launchCtx, start)
		sample := observation{Traffic: counts, err: err}
		if err != nil {
			// Known pre-launch admission rejection (queue_full) never starts a process.
			if err == ErrToolFailure {
				var msg string
				if json.Unmarshal(out.Payload["error"], &msg) == nil && strings.HasPrefix(msg, "queue_full:") {
					sample.err = BenchmarkError("queue_full")
					return sample
				}
			}
			// The server can start a process and fail before recording its job ID.
			sample.unknownLaunch = connected.Load()
			return sample
		}
		id, ok := jobID(out.Payload)
		if !ok || c.token != "" && strings.Contains(id, c.token) || c.session != "" && strings.Contains(id, c.session) {
			sample.err, sample.unknownLaunch = ErrInvalidTool, true
			return sample
		}
		sample.pendingJobID = id
		inspect := inspect
		inspect.Args = map[string]any{"job_id": id, "tail_lines": 3}
		for attempt := 0; attempt < cfg.pollAttempts; attempt++ {
			if attempt > 0 {
				timer := time.NewTimer(cfg.pollInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					sample.err = requestError(ctx, "canceled")
					return sample
				case <-timer.C:
				}
			}
			if ctx.Err() != nil {
				sample.err = requestError(ctx, "canceled")
				return sample
			}
			began := time.Now()
			out, counts, err := c.CallTool(ctx, inspect)
			elapsed := time.Since(began)
			sample.add(counts)
			sample.polls += counts.Requests
			terminal := false
			if err == nil || err == ErrToolFailure && out.Payload != nil {
				var statusErr error
				terminal, statusErr = jobStatus(out.Payload, id)
				if err == nil {
					err = statusErr
				}
			}
			if terminal {
				sample.pendingJobID = ""
			}
			if err == nil {
				sample.pollOK = append(sample.pollOK, elapsed)
			}
			if err != nil || terminal {
				sample.err = err
				return sample
			}
		}
		sample.err = ErrPollsExhausted
		return sample
	}}
}

func (tools catalog) hasProperty(tool, name, kind string) bool {
	properties, _ := tools[tool].input["properties"].(map[string]any)
	property, _ := properties[name].(map[string]any)
	return property["type"] == kind
}

func (tools catalog) hasDispatcher(tool string) bool {
	return tools.hasProperty(tool, "name", "string") &&
		(tools.hasProperty(tool, "args", "object") || tools.hasProperty(tool, "args_json", "string"))
}

func chooseProfile(tools catalog, requested string) (string, error) {
	compact := tools.hasDispatcher("inspect")
	switch requested {
	case "auto":
		if tools.has("file_read") {
			return "direct", nil
		}
		if compact {
			return "compact", nil
		}
	case "direct":
		if tools.has("file_read") {
			return requested, nil
		}
	case "compact":
		if compact {
			return requested, nil
		}
	case "agy":
		if tools.hasProperty("read_file", "Path", "string") {
			return requested, nil
		}
	}
	return "", BenchmarkError("requested_read_profile_unavailable")
}

func makeToolCall(tools catalog, name, dispatcher string, args map[string]any) ToolCall {
	call := ToolCall{Name: name, Args: args}
	if !tools.has(name) && tools.hasDispatcher(dispatcher) {
		call.Via = dispatcher
		call.NativeArgs = tools.hasProperty(dispatcher, "args", "object")
	}
	return call
}

func prepareFixtures(ctx context.Context, c *Client, cfg options, tools catalog, profile string) (string, string, func(), error) {
	noop := func() {}
	if cfg.fixtureDir != "" {
		dir := filepath.Join(cfg.fixtureDir, FixtureDir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", noop, BenchmarkError("fixture_setup_failed")
		}
		cleanup := func() { _ = os.RemoveAll(dir) }
		if err := os.WriteFile(filepath.Join(dir, FirstFile), []byte(Marker+"\n"), 0o644); err != nil {
			cleanup()
			return "", "", noop, BenchmarkError("fixture_setup_failed")
		}
		if err := os.WriteFile(filepath.Join(dir, SecondFile), []byte(SecondMarker+"\n"), 0o644); err != nil {
			cleanup()
			return "", "", noop, BenchmarkError("fixture_setup_failed")
		}
		return path.Join(FixtureDir, FirstFile), path.Join(FixtureDir, SecondFile), cleanup, nil
	}
	if profile == "agy" || (!tools.has("file_write") && !tools.hasDispatcher("act")) {
		return FirstFile, SecondFile, noop, nil
	}
	probe := makeToolCall(tools, "file_read", "inspect", readArgs(FirstFile))
	if profile == "compact" {
		probe.Via = "inspect"
		probe.NativeArgs = tools.hasProperty("inspect", "args", "object")
	}
	if out, _, err := c.CallTool(ctx, probe); err == nil && validateRead(out, FirstFile, Marker, false) == nil {
		return FirstFile, SecondFile, noop, nil
	}
	f1 := path.Join(FixtureDir, FirstFile)
	f2 := path.Join(FixtureDir, SecondFile)
	w1 := makeToolCall(tools, "file_write", "act", map[string]any{"path": f1, "content": Marker + "\n"})
	w2 := makeToolCall(tools, "file_write", "act", map[string]any{"path": f2, "content": SecondMarker + "\n"})
	cleanup := func() {
		if !tools.has("shell_exec") && !tools.hasDispatcher("act") {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), c.timeout)
		defer cancel()
		rm := makeToolCall(tools, "shell_exec", "act", map[string]any{
			"command":     "rm -rf " + FixtureDir,
			"read_only":   false,
			"allow_gpu":   false,
			"timeout_sec": 2,
		})
		_, _, _ = c.CallTool(cleanCtx, rm)
	}
	if _, _, err := c.CallTool(ctx, w1); err != nil {
		return FirstFile, SecondFile, noop, nil
	}
	if _, _, err := c.CallTool(ctx, w2); err != nil {
		cleanup()
		return FirstFile, SecondFile, noop, nil
	}
	return f1, f2, cleanup, nil
}

func workload(c *Client, cfg options, tools catalog, profile, file1, file2 string) ([]operation, map[string]string, error) {
	makeCall := func(name, dispatcher string, args map[string]any) ToolCall {
		return makeToolCall(tools, name, dispatcher, args)
	}
	alias := profile == "agy"
	filename := file1
	read := makeCall("file_read", "inspect", readArgs(filename))
	if profile == "compact" {
		read.Via = "inspect"
		read.NativeArgs = tools.hasProperty("inspect", "args", "object")
	}
	if alias {
		filename = path.Join(cfg.agyWorkspace, file1)
		read = ToolCall{Name: "read_file", Args: map[string]any{"Path": filename, "StartLine": 1, "EndLine": 1}}
	}
	readOp := toolOperation(c, "read", read, func(out ToolOutput) error {
		return validateRead(out, filename, Marker, alias)
	})
	readOp.fixtureReads = 1
	operations := []operation{
		{name: "healthz", method: "GET /healthz", run: func(ctx context.Context) observation {
			counts, err := c.Health(ctx)
			return observation{Traffic: counts, err: err}
		}},
		{name: "tools_list", method: "POST tools/list", run: func(ctx context.Context) observation {
			_, counts, err := c.list(ctx, tools)
			return observation{Traffic: counts, err: err}
		}},
		readOp,
	}
	skipped := map[string]string{}
	search := makeCall("file_search", "inspect", map[string]any{"pattern": Marker, "path": file1, "regex": false, "max_results": 5})
	if tools.has(search.Name) || search.Via != "" {
		operations = append(operations, toolOperation(c, "search", search, func(out ToolOutput) error {
			return validateSearch(out, file1)
		}))
	} else if alias {
		skipped["search"] = "no supported search route advertised"
	} else {
		return operations, skipped, BenchmarkError("search_tool_unavailable")
	}
	nativeBatch := tools.hasProperty("batch_read", "calls", "array")
	if nativeBatch || tools.hasProperty("batch_read", "calls_json", "string") {
		calls := []map[string]any{
			{"name": "file_read", "args": readArgs(file1)},
			{"name": "file_read", "args": readArgs(file2)},
		}
		batch := ToolCall{Name: "batch_read", Args: map[string]any{"calls": calls}}
		if !nativeBatch {
			encoded, _ := json.Marshal(calls)
			batch.Args = map[string]any{"calls_json": string(encoded)}
		}
		batchOp := toolOperation(c, "batch_read", batch, func(out ToolOutput) error {
			return validateBatch(out, file1, file2)
		})
		batchOp.fixtureReads = 2
		operations = append(operations, batchOp)
	} else if tools.has("batch_read") {
		return operations, skipped, BenchmarkError("unsupported_batch_read_schema")
	} else {
		skipped["batch_read"] = "tool not advertised"
	}
	if cfg.shell {
		shell := makeCall("shell_exec", "act", map[string]any{
			"command": ShellCommand, "read_only": true, "allow_gpu": false, "timeout_sec": 2,
		})
		shellAlias := alias && tools.hasProperty("run_command", "CommandLine", "string")
		if shellAlias {
			shell = ToolCall{Name: "run_command", Args: map[string]any{
				"CommandLine": ShellCommand, "toolSummary": "Print benchmark marker", "WaitMsBeforeAsync": 1000, "IsDaemon": false,
			}}
		} else if !tools.has(shell.Name) && shell.Via == "" {
			return operations, skipped, BenchmarkError("shell_tool_unavailable")
		}
		operations = append(operations, toolOperation(c, "shell", shell, func(out ToolOutput) error { return validateShell(out, shellAlias) }))
	} else {
		skipped["shell"] = "enable with -shell on a sandbox-enabled harness"
	}
	if cfg.jobs {
		start := makeCall("job_start", "act", map[string]any{
			"command": JobCommand, "name": "harness-bench", "allow_gpu": false, "timeout_sec": 2,
		})
		inspect := makeCall("job_inspect", "inspect", nil)
		if (!tools.has(start.Name) && start.Via == "") || (!tools.has(inspect.Name) && inspect.Via == "") {
			return operations, skipped, BenchmarkError("job_tools_unavailable")
		}
		operations = append(operations, jobOperation(c, cfg, start, inspect))
	} else {
		skipped["job_completion"] = "enable with -jobs on a sandbox-enabled harness"
	}
	return operations, skipped, nil
}

func readArgs(file string) map[string]any {
	return map[string]any{"path": file, "start_line": 1, "max_lines": 1}
}
