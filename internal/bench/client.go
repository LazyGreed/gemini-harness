package bench

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxResponse = 4 << 20
	maxPages    = 32
)

// BenchmarkError identifies a categorized benchmark failure.
type BenchmarkError string

// Error implements error.
func (e BenchmarkError) Error() string { return string(e) }

const (
	ErrInvalidRPC     BenchmarkError = "invalid_json_rpc"
	ErrRPCFailure     BenchmarkError = "rpc_error"
	ErrInvalidResult  BenchmarkError = "invalid_result"
	ErrCatalogChanged BenchmarkError = "catalog_changed"
	ErrInvalidTool    BenchmarkError = "invalid_tool_result"
	ErrToolFailure    BenchmarkError = "tool_failure"
	ErrFixtureFailed  BenchmarkError = "unexpected_fixture_result"
	ErrTooLarge       BenchmarkError = "response_too_large"
	ErrPollsExhausted BenchmarkError = "poll_limit_reached"
)

// StatusError represents an unexpected HTTP status code from the benchmark target.
type StatusError int

// Error implements error.
func (code StatusError) Error() string { return "http_" + strconv.Itoa(int(code)) }

// Traffic tracks HTTP request and payload byte counts.
type Traffic struct {
	Requests      int `json:"requests"`
	RequestBytes  int `json:"request_body_bytes"`
	ResponseBytes int `json:"response_body_bytes"`
	JSONBytes     int `json:"json_rpc_response_bytes"`
}

func (t *Traffic) add(other Traffic) {
	t.Requests += other.Requests
	t.RequestBytes += other.RequestBytes
	t.ResponseBytes += other.ResponseBytes
	t.JSONBytes += other.JSONBytes
}

type jsonObj = map[string]json.RawMessage

// Client speaks MCP Streamable HTTP against a validated local endpoint.
type Client struct {
	endpoint *url.URL
	http     *http.Client
	token    string
	timeout  time.Duration
	id       atomic.Uint64
	version  string
	session  string
}

