// Package bench measures a local harness over MCP Streamable HTTP.
package bench

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	firstFile       = "harness-bench.txt"
	secondFile      = "harness-bench-second.txt"
	benchFixtureDir = ".bench_fixture"
	marker          = "harness_bench_ok"
	secondMark      = "harness_bench_second_ok"
	command    = "printf '%s\\n' " + marker
	jobCommand = "sleep 0.15; " + command

	maxResponse = 4 << 20
	maxPages    = 32
)

type object = map[string]json.RawMessage

type benchmarkError string

func (e benchmarkError) Error() string { return string(e) }

const (
	invalidRPC     benchmarkError = "invalid_json_rpc"
	rpcFailure     benchmarkError = "rpc_error"
	invalidResult  benchmarkError = "invalid_result"
	catalogChanged benchmarkError = "catalog_changed"
	invalidTool    benchmarkError = "invalid_tool_result"
	toolFailure    benchmarkError = "tool_failure"
	fixtureFailed  benchmarkError = "unexpected_fixture_result"
	tooLarge       benchmarkError = "response_too_large"
	pollsExhausted benchmarkError = "poll_limit_reached"
)

type options struct {
	endpoint     *url.URL
	tokenFile    string
	profile      string
	agyWorkspace string
	fixtureDir   string
	iterations   int
	concurrency  int
	timeout      time.Duration
	shell        bool
	jobs         bool
	pollAttempts int
	pollInterval time.Duration
	pid          int
}

func parseOptions(args []string, help io.Writer) (options, error) {
	var cfg options
	var endpoint string
	flags := flag.NewFlagSet("gemini-harness bench", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&endpoint, "url", "", "required local MCP URL, for example http://127.0.0.1:8765/mcp")
	flags.StringVar(&cfg.tokenFile, "token-file", "", "private regular file containing only the bearer token (alternative to GEMINI_HARNESS_BENCH_TOKEN)")
	flags.StringVar(&cfg.profile, "profile", "auto", "tool profile: auto, direct, compact, or agy")
	flags.StringVar(&cfg.agyWorkspace, "agy-workspace", "", "absolute server-side fixture directory for the agy read alias")
	flags.StringVar(&cfg.fixtureDir, "fixture-dir", "", "optional local workspace directory for temporary .bench_fixture/ files (auto-created and cleaned up on exit)")
	flags.IntVar(&cfg.iterations, "iterations", 10, "samples per operation per concurrency level")
	flags.IntVar(&cfg.concurrency, "concurrency", 4, "worker count for the concurrent pass (1 runs only sequential)")
	flags.DurationVar(&cfg.timeout, "timeout", 5*time.Second, "timeout per HTTP request including response parsing")
	flags.BoolVar(&cfg.shell, "shell", false, "include a fixed short command on a harness configured for sandboxed execution")
	flags.BoolVar(&cfg.jobs, "jobs", false, "include a fixed short detached job and poll for completion")
	flags.IntVar(&cfg.pollAttempts, "poll-attempts", 40, "maximum job status requests per sample")
	flags.DurationVar(&cfg.pollInterval, "poll-interval", 25*time.Millisecond, "delay between job status requests")
	flags.IntVar(&cfg.pid, "pid", 0, "local server PID for before/after Linux /proc snapshots")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(help)
			fmt.Fprintln(help, "Usage: gemini-harness bench -url http://127.0.0.1:8765/mcp [options]")
			flags.PrintDefaults()
			return cfg, flag.ErrHelp
		}
		return cfg, benchmarkError("invalid arguments (use -help)")
	}
	if flags.NArg() != 0 || cfg.iterations < 1 || cfg.iterations > 10000 || cfg.concurrency < 1 || cfg.concurrency > 256 ||
		cfg.timeout <= 0 || cfg.pollAttempts < 1 || cfg.pollAttempts > 1000 || cfg.pollInterval <= 0 || cfg.pid < 0 {
		return cfg, benchmarkError("invalid arguments (use -help)")
	}
	cfg.endpoint = localEndpoint(endpoint)
	if cfg.endpoint == nil {
		return cfg, benchmarkError("-url must be an explicit local HTTP(S) MCP URL without credentials, query, or fragment")
	}
	switch cfg.profile {
	case "auto", "direct", "compact":
	case "agy":
		if !path.IsAbs(cfg.agyWorkspace) || strings.ContainsAny(cfg.agyWorkspace, "\r\n\x00") {
			return cfg, benchmarkError("-profile agy requires an absolute -agy-workspace")
		}
	default:
		return cfg, benchmarkError("unknown tool profile")
	}
	if strings.ContainsAny(cfg.fixtureDir, "\r\n\x00") {
		return cfg, benchmarkError("invalid -fixture-dir")
	}
	return cfg, nil
}

func localEndpoint(address string) *url.URL {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.ForceQuery || strings.ContainsAny(address, "?#") {
		return nil
	}
	host := u.Hostname()
	if !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
		return nil
	}
	if u.Path == "" {
		u.Path = "/mcp"
	}
	return u
}

