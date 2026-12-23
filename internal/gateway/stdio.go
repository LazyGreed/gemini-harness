package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const (
	stdioPrincipal             = "operator"
	maxProxyResponseSize       = 16 << 20
	maxStdioConcurrentRequests = 8
)

type stdioLine struct {
	data     []byte
	tooLarge bool
	err      error
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 MCP messages over r and w,
// reusing srv's MCP request dispatch as the authenticated "operator" principal.
// It returns nil on clean EOF or context cancellation and never writes logs to w.
func ServeStdio(ctx context.Context, srv *Server, r io.Reader, w io.Writer) error {
	if srv == nil {
		return errors.New("stdio server is nil")
	}
	if r == nil || w == nil {
		return errors.New("stdio reader and writer are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	sw := &stdioWriter{w: w}
	sem := make(chan struct{}, maxStdioConcurrentRequests)
	var wg sync.WaitGroup
	finish := func(retErr error) error {
		wg.Wait()
		if ctx.Err() != nil {
			return nil
		}
		if retErr != nil {
			return retErr
		}
		return sw.Err()
	}

	lines := readStdioLines(runCtx, r, MaxMCPBody)
	for {
		select {
		case <-runCtx.Done():
			return finish(nil)
		case line, ok := <-lines:
			if !ok {
				return finish(nil)
			}
			if line.err != nil {
				if errors.Is(line.err, io.EOF) {
					return finish(nil)
				}
				cancelRun()
				return finish(fmt.Errorf("read stdio input: %w", line.err))
			}
			if line.tooLarge {
				if err := sw.writeLine(marshalRPCError(nil, -32700, "Request exceeds maximum size")); err != nil {
					cancelRun()
					return finish(err)
				}
				continue
			}
			trimmed := bytes.TrimSpace(line.data)
			if len(trimmed) == 0 {
				continue
			}
			if handleStdioCancellationFastPath(srv, trimmed) {
				continue
			}
			payload := trimmed
			select {
			case sem <- struct{}{}:
			case <-runCtx.Done():
				return finish(nil)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				out, hasOut := handleStdioPayload(runCtx, srv, payload)
				if !hasOut || runCtx.Err() != nil {
					return
				}
				if err := sw.writeLine(out); err != nil {
					cancelRun()
				}
			}()
		}
	}
}

// StdioProxy bridges newline-delimited JSON-RPC 2.0 messages on r/w to a running
// loopback gemini-harness Streamable HTTP MCP endpoint.
func StdioProxy(ctx context.Context, endpoint, bearerToken string, r io.Reader, w io.Writer) error {
	if r == nil || w == nil {
		return errors.New("stdio proxy reader and writer are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	trimmedEndpoint := strings.TrimSpace(endpoint)
	if err := netguard.ValidateLoopbackURL(trimmedEndpoint); err != nil {
		return fmt.Errorf("validate stdio proxy endpoint: %w", err)
	}
	if ctx.Err() != nil {
		return nil
	}

	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("stdio proxy: redirects are not allowed")
		},
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	session := &stdioProxySession{}
	lines := readStdioLines(runCtx, r, MaxMCPBody)
	for {
		select {
		case <-runCtx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			if line.err != nil {
				if errors.Is(line.err, io.EOF) {
					return nil
				}
				return fmt.Errorf("read stdio proxy input: %w", line.err)
			}
			if line.tooLarge {
				if err := writeStdioLine(w, marshalRPCError(nil, -32700, "Request exceeds maximum size")); err != nil {
					return err
				}
				continue
			}
			trimmed := bytes.TrimSpace(line.data)
			if len(trimmed) == 0 {
				continue
			}
			if !utf8.Valid(trimmed) || !json.Valid(trimmed) {
				if err := writeStdioLine(w, marshalRPCError(nil, -32700, "Parse error")); err != nil {
					return err
				}
				continue
			}
			if err := proxyStdioPayload(runCtx, client, trimmedEndpoint, bearerToken, session, trimmed, w); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}

func readStdioLines(ctx context.Context, r io.Reader, maxBytes int) <-chan stdioLine {
	ch := make(chan stdioLine)
	go func() {
		defer close(ch)
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			if ctx.Err() != nil {
				return
			}
			data, tooLarge, err := readBoundedLine(br, maxBytes)
			if len(data) > 0 || tooLarge {
				select {
				case ch <- stdioLine{data: data, tooLarge: tooLarge}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					select {
					case ch <- stdioLine{err: err}:
					case <-ctx.Done():
						return
					}
				}
				return
			}
		}
	}()
	return ch
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var buf []byte
	tooLarge := false
	for {
		frag, err := br.ReadSlice('\n')
		if !tooLarge {
			if len(buf)+len(frag) > maxBytes {
				tooLarge = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && (len(buf) > 0 || tooLarge) {
				return buf, tooLarge, nil
			}
			return buf, tooLarge, err
		}
		return buf, tooLarge, nil
	}
}

func handleStdioCancellationFastPath(srv *Server, trimmed []byte) bool {
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(trimmed) || !json.Valid(trimmed) || !hasUniqueRPCKeys(trimmed) {
		return false
	}
	var message RPCMessage
	if json.Unmarshal(trimmed, &message) != nil || !message.valid() {
		return false
	}
	if message.Method != "notifications/cancelled" {
		return false
	}
	srv.handleCancellation(stdioPrincipal, message.Params)
	return true
}

func handleStdioPayload(ctx context.Context, srv *Server, trimmed []byte) ([]byte, bool) {
	if !utf8.Valid(trimmed) || !json.Valid(trimmed) {
		return marshalRPCError(nil, -32700, "Parse error"), true
	}
	if trimmed[0] == '[' {
		var rawBatch []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawBatch); err != nil || len(rawBatch) == 0 {
			return marshalRPCError(nil, -32600, "Invalid JSON-RPC request"), true
		}
		if len(rawBatch) > 64 {
			return marshalRPCError(nil, -32600, "Batch request exceeds limit of 64"), true
		}
		responses := make([]json.RawMessage, 0, len(rawBatch))
		for _, item := range rawBatch {
			if resp, ok := dispatchStdioMessage(ctx, srv, item); ok {
				responses = append(responses, json.RawMessage(resp))
			}
		}
		if len(responses) == 0 {
			return nil, false
		}
		encoded, err := json.Marshal(responses)
		if err != nil {
			return marshalRPCError(nil, -32603, "Batch response encoding failed"), true
		}
		return encoded, true
	}
	return dispatchStdioMessage(ctx, srv, trimmed)
}

func dispatchStdioMessage(ctx context.Context, srv *Server, raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	var message RPCMessage
	if len(trimmed) == 0 || !hasUniqueRPCKeys(trimmed) || json.Unmarshal(trimmed, &message) != nil || !message.valid() {
		return marshalRPCError(nil, -32600, "Invalid JSON-RPC request"), true
	}
	if message.Method == "notifications/cancelled" {
		srv.handleCancellation(stdioPrincipal, message.Params)
		return nil, false
	}
	if message.Method == "" || len(message.ID) == 0 {
		return nil, false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	if err != nil {
		return marshalRPCError(message.ID, -32603, "Failed to construct MCP request"), true
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	buf := &rpcResponseBuffer{header: make(http.Header)}
	srv.dispatch(buf, req, message, stdioPrincipal)
	body := bytes.TrimSpace(buf.body.Bytes())
	if len(body) == 0 {
		return nil, false
	}
	return compactJSONLine(body), true
}

type stdioProxySession struct {
	sessionID       string
	protocolVersion string
}

func (s *stdioProxySession) applyHeaders(req *http.Request) {
	if s == nil {
		return
	}
	if s.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", s.sessionID)
	}
	if s.protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", s.protocolVersion)
	}
}

func (s *stdioProxySession) captureResponseHeaders(h http.Header) {
	if s == nil || h == nil {
		return
	}
	if id := strings.TrimSpace(h.Get("Mcp-Session-Id")); id != "" {
		s.sessionID = id
	}
	if ver := strings.TrimSpace(h.Get("MCP-Protocol-Version")); ver != "" {
		s.protocolVersion = ver
	}
}

func (s *stdioProxySession) captureInitializeFrame(frame []byte) {
	if s == nil {
		return
	}
	if ver := extractInitializeProtocolVersion(frame); ver != "" {
		s.protocolVersion = ver
	}
}

func proxyStdioPayload(ctx context.Context, client *http.Client, endpoint, bearerToken string, session *stdioProxySession, trimmed []byte, w io.Writer) error {
	if trimmed[0] == '[' {
		var rawBatch []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawBatch); err != nil || len(rawBatch) == 0 {
			return writeStdioLine(w, marshalRPCError(nil, -32600, "Invalid JSON-RPC request"))
		}
		if len(rawBatch) > 64 {
			return writeStdioLine(w, marshalRPCError(nil, -32600, "Batch request exceeds limit of 64"))
		}
		responses := make([]json.RawMessage, 0, len(rawBatch))
		for _, item := range rawBatch {
			err := forwardStdioHTTP(ctx, client, endpoint, bearerToken, session, bytes.TrimSpace(item), func(frame []byte) error {
				if isRPCNotification(frame) {
					return writeStdioLine(w, frame)
				}
				responses = append(responses, json.RawMessage(frame))
				return nil
			})
			if err != nil {
				return err
			}
		}
		if len(responses) == 0 {
			return nil
		}
		encoded, err := json.Marshal(responses)
		if err != nil {
			return writeStdioLine(w, marshalRPCError(nil, -32603, "Batch response encoding failed"))
		}
		return writeStdioLine(w, encoded)
	}

	return forwardStdioHTTP(ctx, client, endpoint, bearerToken, session, trimmed, func(frame []byte) error {
		return writeStdioLine(w, frame)
	})
}

func forwardStdioHTTP(ctx context.Context, client *http.Client, endpoint, bearerToken string, session *stdioProxySession, payload []byte, onFrame func([]byte) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build stdio proxy request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token := strings.TrimSpace(bearerToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	session.applyHeaders(req)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("forward stdio request to %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	session.captureResponseHeaders(resp.Header)

	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil
	}

	isInit := isInitializeRequest(payload)
	emit := func(frame []byte) error {
		if isInit {
			session.captureInitializeFrame(frame)
		}
		return onFrame(frame)
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		return streamSSEDataFrames(resp.Body, payload, emit)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyResponseSize+1))
	if err != nil {
		return fmt.Errorf("read stdio proxy response: %w", err)
	}
	if len(body) > maxProxyResponseSize {
		return emit(marshalRPCError(extractRequestID(payload), -32000, "Upstream response exceeds size limit"))
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && json.Valid(trimmed) {
		return emit(compactJSONLine(trimmed))
	}

	if resp.StatusCode >= http.StatusBadRequest {
		msg := strings.TrimSpace(string(trimmed))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return emit(marshalRPCError(extractRequestID(payload), -32000, fmt.Sprintf("Upstream HTTP %d: %s", resp.StatusCode, msg)))
	}
	return nil
}

func streamSSEDataFrames(r io.Reader, payload []byte, onFrame func([]byte) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var dataLines [][]byte
	eventBytes := 0

	flush := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		joined := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
		dataLines = dataLines[:0]
		eventBytes = 0
		if len(joined) == 0 || !json.Valid(joined) {
			return nil
		}
		return onFrame(compactJSONLine(joined))
	}

	for {
		rawLine, tooLarge, err := readBoundedLine(br, maxProxyResponseSize)
		if tooLarge {
			return onFrame(marshalRPCError(extractRequestID(payload), -32000, "Upstream response exceeds size limit"))
		}
		if len(rawLine) > 0 {
			line := bytes.TrimSuffix(rawLine, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			if len(line) == 0 {
				if flushErr := flush(); flushErr != nil {
					return flushErr
				}
			} else if line[0] != ':' && bytes.HasPrefix(line, []byte("data:")) {
				val := line[len("data:"):]
				if len(val) > 0 && val[0] == ' ' {
					val = val[1:]
				}
				eventBytes += len(val) + 1
				if eventBytes > maxProxyResponseSize {
					return onFrame(marshalRPCError(extractRequestID(payload), -32000, "Upstream response exceeds size limit"))
				}
				dataLines = append(dataLines, bytes.Clone(val))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return flush()
			}
			return fmt.Errorf("read stdio proxy SSE stream: %w", err)
		}
	}
}

func isInitializeRequest(payload []byte) bool {
	var msg struct {
		Method string `json:"method"`
	}
	return json.Unmarshal(payload, &msg) == nil && msg.Method == "initialize"
}

func extractInitializeProtocolVersion(frame []byte) string {
	var resp struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if json.Unmarshal(frame, &resp) != nil {
		return ""
	}
	return strings.TrimSpace(resp.Result.ProtocolVersion)
}

func isRPCNotification(frame []byte) bool {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(frame, &msg) != nil {
		return false
	}
	return msg.Method != "" && len(bytes.TrimSpace(msg.ID)) == 0
}

func extractRequestID(payload []byte) json.RawMessage {
	var msg struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(payload, &msg) != nil {
		return nil
	}
	id := bytes.TrimSpace(msg.ID)
	if len(id) == 0 || !validID(id) {
		return nil
	}
	return id
}

func compactJSONLine(raw []byte) []byte {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err == nil {
		return compact.Bytes()
	}
	return bytes.ReplaceAll(bytes.ReplaceAll(raw, []byte("\r"), nil), []byte("\n"), nil)
}

func marshalRPCError(id json.RawMessage, code int, message string) []byte {
	encoded, err := json.Marshal(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   RPCFailure      `json:"error"`
	}{
		Version: "2.0",
		ID:      id,
		Error:   RPCFailure{Code: code, Message: message},
	})
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"Internal error"}}`)
	}
	return encoded
}

type stdioWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

func (sw *stdioWriter) writeLine(line []byte) error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.err != nil {
		return sw.err
	}
	if err := writeStdioLine(sw.w, line); err != nil {
		sw.err = err
		return err
	}
	return nil
}

func (sw *stdioWriter) Err() error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.err
}

func writeStdioLine(w io.Writer, line []byte) error {
	if _, err := w.Write(line); err != nil {
		return fmt.Errorf("write stdio response: %w", err)
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		return fmt.Errorf("write stdio newline: %w", err)
	}
	return nil
}

type rpcResponseBuffer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *rpcResponseBuffer) Header() http.Header { return b.header }

func (b *rpcResponseBuffer) WriteHeader(code int) { b.status = code }

func (b *rpcResponseBuffer) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}