// NewClient constructs an HTTP/MCP benchmark client targeting endpoint.
func NewClient(endpoint *url.URL, token string, timeout time.Duration, concurrency int) *Client {
	if concurrency < 1 {
		concurrency = 1
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	dialer := &net.Dialer{KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DisableCompression:  true,
		MaxIdleConns:        concurrency,
		MaxIdleConnsPerHost: concurrency,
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
	return &Client{
		endpoint: endpoint,
		token:    token,
		timeout:  timeout,
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// CloseIdleConnections releases idle HTTP keepalive connections.
func (c *Client) CloseIdleConnections() {
	if c != nil && c.http != nil {
		c.http.CloseIdleConnections()
	}
}

func (c *Client) request(ctx context.Context, method string, target *url.URL, body []byte, rpc bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, BenchmarkError("invalid_request")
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

func requestError(ctx context.Context, fallback BenchmarkError) error {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return BenchmarkError("timeout")
	case context.Canceled:
		return BenchmarkError("canceled")
	default:
		return fallback
	}
}

func readBody(ctx context.Context, body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxResponse+1))
	if len(data) > maxResponse {
		return data, ErrTooLarge
	}
	if err != nil {
		return data, requestError(ctx, "response_read_error")
	}
	return data, nil
}

func jsonObject(raw []byte) (jsonObj, bool) {
	var result jsonObj
	err := json.Unmarshal(raw, &result)
	return result, err == nil && result != nil
}

func field[T any](o jsonObj, key string) (T, bool) {
	var value T
	raw := o[key]
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return value, false
	}
	err := json.Unmarshal(raw, &value)
	return value, err == nil
}

func parseRPC(data []byte, id uint64, allowNotification bool) (jsonObj, bool, error) {
	message, ok := jsonObject(data)
	version, _ := field[string](message, "jsonrpc")
	if !ok || version != "2.0" {
		return nil, false, ErrInvalidRPC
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
		return nil, false, ErrInvalidRPC
	}
	if hasError {
		rpcError, valid := jsonObject(message["error"])
		_, hasCode := field[int](rpcError, "code")
		_, hasMessage := field[string](rpcError, "message")
		if !valid || !hasCode || !hasMessage {
			return nil, false, ErrInvalidRPC
		}
		return nil, true, ErrRPCFailure
	}
	result, valid := jsonObject(message["result"])
	if !valid {
		return nil, true, ErrInvalidResult
	}
	return result, true, nil
}

// ReadSSE parses an MCP Streamable HTTP SSE stream until the response for id arrives.
func ReadSSE(ctx context.Context, body io.Reader, id uint64) (map[string]json.RawMessage, int, int, error) {
	limited := &io.LimitedReader{R: body, N: maxResponse + 1}
	reader := bufio.NewReader(limited)
	readBytes := func() int { return maxResponse + 1 - int(limited.N) }
	var data []byte
	var consumed int
	for {
		line, err := reader.ReadString('\n')
		consumed += len(line)
		if consumed > maxResponse {
			return nil, readBytes(), 0, ErrTooLarge
		}
		if err != nil {
			return nil, readBytes(), 0, requestError(ctx, ErrInvalidRPC)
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

// RPC sends one JSON-RPC request (or notification) to the MCP endpoint.
func (c *Client) RPC(parent context.Context, method string, params any) (map[string]json.RawMessage, Traffic, error) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	request := rpcRequest{Version: "2.0", Method: method, Params: params}
	if method != "notifications/initialized" {
		request.ID = c.id.Add(1)
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, Traffic{}, BenchmarkError("invalid_request")
	}
	counts := Traffic{Requests: 1, RequestBytes: len(body)}
	resp, err := c.request(ctx, http.MethodPost, c.endpoint, body, true)
	if err != nil {
		return nil, counts, err
	}
	defer resp.Body.Close()
	if request.ID == 0 {
		if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
			return nil, counts, StatusError(resp.StatusCode)
		}
		data, err := readBody(ctx, resp.Body)
		counts.ResponseBytes = len(data)
		if err == nil && len(data) != 0 {
			err = ErrInvalidRPC
		}
		return nil, counts, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, counts, StatusError(resp.StatusCode)
	}
	if values := resp.Header.Values("Mcp-Session-Id"); len(values) != 0 {
		session := values[0]
		if len(values) != 1 || session == "" || strings.IndexFunc(session, func(r rune) bool { return r < '!' || r > '~' }) >= 0 ||
			(method != "initialize" && session != c.session) {
			return nil, counts, ErrInvalidRPC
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
		result, consumed, size, err := ReadSSE(ctx, resp.Body, request.ID)
		counts.ResponseBytes, counts.JSONBytes = consumed, size
		return result, counts, err
	default:
		return nil, counts, BenchmarkError("unexpected_content_type")
	}
}

// Initialize performs the MCP initialize handshake and notifications/initialized notification.
func (c *Client) Initialize(ctx context.Context) (Traffic, error) {
	result, counts, err := c.RPC(ctx, "initialize", map[string]any{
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
		return counts, BenchmarkError("unsupported_protocol_version")
	}
	capabilities, ok := field[jsonObj](result, "capabilities")
	_, hasTools := field[jsonObj](capabilities, "tools")
	info, hasInfo := field[jsonObj](result, "serverInfo")
	name, _ := field[string](info, "name")
	serverVersion, _ := field[string](info, "version")
	if !ok || !hasTools || !hasInfo || name == "" || serverVersion == "" {
		return counts, ErrInvalidResult
	}
	c.version = version
	_, initialized, err := c.RPC(ctx, "notifications/initialized", nil)
	counts.add(initialized)
	return counts, err
}

// Health checks GET /healthz on the target origin without sending credentials.
func (c *Client) Health(parent context.Context) (Traffic, error) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	target := *c.endpoint
	target.Path, target.RawPath = "/healthz", ""
	counts := Traffic{Requests: 1}
	resp, err := c.request(ctx, http.MethodGet, &target, nil, false)
	if err != nil {
		return counts, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return counts, StatusError(resp.StatusCode)
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		return counts, BenchmarkError("unexpected_content_type")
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
		return counts, ErrInvalidResult
	}
	if _, present := payload["status"]; present && (!hasStatus || status != "ok") {
		return counts, BenchmarkError("unhealthy")
	}
	if _, present := payload["ok"]; present && (!hasOK || !ok) {
		return counts, BenchmarkError("unhealthy")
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

func (c *Client) list(ctx context.Context, expected catalog) (catalog, Traffic, error) {
	var counts Traffic
	tools := catalog{}
	seen := map[string]bool{}
	var cursor string
	for page := 0; page < maxPages; page++ {
		params := map[string]string{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, sample, err := c.RPC(ctx, "tools/list", params)
		counts.add(sample)
		if err != nil {
			return nil, counts, err
		}
		items, ok := field[[]json.RawMessage](result, "tools")
		if !ok {
			return nil, counts, ErrInvalidResult
		}
		for _, raw := range items {
			tool, ok := jsonObject(raw)
			name, _ := field[string](tool, "name")
			input, hasInput := decodeSchema(tool["inputSchema"])
			if !ok || name == "" || !hasInput || input["type"] != "object" || tools.has(name) {
				return nil, counts, ErrInvalidResult
			}
			var output map[string]any
			if raw, present := tool["outputSchema"]; present {
				output, ok = decodeSchema(raw)
				if !ok {
					return nil, counts, ErrInvalidResult
				}
			}
			// Marshal orders object keys consistently while preserving schema values.
			canonical, err := json.Marshal([2]map[string]any{input, output})
			if err != nil {
				return nil, counts, ErrInvalidResult
			}
			fingerprint := sha256.Sum256(canonical)
			if expected != nil {
				if entry, found := expected[name]; !found || entry.fingerprint != fingerprint {
					return nil, counts, ErrCatalogChanged
				}
				tools[name] = catalogEntry{}
			} else {
				tools[name] = catalogEntry{declaration: raw, input: input, fingerprint: fingerprint}
			}
		}
		if _, present := result["nextCursor"]; !present {
			if expected != nil && len(tools) != len(expected) {
				return nil, counts, ErrCatalogChanged
			}
			return tools, counts, nil
		}
		cursor, ok = field[string](result, "nextCursor")
		if !ok || cursor == "" || seen[cursor] {
			return nil, counts, ErrInvalidResult
		}
		seen[cursor] = true
	}
	return nil, counts, BenchmarkError("catalog_page_limit_reached")
}

func (tools catalog) has(name string) bool {
	_, found := tools[name]
	return found
}

// CallTool invokes a benchmark MCP tool call and validates its response payload.
func (c *Client) CallTool(ctx context.Context, call ToolCall) (ToolOutput, Traffic, error) {
	name, args := call.Name, call.Args
	if call.Via != "" {
		name, args = call.Via, map[string]any{"name": call.Name}
		if call.Args != nil {
			if call.NativeArgs {
				args["args"] = call.Args
			} else {
				encoded, err := json.Marshal(call.Args)
				if err != nil {
					return ToolOutput{}, Traffic{}, BenchmarkError("invalid_request")
				}
				args["args_json"] = string(encoded)
			}
		}
	}
	result, counts, err := c.RPC(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return ToolOutput{}, counts, err
	}
	out, err := decodeTool(result)
	return out, counts, err
}