func bearerToken(filename string) (string, error) {
	token := os.Getenv("GEMINI_HARNESS_BENCH_TOKEN")
	if filename != "" {
		// Check before opening so an accidental FIFO cannot block the driver.
		info, err := os.Lstat(filename)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return "", benchmarkError("token file must be a private regular file")
		}
		file, err := os.Open(filename)
		if err != nil {
			return "", benchmarkError("could not open token file")
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0077 != 0 {
			return "", benchmarkError("token file changed before reading")
		}
		data, err := io.ReadAll(io.LimitReader(file, 4097))
		if err != nil || len(data) > 4096 {
			return "", benchmarkError("could not read token file")
		}
		token = string(data)
	}
	token = strings.TrimSpace(token)
	if filename != "" && token == "" {
		return "", benchmarkError("token file is empty")
	}
	for _, char := range token {
		if char <= ' ' || char > '~' {
			return "", benchmarkError("invalid bearer token")
		}
	}
	return token, nil
}

type traffic struct {
	Requests      int `json:"requests"`
	RequestBytes  int `json:"request_body_bytes"`
	ResponseBytes int `json:"response_body_bytes"`
	JSONBytes     int `json:"json_rpc_response_bytes"`
}

func (t *traffic) add(other traffic) {
	t.Requests += other.Requests
	t.RequestBytes += other.RequestBytes
	t.ResponseBytes += other.ResponseBytes
	t.JSONBytes += other.JSONBytes
}

type client struct {
	endpoint *url.URL
	http     *http.Client
	token    string
	timeout  time.Duration
	id       atomic.Uint64
	version  string
	session  string
}

func newClient(cfg options, token string) *client {
	dialer := &net.Dialer{KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DisableCompression:  true,
		MaxIdleConns:        cfg.concurrency,
		MaxIdleConnsPerHost: cfg.concurrency,
		IdleConnTimeout:     90 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if strings.EqualFold(host, "localhost") {
				address = net.JoinHostPort("127.0.0.1", port)
			}
			return dialer.DialContext(ctx, network, address)
		},
	}
	return &client{
		endpoint: cfg.endpoint, token: token, timeout: cfg.timeout,
		http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (c *client) request(ctx context.Context, method string, target *url.URL, body []byte, rpc bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, benchmarkError("invalid_request")
	}
	req.Header.Set("Accept-Encoding", "identity")
	if rpc {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		if c.version != "" {
			req.Header.Set("MCP-Protocol-Version", c.version)
		}
		if c.session != "" {
			req.Header.Set("Mcp-Session-Id", c.session)
		}
	} else {
		req.Header.Set("Accept", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, requestError(ctx, "transport_error")
	}
	return resp, nil
}

func requestError(ctx context.Context, fallback benchmarkError) error {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return benchmarkError("timeout")
	case context.Canceled:
		return benchmarkError("canceled")
	default:
		return fallback
	}
}

func readBody(ctx context.Context, body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxResponse+1))
	if len(data) > maxResponse {
		return data, tooLarge
	}
	if err != nil {
		return data, requestError(ctx, "response_read_error")
	}
	return data, nil
}

type statusError int

func (code statusError) Error() string { return "http_" + strconv.Itoa(int(code)) }

func jsonObject(raw []byte) (object, bool) {
	var result object
	err := json.Unmarshal(raw, &result)
	return result, err == nil && result != nil
}

func field[T any](o object, key string) (T, bool) {
	var value T
	raw := o[key]
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return value, false
	}
	err := json.Unmarshal(raw, &value)
	return value, err == nil
}

func parseRPC(data []byte, id uint64, allowNotification bool) (object, bool, error) {
	message, ok := jsonObject(data)
	version, _ := field[string](message, "jsonrpc")
	if !ok || version != "2.0" {
		return nil, false, invalidRPC
	}
	_, hasResult := message["result"]
	_, hasError := message["error"]
	_, hasMethod := message["method"]
	if _, hasID := message["id"]; !hasID && allowNotification {
		method, _ := field[string](message, "method")
		if method != "" && !hasResult && !hasError {
			return nil, false, nil
		}
	}
	responseID, validID := field[uint64](message, "id")
	if !validID || responseID != id || hasResult == hasError || hasMethod {
		return nil, false, invalidRPC
	}
	if hasError {
		rpcError, valid := jsonObject(message["error"])
		_, hasCode := field[int](rpcError, "code")
		_, hasMessage := field[string](rpcError, "message")
		if !valid || !hasCode || !hasMessage {
			return nil, false, invalidRPC
		}
		return nil, true, rpcFailure
	}
	result, valid := jsonObject(message["result"])
	if !valid {
		return nil, true, invalidResult
	}
	return result, true, nil
}

