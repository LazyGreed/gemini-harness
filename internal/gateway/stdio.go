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
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const (
	stdioPrincipal       = "operator"
	maxProxyResponseSize = 16 << 20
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

	lines := readStdioLines(r, MaxMCPBody)
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			if line.err != nil {
				if errors.Is(line.err, io.EOF) {
					return nil
				}
				return fmt.Errorf("read stdio input: %w", line.err)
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
			out, hasOut := handleStdioPayload(ctx, srv, trimmed)
			if !hasOut {
				continue
			}
			if err := writeStdioLine(w, out); err != nil {
				return err
			}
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

	lines := readStdioLines(r, MaxMCPBody)
	for {
		select {
		case <-ctx.Done():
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
			if err := proxyStdioPayload(ctx, client, trimmedEndpoint, bearerToken, trimmed, w); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}

func readStdioLines(r io.Reader, maxBytes int) <-chan stdioLine {
	ch := make(chan stdioLine)
	go func() {
		defer close(ch)
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			data, tooLarge, err := readBoundedLine(br, maxBytes)
			if len(data) > 0 || tooLarge {
				ch <- stdioLine{data: data, tooLarge: tooLarge}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					ch <- stdioLine{err: err}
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

func handleStdioPayload(ctx context.Context, srv *Server, trimmed []byte) ([]byte, bool) {
	if !utf8.Valid(trimmed) || !json.Valid(trimmed) {
		return marshalRPCError(nil, -32700, "Parse error"), true
	}
	if trimmed[0] == '[' {
		var rawBatch []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawBatch); err != nil || len(rawBatch) == 0 {
			return marshalRPCError(nil, -32600, "Invalid JSON-RPC request"), true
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

func proxyStdioPayload(ctx context.Context, client *http.Client, endpoint, bearerToken string, trimmed []byte, w io.Writer) error {
	if trimmed[0] == '[' {
		var rawBatch []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawBatch); err != nil || len(rawBatch) == 0 {
			return writeStdioLine(w, marshalRPCError(nil, -32600, "Invalid JSON-RPC request"))
		}
		responses := make([]json.RawMessage, 0, len(rawBatch))
		for _, item := range rawBatch {
			frames, err := forwardStdioHTTP(ctx, client, endpoint, bearerToken, bytes.TrimSpace(item))
			if err != nil {
				return err
			}
			for _, frame := range frames {
				if isRPCNotification(frame) {
					if err := writeStdioLine(w, frame); err != nil {
						return err
					}
					continue
				}
				responses = append(responses, json.RawMessage(frame))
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

	frames, err := forwardStdioHTTP(ctx, client, endpoint, bearerToken, trimmed)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		if err := writeStdioLine(w, frame); err != nil {
			return err
		}
	}
	return nil
}

func forwardStdioHTTP(ctx context.Context, client *http.Client, endpoint, bearerToken string, payload []byte) ([][]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build stdio proxy request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token := strings.TrimSpace(bearerToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("forward stdio request to %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyResponseSize+1))
	if err != nil {
		return nil, fmt.Errorf("read stdio proxy response: %w", err)
	}
	if len(body) > maxProxyResponseSize {
		return [][]byte{marshalRPCError(extractRequestID(payload), -32000, "Upstream response exceeds size limit")}, nil
	}

	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		return extractSSEDataFrames(body), nil
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && json.Valid(trimmed) {
		return [][]byte{compactJSONLine(trimmed)}, nil
	}

	if resp.StatusCode >= http.StatusBadRequest {
		msg := strings.TrimSpace(string(trimmed))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return [][]byte{marshalRPCError(extractRequestID(payload), -32000, fmt.Sprintf("Upstream HTTP %d: %s", resp.StatusCode, msg))}, nil
	}
	return nil, nil
}

func extractSSEDataFrames(body []byte) [][]byte {
	var frames [][]byte
	var dataLines [][]byte
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		joined := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
		dataLines = dataLines[:0]
		if len(joined) == 0 || !json.Valid(joined) {
			return
		}
		frames = append(frames, compactJSONLine(joined))
	}

	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), maxProxyResponseSize)
	for scanner.Scan() {
		line := bytes.TrimSuffix(scanner.Bytes(), []byte("\r"))
		if len(line) == 0 {
			flush()
			continue
		}
		if line[0] == ':' {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			val := line[len("data:"):]
			if len(val) > 0 && val[0] == ' ' {
				val = val[1:]
			}
			dataLines = append(dataLines, bytes.Clone(val))
		}
	}
	flush()
	return frames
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