func readSSE(ctx context.Context, body io.Reader, id uint64) (object, int, int, error) {
	limited := &io.LimitedReader{R: body, N: maxResponse + 1}
	reader := bufio.NewReader(limited)
	readBytes := func() int { return maxResponse + 1 - int(limited.N) }
	var data []byte
	var consumed int
	for {
		line, err := reader.ReadString('\n')
		consumed += len(line)
		if consumed > maxResponse {
			return nil, readBytes(), 0, tooLarge
		}
		if err != nil {
			return nil, readBytes(), 0, requestError(ctx, invalidRPC)
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" {
			payload := bytes.TrimSpace(data)
			if len(payload) == 0 {
				data = data[:0]
				continue
			}
			result, matched, err := parseRPC(payload, id, true)
			if matched || err != nil {
				// Count the reassembled data without the SSE delimiters.
				return result, readBytes(), len(data) - 1, err
			}
			data = data[:0]
			continue
		}
		key, value, _ := strings.Cut(line, ":")
		if key == "data" {
			data = append(data, strings.TrimPrefix(value, " ")...)
			data = append(data, '\n')
		}
	}
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

func (c *client) rpc(parent context.Context, method string, params any) (object, traffic, error) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	request := rpcRequest{Version: "2.0", Method: method, Params: params}
	if method != "notifications/initialized" {
		request.ID = c.id.Add(1)
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, traffic{}, benchmarkError("invalid_request")
	}
	counts := traffic{Requests: 1, RequestBytes: len(body)}
	resp, err := c.request(ctx, http.MethodPost, c.endpoint, body, true)
	if err != nil {
		return nil, counts, err
	}
	defer resp.Body.Close()
	if request.ID == 0 {
		if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
			return nil, counts, statusError(resp.StatusCode)
		}
		data, err := readBody(ctx, resp.Body)
		counts.ResponseBytes = len(data)
		if err == nil && len(data) != 0 {
			err = invalidRPC
		}
		return nil, counts, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, counts, statusError(resp.StatusCode)
	}
	if values := resp.Header.Values("Mcp-Session-Id"); len(values) != 0 {
		session := values[0]
		if len(values) != 1 || session == "" || strings.IndexFunc(session, func(r rune) bool { return r < '!' || r > '~' }) >= 0 ||
			(method != "initialize" && session != c.session) {
			return nil, counts, invalidRPC
		}
		if method == "initialize" {
			c.session = session
		}
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		data, err := readBody(ctx, resp.Body)
		counts.ResponseBytes = len(data)
		if err != nil {
			return nil, counts, err
		}
		counts.JSONBytes = len(data)
		result, _, err := parseRPC(data, request.ID, false)
		return result, counts, err
	case "text/event-stream":
		result, consumed, size, err := readSSE(ctx, resp.Body, request.ID)
		counts.ResponseBytes, counts.JSONBytes = consumed, size
		return result, counts, err
	default:
		return nil, counts, benchmarkError("unexpected_content_type")
	}
}

func (c *client) initialize(ctx context.Context) (traffic, error) {
	result, counts, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "harness-bench", "version": "1.0.0"},
	})
	if err != nil {
		return counts, err
	}
	version, _ := field[string](result, "protocolVersion")
	switch version {
	case "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05":
	default:
		return counts, benchmarkError("unsupported_protocol_version")
	}
	capabilities, ok := field[object](result, "capabilities")
	_, hasTools := field[object](capabilities, "tools")
	info, hasInfo := field[object](result, "serverInfo")
	name, _ := field[string](info, "name")
	serverVersion, _ := field[string](info, "version")
	if !ok || !hasTools || !hasInfo || name == "" || serverVersion == "" {
		return counts, invalidResult
	}
	c.version = version
	_, initialized, err := c.rpc(ctx, "notifications/initialized", nil)
	counts.add(initialized)
	return counts, err
}

func (c *client) health(parent context.Context) (traffic, error) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	target := *c.endpoint
	target.Path, target.RawPath = "/healthz", ""
	counts := traffic{Requests: 1}
	resp, err := c.request(ctx, http.MethodGet, &target, nil, false)
	if err != nil {
		return counts, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return counts, statusError(resp.StatusCode)
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		return counts, benchmarkError("unexpected_content_type")
	}
	data, err := readBody(ctx, resp.Body)
	counts.ResponseBytes = len(data)
	if err != nil {
		return counts, err
	}
	payload, valid := jsonObject(data)
	status, hasStatus := field[string](payload, "status")
	ok, hasOK := field[bool](payload, "ok")
	if !valid || (!hasStatus && !hasOK) {
		return counts, invalidResult
	}
	if _, present := payload["status"]; present && (!hasStatus || status != "ok") {
		return counts, benchmarkError("unhealthy")
	}
	if _, present := payload["ok"]; present && (!hasOK || !ok) {
		return counts, benchmarkError("unhealthy")
	}
	return counts, nil
}

type catalogEntry struct {
	declaration json.RawMessage
	input       map[string]any
	fingerprint [sha256.Size]byte
}

type catalog map[string]catalogEntry

func decodeSchema(raw json.RawMessage) (map[string]any, bool) {
	var schema map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err := decoder.Decode(&schema)
	return schema, err == nil && schema != nil
}

func (c *client) list(ctx context.Context, expected catalog) (catalog, traffic, error) {
	var counts traffic
	tools := catalog{}
	seen := map[string]bool{}
	var cursor string
	for page := 0; page < maxPages; page++ {
		params := map[string]string{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, sample, err := c.rpc(ctx, "tools/list", params)
		counts.add(sample)
		if err != nil {
			return nil, counts, err
		}
		items, ok := field[[]json.RawMessage](result, "tools")
		if !ok {
			return nil, counts, invalidResult
		}
		for _, raw := range items {
			tool, ok := jsonObject(raw)
			name, _ := field[string](tool, "name")
			input, hasInput := decodeSchema(tool["inputSchema"])
			if !ok || name == "" || !hasInput || input["type"] != "object" || tools.has(name) {
				return nil, counts, invalidResult
			}
			var output map[string]any
			if raw, present := tool["outputSchema"]; present {
				output, ok = decodeSchema(raw)
				if !ok {
					return nil, counts, invalidResult
				}
			}
			// Marshal orders object keys consistently while preserving schema values.
			canonical, err := json.Marshal([2]map[string]any{input, output})
			if err != nil {
				return nil, counts, invalidResult
			}
			fingerprint := sha256.Sum256(canonical)
			if expected != nil {
				if entry, found := expected[name]; !found || entry.fingerprint != fingerprint {
					return nil, counts, catalogChanged
				}
				tools[name] = catalogEntry{}
			} else {
				tools[name] = catalogEntry{declaration: raw, input: input, fingerprint: fingerprint}
			}
		}
		if _, present := result["nextCursor"]; !present {
			if expected != nil && len(tools) != len(expected) {
				return nil, counts, catalogChanged
			}
			return tools, counts, nil
		}
		cursor, ok = field[string](result, "nextCursor")
		if !ok || cursor == "" || seen[cursor] {
			return nil, counts, invalidResult
		}
		seen[cursor] = true
	}
	return nil, counts, benchmarkError("catalog_page_limit_reached")
}

func (tools catalog) has(name string) bool {
	_, found := tools[name]
	return found
}

type toolCall struct {
	name, via  string
	args       map[string]any
	nativeArgs bool
}

func (call toolCall) method() string {
	if call.via != "" {
		return "POST tools/call " + call.via + " -> " + call.name
	}
	return "POST tools/call " + call.name
}

type toolOutput struct {
	payload object
	text    string
}

func validateOK(payload object) error {
	if _, present := payload["ok"]; present {
		ok, valid := field[bool](payload, "ok")
		if !valid {
			return invalidTool
		}
		if !ok {
			return toolFailure
		}
	}
	if raw := payload["error"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		message, valid := field[string](payload, "error")
		if !valid {
			return invalidTool
		}
		if message != "" {
			return toolFailure
		}
	}
	return nil
}

func decodeTool(result object) (toolOutput, error) {
	if _, present := result["isError"]; present {
		failed, valid := field[bool](result, "isError")
		if !valid {
			return toolOutput{}, invalidTool
		}
		if failed {
			return toolOutput{}, toolFailure
		}
	}
	var texts []string
	if _, present := result["content"]; present {
		blocks, valid := field[[]object](result, "content")
		if !valid {
			return toolOutput{}, invalidTool
		}
		for _, block := range blocks {
			kind, _ := field[string](block, "type")
			if kind == "" {
				return toolOutput{}, invalidTool
			}
			if kind == "text" {
				text, valid := field[string](block, "text")
				if !valid {
					return toolOutput{}, invalidTool
				}
				texts = append(texts, text)
			}
		}
	}
	if _, present := result["structuredContent"]; present {
		payload, valid := field[object](result, "structuredContent")
		if !valid {
			return toolOutput{}, invalidTool
		}
		return toolOutput{payload: payload}, validateOK(payload)
	}
	if len(texts) == 0 {
		return toolOutput{}, invalidTool
	}
	if len(texts) == 1 {
		if payload, valid := jsonObject([]byte(texts[0])); valid {
			return toolOutput{payload: payload}, validateOK(payload)
		}
	}
	return toolOutput{text: strings.Join(texts, "\n")}, nil
}

func (c *client) call(ctx context.Context, call toolCall) (toolOutput, traffic, error) {
	name, args := call.name, call.args
	if call.via != "" {
		name, args = call.via, map[string]any{"name": call.name}
		if call.args != nil {
			if call.nativeArgs {
				args["args"] = call.args
			} else {
				encoded, err := json.Marshal(call.args)
				if err != nil {
					return toolOutput{}, traffic{}, benchmarkError("invalid_request")
				}
				args["args_json"] = string(encoded)
			}
		}
	}
	result, counts, err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return toolOutput{}, counts, err
	}
	out, err := decodeTool(result)
	return out, counts, err
}

func validateRead(out toolOutput, file, match string, alias bool) error {
	content, _ := field[string](out.payload, "content")
	reported, _ := field[string](out.payload, "path")
	if alias && out.payload == nil {
		content = out.text
	}
	if reported != file && !(alias && (reported == "" || reported == firstFile || reported == path.Base(file))) {
		return fixtureFailed
	}
	line := strings.TrimRight(content, "\r\n")
	if line != match && line != "1: "+match {
		return fixtureFailed
	}
	return nil
}

func validateSearch(out toolOutput, expectedFile string) error {
	count, valid := field[int](out.payload, "count")
	matches, ok := field[[]object](out.payload, "matches")
	if !valid || !ok || count != 1 || len(matches) != 1 {
		return fixtureFailed
	}
	file, _ := field[string](matches[0], "path")
	line, _ := field[int](matches[0], "line")
	text, _ := field[string](matches[0], "text")
	if file != expectedFile || line != 1 || text != marker {
		return fixtureFailed
	}
	return nil
}

func validateShell(out toolOutput, alias bool) error {
	if alias && out.payload == nil && strings.TrimSpace(out.text) == marker {
		return nil
	}
	exit, validExit := field[int](out.payload, "exit_code")
	stdout, _ := field[string](out.payload, "stdout")
	for _, flag := range []string{"timed_out", "canceled"} {
		if _, present := out.payload[flag]; present {
			failed, valid := field[bool](out.payload, flag)
			if !valid || failed {
				return toolFailure
			}
		}
	}
	if !validExit || exit != 0 || strings.TrimSpace(stdout) != marker {
		return fixtureFailed
	}
	return nil
}

func validateBatch(out toolOutput, file1, file2 string) error {
	items, ok := field[[]object](out.payload, "results")
	if !ok || len(items) != 2 {
		return fixtureFailed
	}
	fixtures := []struct{ file, marker string }{{file1, marker}, {file2, secondMark}}
	for i, fixture := range fixtures {
		item := items[i]
		if err := validateOK(item); err != nil {
			return err
		}
		name, _ := field[string](item, "name")
		ok, _ := field[bool](item, "ok")
		result, _ := field[object](item, "result")
		if name != "file_read" || !ok {
			return invalidTool
		}
		if err := validateOK(result); err != nil {
			return err
		}
		if err := validateRead(toolOutput{payload: result}, fixture.file, fixture.marker, false); err != nil {
			return err
		}
	}
	return nil
}

func jobID(payload object) (string, bool) {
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

func jobStatus(payload object, expectedID string) (bool, error) {
	id, ok := jobID(payload)
	status, _ := field[string](payload, "status")
	if !ok || id != expectedID {
		return false, invalidTool
	}
	switch status {
	case "running", "queued", "pending", "starting":
		return false, nil
	case "completed", "succeeded":
		exit, ok := field[int](payload, "exit_code")
		tail, _ := field[string](payload, "tail")
		if !ok || exit != 0 || strings.TrimSpace(tail) != marker {
			return true, fixtureFailed
		}
		return true, nil
	case "failed", "killed", "canceled", "cancelled", "timed_out", "stopped", "interrupted":
		return true, toolFailure
	default:
		return false, invalidTool
	}
}

type observation struct {
	traffic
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

func toolOperation(c *client, name string, call toolCall, validate func(toolOutput) error) operation {
	return operation{name: name, method: call.method(), run: func(ctx context.Context) observation {
		out, counts, err := c.call(ctx, call)
		if err == nil {
			err = validate(out)
		}
		return observation{traffic: counts, err: err}
	}}
}

func jobOperation(c *client, cfg options, start, inspect toolCall) operation {
	return operation{name: "job_completion", method: start.method() + " + poll " + inspect.method(), run: func(ctx context.Context) observation {
		var connected atomic.Bool
		launchCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
			connected.Store(true)
		}})
		out, counts, err := c.call(launchCtx, start)
		sample := observation{traffic: counts, err: err}
		if err != nil {
			// Known pre-launch admission rejection (queue_full) never starts a process.
			if err == toolFailure {
				var msg string
				if json.Unmarshal(out.payload["error"], &msg) == nil && strings.HasPrefix(msg, "queue_full:") {
					sample.err = benchmarkError("queue_full")
					return sample
				}
			}
			// The server can start a process and fail before recording its job ID.
			sample.unknownLaunch = connected.Load()
			return sample
		}
		id, ok := jobID(out.payload)
		if !ok || c.token != "" && strings.Contains(id, c.token) || c.session != "" && strings.Contains(id, c.session) {
			sample.err, sample.unknownLaunch = invalidTool, true
			return sample
		}
		sample.pendingJobID = id
		inspect := inspect
		inspect.args = map[string]any{"job_id": id, "tail_lines": 3}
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
			out, counts, err := c.call(ctx, inspect)
			elapsed := time.Since(began)
			sample.add(counts)
			sample.polls += counts.Requests
			terminal := false
			if err == nil || err == toolFailure && out.payload != nil {
				var statusErr error
				terminal, statusErr = jobStatus(out.payload, id)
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
		sample.err = pollsExhausted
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
	return "", benchmarkError("requested_read_profile_unavailable")
}

func makeToolCall(tools catalog, name, dispatcher string, args map[string]any) toolCall {
	call := toolCall{name: name, args: args}
	if !tools.has(name) && tools.hasDispatcher(dispatcher) {
		call.via = dispatcher
		call.nativeArgs = tools.hasProperty(dispatcher, "args", "object")
	}
	return call
}

func prepareFixtures(ctx context.Context, c *client, cfg options, tools catalog, profile string) (string, string, func(), error) {
	noop := func() {}
	if cfg.fixtureDir != "" {
		dir := filepath.Join(cfg.fixtureDir, benchFixtureDir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", noop, benchmarkError("fixture_setup_failed")
		}
		cleanup := func() { _ = os.RemoveAll(dir) }
		if err := os.WriteFile(filepath.Join(dir, firstFile), []byte(marker+"\n"), 0o644); err != nil {
			cleanup()
			return "", "", noop, benchmarkError("fixture_setup_failed")
		}
		if err := os.WriteFile(filepath.Join(dir, secondFile), []byte(secondMark+"\n"), 0o644); err != nil {
			cleanup()
			return "", "", noop, benchmarkError("fixture_setup_failed")
		}
		return path.Join(benchFixtureDir, firstFile), path.Join(benchFixtureDir, secondFile), cleanup, nil
	}
	if profile == "agy" || (!tools.has("file_write") && !tools.hasDispatcher("act")) {
		return firstFile, secondFile, noop, nil
	}
	probe := makeToolCall(tools, "file_read", "inspect", readArgs(firstFile))
	if profile == "compact" {
		probe.via = "inspect"
		probe.nativeArgs = tools.hasProperty("inspect", "args", "object")
	}
	if out, _, err := c.call(ctx, probe); err == nil && validateRead(out, firstFile, marker, false) == nil {
		return firstFile, secondFile, noop, nil
	}
	f1 := path.Join(benchFixtureDir, firstFile)
	f2 := path.Join(benchFixtureDir, secondFile)
	w1 := makeToolCall(tools, "file_write", "act", map[string]any{"path": f1, "content": marker + "\n"})
	w2 := makeToolCall(tools, "file_write", "act", map[string]any{"path": f2, "content": secondMark + "\n"})
	if _, _, err := c.call(ctx, w1); err != nil {
		return firstFile, secondFile, noop, nil
	}
	if _, _, err := c.call(ctx, w2); err != nil {
		return firstFile, secondFile, noop, nil
	}
	cleanup := func() {
		if !tools.has("shell_exec") && !tools.hasDispatcher("act") {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), c.timeout)
		defer cancel()
		rm := makeToolCall(tools, "shell_exec", "act", map[string]any{
			"command":     "rm -rf " + benchFixtureDir,
			"read_only":   false,
			"allow_gpu":   false,
			"timeout_sec": 2,
		})
		_, _, _ = c.call(cleanCtx, rm)
	}
	return f1, f2, cleanup, nil
}

func workload(c *client, cfg options, tools catalog, profile, file1, file2 string) ([]operation, map[string]string, error) {
	makeCall := func(name, dispatcher string, args map[string]any) toolCall {
		return makeToolCall(tools, name, dispatcher, args)
	}
	alias := profile == "agy"
	filename := file1
	read := makeCall("file_read", "inspect", readArgs(filename))
	if profile == "compact" {
		read.via = "inspect"
		read.nativeArgs = tools.hasProperty("inspect", "args", "object")
	}
	if alias {
		filename = path.Join(cfg.agyWorkspace, file1)
		read = toolCall{name: "read_file", args: map[string]any{"Path": filename, "StartLine": 1, "EndLine": 1}}
	}
	readOp := toolOperation(c, "read", read, func(out toolOutput) error {
		return validateRead(out, filename, marker, alias)
	})
	readOp.fixtureReads = 1
	operations := []operation{
		{name: "healthz", method: "GET /healthz", run: func(ctx context.Context) observation {
			counts, err := c.health(ctx)
			return observation{traffic: counts, err: err}
		}},
		{name: "tools_list", method: "POST tools/list", run: func(ctx context.Context) observation {
			_, counts, err := c.list(ctx, tools)
			return observation{traffic: counts, err: err}
		}},
		readOp,
	}
	skipped := map[string]string{}
	search := makeCall("file_search", "inspect", map[string]any{"pattern": marker, "path": file1, "regex": false, "max_results": 5})
	if tools.has(search.name) || search.via != "" {
		operations = append(operations, toolOperation(c, "search", search, func(out toolOutput) error {
			return validateSearch(out, file1)
		}))
	} else if alias {
		skipped["search"] = "no supported search route advertised"
	} else {
		return operations, skipped, benchmarkError("search_tool_unavailable")
	}
	nativeBatch := tools.hasProperty("batch_read", "calls", "array")
	if nativeBatch || tools.hasProperty("batch_read", "calls_json", "string") {
		calls := []map[string]any{
			{"name": "file_read", "args": readArgs(file1)},
			{"name": "file_read", "args": readArgs(file2)},
		}
		batch := toolCall{name: "batch_read", args: map[string]any{"calls": calls}}
		if !nativeBatch {
			encoded, _ := json.Marshal(calls)
			batch.args = map[string]any{"calls_json": string(encoded)}
		}
		batchOp := toolOperation(c, "batch_read", batch, func(out toolOutput) error {
			return validateBatch(out, file1, file2)
		})
		batchOp.fixtureReads = 2
		operations = append(operations, batchOp)
	} else if tools.has("batch_read") {
		return operations, skipped, benchmarkError("unsupported_batch_read_schema")
	} else {
		skipped["batch_read"] = "tool not advertised"
	}
	if cfg.shell {
		shell := makeCall("shell_exec", "act", map[string]any{
			"command": command, "read_only": true, "allow_gpu": false, "timeout_sec": 2,
		})
		shellAlias := alias && tools.hasProperty("run_command", "CommandLine", "string")
		if shellAlias {
			shell = toolCall{name: "run_command", args: map[string]any{
				"CommandLine": command, "toolSummary": "Print benchmark marker", "WaitMsBeforeAsync": 1000, "IsDaemon": false,
			}}
		} else if !tools.has(shell.name) && shell.via == "" {
			return operations, skipped, benchmarkError("shell_tool_unavailable")
		}
		operations = append(operations, toolOperation(c, "shell", shell, func(out toolOutput) error { return validateShell(out, shellAlias) }))
	} else {
		skipped["shell"] = "enable with -shell on a sandbox-enabled harness"
	}
	if cfg.jobs {
		start := makeCall("job_start", "act", map[string]any{
			"command": jobCommand, "name": "harness-bench", "allow_gpu": false, "timeout_sec": 2,
		})
		inspect := makeCall("job_inspect", "inspect", nil)
		if (!tools.has(start.name) && start.via == "") || (!tools.has(inspect.name) && inspect.via == "") {
			return operations, skipped, benchmarkError("job_tools_unavailable")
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

type latency struct {
	P50 *float64 `json:"p50_ms"`
	P95 *float64 `json:"p95_ms"`
}

func percentiles(times []time.Duration) latency {
	if len(times) == 0 {
		return latency{}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	p50 := milliseconds(times[(50*len(times)+99)/100-1])
	p95 := milliseconds(times[(95*len(times)+99)/100-1])
	return latency{P50: &p50, P95: &p95}
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

type row struct {
	Operation       string         `json:"operation"`
	Method          string         `json:"method"`
	Workers         int            `json:"workers"`
	Samples         int            `json:"samples"`
	Attempted       int            `json:"attempted_samples"`
	Unstarted       int            `json:"unstarted_samples"`
	Successes       int            `json:"successes"`
	Errors          map[string]int `json:"errors"`
	Latency         latency        `json:"successful_sample_latency"`
	WallMS          float64        `json:"wall_ms"`
	Throughput      float64        `json:"successful_samples_per_sec"`
	Traffic         traffic        `json:"http"`
	FixtureReads    int            `json:"fixture_reads_per_sample,omitempty"`
	Polls           int            `json:"poll_requests,omitempty"`
	PollSuccess     int            `json:"successful_polls,omitempty"`
	PollLatency     *latency       `json:"successful_poll_latency,omitempty"`
	PendingJobIDs   []string       `json:"jobs_without_observed_terminal_status,omitempty"`
	UnknownLaunches int            `json:"unknown_job_launches,omitempty"`
}

func measure(ctx context.Context, op operation, n, workers int) row {
	type sample struct {
		observation
		elapsed   time.Duration
		attempted bool
	}
	results := make([]sample, n)
	var next atomic.Int32
	var running sync.WaitGroup
	began := time.Now()
	for worker := 0; worker < workers && worker < n; worker++ {
		running.Add(1)
		go func() {
			defer running.Done()
			for {
				index := int(next.Add(1)) - 1
				if index >= n || ctx.Err() != nil {
					return
				}
				start := time.Now()
				result := op.run(ctx)
				results[index] = sample{result, time.Since(start), true}
			}
		}()
	}
	running.Wait()
	wall := time.Since(began)
	if workers > n {
		workers = n
	}
	result := row{Operation: op.name, Method: op.method, Workers: workers, Samples: n, Errors: map[string]int{}, WallMS: milliseconds(wall), FixtureReads: op.fixtureReads}
	var successful, pollOK []time.Duration
	for _, sample := range results {
		if !sample.attempted {
			result.Unstarted++
			continue
		}
		result.Attempted++
		result.Traffic.add(sample.traffic)
		result.Polls += sample.polls
		pollOK = append(pollOK, sample.pollOK...)
		if sample.pendingJobID != "" {
			result.PendingJobIDs = append(result.PendingJobIDs, sample.pendingJobID)
		}
		if sample.unknownLaunch {
			result.UnknownLaunches++
		}
		if sample.err != nil {
			result.Errors[sample.err.Error()]++
			continue
		}
		result.Successes++
		successful = append(successful, sample.elapsed)
	}
	result.Latency = percentiles(successful)
	if wall > 0 {
		result.Throughput = float64(result.Successes) / wall.Seconds()
	}
	if result.Polls > 0 {
		result.PollSuccess = len(pollOK)
		pollLatency := percentiles(pollOK)
		result.PollLatency = &pollLatency
	}
	return result
}

type processSnapshot struct {
	RSSKiB    uint64 `json:"rss_kib"`
	Threads   uint64 `json:"threads"`
	UserTicks uint64 `json:"user_cpu_ticks"`
	SysTicks  uint64 `json:"system_cpu_ticks"`
	StartTick uint64 `json:"start_tick_since_boot"`
}

type processReport struct {
	PID    int              `json:"pid"`
	Before *processSnapshot `json:"before,omitempty"`
	After  *processSnapshot `json:"after,omitempty"`
	Error  string           `json:"error,omitempty"`
}

func snapshot(pid int) (*processSnapshot, error) {
	prefix := "/proc/" + strconv.Itoa(pid) + "/"
	stat, err := os.ReadFile(prefix + "stat")
	if err != nil {
		return nil, benchmarkError("proc_stat_unavailable")
	}
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return nil, benchmarkError("invalid_proc_stat")
	}
	values := strings.Fields(string(stat[end+1:]))
	if len(values) < 20 {
		return nil, benchmarkError("invalid_proc_stat")
	}
	result := &processSnapshot{}
	user, errUser := strconv.ParseUint(values[11], 10, 64)
	system, errSystem := strconv.ParseUint(values[12], 10, 64)
	start, errStart := strconv.ParseUint(values[19], 10, 64)
	if errUser != nil || errSystem != nil || errStart != nil {
		return nil, benchmarkError("invalid_proc_stat")
	}
	result.UserTicks, result.SysTicks, result.StartTick = user, system, start
	status, err := os.ReadFile(prefix + "status")
	if err != nil {
		return nil, benchmarkError("proc_status_unavailable")
	}
	var rssOK, threadsOK bool
	for _, line := range strings.Split(string(status), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 3 && parts[0] == "VmRSS:" && parts[2] == "kB" {
			result.RSSKiB, err = strconv.ParseUint(parts[1], 10, 64)
			rssOK = err == nil
		}
		if len(parts) == 2 && parts[0] == "Threads:" {
			result.Threads, err = strconv.ParseUint(parts[1], 10, 64)
			threadsOK = err == nil
		}
	}
	if !rssOK || !threadsOK {
		return nil, benchmarkError("incomplete_proc_status")
	}
	return result, nil
}

type schemaReport struct {
	Tools      int            `json:"tool_count"`
	HTTP       traffic        `json:"discovery_http"`
	EstTokens  float64        `json:"estimated_json_rpc_tokens"`
	AliasBytes map[string]int `json:"agy_declaration_bytes,omitempty"`
}

type report struct {
	Protocol    string            `json:"protocol_version,omitempty"`
	Profile     string            `json:"profile,omitempty"`
	Initialize  traffic           `json:"initialize_http"`
	Schema      *schemaReport     `json:"schema,omitempty"`
	StartupStep string            `json:"startup_step,omitempty"`
	StartupErr  string            `json:"startup_error,omitempty"`
	Skipped     map[string]string `json:"skipped,omitempty"`
	Rows        []row             `json:"benchmarks"`
	Process     *processReport    `json:"process,omitempty"`
	Method      string            `json:"method"`
	TokenMethod string            `json:"token_estimate_method"`
	Timeout     string            `json:"per_request_timeout"`
	MaxPolls    int               `json:"max_polls_per_job,omitempty"`
	PollDelay   string            `json:"poll_interval,omitempty"`
}

func benchmark(ctx context.Context, c *client, cfg options) (r report, failed bool) {
	r = report{
		Rows:        []row{},
		Method:      "Local HTTP with connection reuse, sequential then concurrent per operation. Latency uses nearest rank over successful samples. Throughput is successful samples divided by phase wall time. Response body bytes count bytes read, including partial reads and SSE buffering, excluding HTTP headers and HTTP framing. Bodies rejected before reading contribute zero bytes.",
		TokenMethod: "Discovery JSON-RPC response bytes divided by four, excluding SSE framing and notifications. Alias declarations, when advertised, are compact MCP JSON bytes. Model call accuracy is unmeasured.",
		Timeout:     cfg.timeout.String(),
	}
	if cfg.jobs {
		r.MaxPolls, r.PollDelay = cfg.pollAttempts, cfg.pollInterval.String()
	}
	if cfg.pid != 0 {
		proc := &processReport{PID: cfg.pid}
		r.Process = proc
		var err error
		proc.Before, err = snapshot(cfg.pid)
		if err != nil {
			proc.Error, failed = err.Error(), true
		}
		defer func() {
			proc.After, err = snapshot(cfg.pid)
			if err != nil {
				proc.Error, failed = err.Error(), true
			} else if proc.Before != nil && proc.After.StartTick != proc.Before.StartTick {
				proc.Error, failed = "pid_changed_during_benchmark", true
			}
		}()
	}
	counts, err := c.initialize(ctx)
	r.Initialize = counts
	if err != nil {
		r.StartupStep, r.StartupErr = "initialize", err.Error()
		return r, true
	}
	r.Protocol = c.version
	tools, counts, err := c.list(ctx, nil)
	if err != nil {
		r.StartupStep, r.StartupErr = "tools/list", err.Error()
		return r, true
	}
	r.Schema = &schemaReport{Tools: len(tools), HTTP: counts, EstTokens: float64(counts.JSONBytes) / 4}
	for _, name := range []string{"read_file", "run_command"} {
		if tools.has(name) {
			var compact bytes.Buffer
			if json.Compact(&compact, tools[name].declaration) == nil {
				if r.Schema.AliasBytes == nil {
					r.Schema.AliasBytes = map[string]int{}
				}
				r.Schema.AliasBytes[name] = compact.Len()
			}
		}
	}
	profile, err := chooseProfile(tools, cfg.profile)
	if err != nil {
		r.StartupStep, r.StartupErr = "tool_profile", err.Error()
		return r, true
	}
	r.Profile = profile
	file1, file2, cleanup, err := prepareFixtures(ctx, c, cfg, tools, profile)
	defer cleanup()
	if err != nil {
		r.StartupStep, r.StartupErr = "fixtures", err.Error()
		return r, true
	}
	ops, skipped, err := workload(c, cfg, tools, profile, file1, file2)
	r.Skipped = skipped
	if err != nil {
		r.StartupStep, r.StartupErr, failed = "workload", err.Error(), true
	}
	for _, op := range ops {
		workers := []int{1}
		if cfg.concurrency > 1 && cfg.iterations > 1 {
			workers = append(workers, cfg.concurrency)
		}
		for _, n := range workers {
			result := measure(ctx, op, cfg.iterations, n)
			failed = failed || result.Successes != result.Samples
			r.Rows = append(r.Rows, result)
		}
	}
	return r, failed
}

func run(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	cfg, err := parseOptions(args, output)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	token, err := bearerToken(cfg.tokenFile)
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	c := newClient(cfg, token)
	defer c.http.CloseIdleConnections()
	r, failed := benchmark(ctx, c, cfg)
	enc := json.NewEncoder(output)
	enc.SetIndent("", "  ")
	if enc.Encode(r) != nil {
		fmt.Fprintln(diagnostics, "could not write benchmark report")
		return 1
	}
	if failed {
		return 1
	}
	return 0
}

// Run executes the benchmark CLI with the given arguments.
func Run(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	return run(ctx, args, output, diagnostics)
}
