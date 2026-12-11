package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrSessionClosed is returned when a CDP operation is attempted on a closed client or session.
var ErrSessionClosed = errors.New("cdp session closed")

type cdpResp struct {
	Result map[string]any
	Err    error
}

const maxTrackedRequests = 512

type trackedRequest struct {
	Method string
	URL    string
}

type targetSession struct {
	ws      *wsConn
	writeMu sync.Mutex
	nextID  atomic.Int64

	mu            sync.Mutex
	pend          map[int64]chan cdpResp
	console       []ConsoleEvent
	consoleErrors []ConsoleErrorEntry
	consoleErrSeq uint64
	network       []NetworkEvent
	requests      map[string]trackedRequest
	requestOrder  []string
	closed        bool
	onClose       func(*targetSession)
}

func newTargetSession(ws *wsConn, onClose func(*targetSession)) *targetSession {
	s := &targetSession{
		ws:       ws,
		pend:     make(map[int64]chan cdpResp),
		requests: make(map[string]trackedRequest),
		onClose:  onClose,
	}
	go s.readLoop()
	return s
}

func (s *targetSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *targetSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for id, ch := range s.pend {
		ch <- cdpResp{Err: io.EOF}
		delete(s.pend, id)
	}
	onClose := s.onClose
	s.onClose = nil
	s.mu.Unlock()
	s.ws.close()
	if onClose != nil {
		onClose(s)
	}
}

func (s *targetSession) readLoop() {
	for {
		msg, err := s.ws.readText()
		if err != nil {
			s.close()
			return
		}
		var env struct {
			ID     *int64          `json:"id,omitempty"`
			Method string          `json:"method,omitempty"`
			Params json.RawMessage `json:"params,omitempty"`
			Result map[string]any  `json:"result,omitempty"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if json.Unmarshal(msg, &env) != nil {
			continue
		}
		if env.ID != nil {
			s.mu.Lock()
			ch, ok := s.pend[*env.ID]
			delete(s.pend, *env.ID)
			s.mu.Unlock()
			if ok {
				if env.Error != nil {
					ch <- cdpResp{Err: fmt.Errorf("cdp error %d: %s", env.Error.Code, env.Error.Message)}
				} else {
					ch <- cdpResp{Result: env.Result}
				}
			}
			continue
		}
		s.handleEvent(env.Method, env.Params)
	}
}

func (s *targetSession) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
			StackTrace *struct {
				CallFrames []struct {
					URL        string `json:"url"`
					LineNumber int    `json:"lineNumber"`
				} `json:"callFrames"`
			} `json:"stackTrace"`
		}
		if json.Unmarshal(params, &p) == nil {
			parts := make([]string, 0, len(p.Args))
			for _, a := range p.Args {
				if a.Description != "" {
					parts = append(parts, a.Description)
				} else if a.Value != nil {
					parts = append(parts, fmt.Sprint(a.Value))
				}
			}
			now := time.Now().UTC()
			text := strings.Join(parts, " ")
			s.appendConsole(ConsoleEvent{At: now, Level: p.Type, Text: text})

			var sev ConsoleSeverity
			switch strings.ToLower(p.Type) {
			case "error", "assert":
				sev = SeverityError
			case "warning", "warn":
				sev = SeverityWarning
			}
			if sev != "" {
				var srcURL string
				var line int
				if p.StackTrace != nil && len(p.StackTrace.CallFrames) > 0 {
					srcURL = p.StackTrace.CallFrames[0].URL
					line = p.StackTrace.CallFrames[0].LineNumber + 1
				}
				s.appendConsoleError(ConsoleErrorEntry{
					At:     now,
					Source: "console",
					Level:  sev,
					Text:   text,
					URL:    srcURL,
					Line:   line,
				})
			}
		}
	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
				Exception  struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &p) == nil {
			msg := p.ExceptionDetails.Exception.Description
			if msg == "" {
				msg = p.ExceptionDetails.Text
			}
			now := time.Now().UTC()
			s.appendConsole(ConsoleEvent{At: now, Level: "exception", Text: msg})
			line := p.ExceptionDetails.LineNumber
			if line > 0 {
				line++
			}
			s.appendConsoleError(ConsoleErrorEntry{
				At:     now,
				Source: "exception",
				Level:  SeverityException,
				Text:   msg,
				URL:    p.ExceptionDetails.URL,
				Line:   line,
			})
		}
	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Source     string `json:"source"`
				Level      string `json:"level"`
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
			} `json:"entry"`
		}
		if json.Unmarshal(params, &p) == nil && p.Entry.Text != "" {
			now := time.Now().UTC()
			level := strings.ToLower(strings.TrimSpace(p.Entry.Level))
			s.appendConsole(ConsoleEvent{At: now, Level: level, Text: p.Entry.Text})
			var sev ConsoleSeverity
			switch level {
			case "error":
				sev = SeverityError
			case "warning", "warn":
				sev = SeverityWarning
			}
			if sev != "" {
				src := strings.TrimSpace(p.Entry.Source)
				if src == "" {
					src = "log"
				}
				s.appendConsoleError(ConsoleErrorEntry{
					At:     now,
					Source: src,
					Level:  sev,
					Text:   p.Entry.Text,
					URL:    p.Entry.URL,
					Line:   p.Entry.LineNumber,
				})
			}
		}
	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &p) == nil && p.RequestID != "" {
			s.trackRequest(p.RequestID, p.Request.Method, p.Request.URL)
		}
	case "Network.responseReceived":
		var p struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			Response  struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &p) == nil {
			req, _ := s.lookupRequest(p.RequestID)
			u := p.Response.URL
			if u == "" {
				u = req.URL
			}
			if u != "" {
				s.appendNetwork(NetworkEvent{
					At:        time.Now().UTC(),
					RequestID: p.RequestID,
					Status:    p.Response.Status,
					Method:    req.Method,
					URL:       u,
					Type:      p.Type,
				})
			}
		}
	case "Network.loadingFailed":
		var p struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(params, &p) == nil {
			req, _ := s.lookupRequest(p.RequestID)
			s.appendNetwork(NetworkEvent{
				At:        time.Now().UTC(),
				RequestID: p.RequestID,
				Status:    0,
				Method:    req.Method,
				URL:       req.URL,
				Type:      p.Type,
				Error:     p.ErrorText,
			})
		}
	}
}

func (s *targetSession) appendConsole(ev ConsoleEvent) {
	s.mu.Lock()
	s.console = append(s.console, ev)
	if len(s.console) > maxCapturedEvents {
		s.console = s.console[len(s.console)-maxCapturedEvents:]
	}
	s.mu.Unlock()
}

func (s *targetSession) appendConsoleError(ev ConsoleErrorEntry) {
	s.mu.Lock()
	s.consoleErrSeq++
	ev.Seq = s.consoleErrSeq
	s.consoleErrors = append(s.consoleErrors, ev)
	if len(s.consoleErrors) > maxCapturedEvents {
		s.consoleErrors = s.consoleErrors[len(s.consoleErrors)-maxCapturedEvents:]
	}
	s.mu.Unlock()
}

func (s *targetSession) consoleErrorCursor() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.consoleErrSeq
}

func (s *targetSession) consoleErrorsSince(cursor uint64, includeWarnings bool) []ConsoleErrorEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ConsoleErrorEntry, 0)
	for _, ev := range s.consoleErrors {
		if ev.Seq <= cursor {
			continue
		}
		if !includeWarnings && ev.Level == SeverityWarning {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func (s *targetSession) readConsoleErrors(limit int, includeWarnings, clear bool) []ConsoleErrorEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ConsoleErrorEntry, 0, len(s.consoleErrors))
	for _, ev := range s.consoleErrors {
		if !includeWarnings && ev.Level == SeverityWarning {
			continue
		}
		out = append(out, ev)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	if clear {
		s.consoleErrors = nil
	}
	return out
}

func (s *targetSession) trackRequest(requestID, method, url string) {
	if requestID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests == nil {
		s.requests = make(map[string]trackedRequest)
	}
	if _, exists := s.requests[requestID]; !exists {
		s.requestOrder = append(s.requestOrder, requestID)
	}
	s.requests[requestID] = trackedRequest{Method: method, URL: url}
	for len(s.requests) > maxTrackedRequests && len(s.requestOrder) > 0 {
		oldest := s.requestOrder[0]
		s.requestOrder = s.requestOrder[1:]
		delete(s.requests, oldest)
	}
	if len(s.requestOrder) > maxTrackedRequests*2 {
		compacted := make([]string, 0, len(s.requests))
		for _, id := range s.requestOrder {
			if _, ok := s.requests[id]; ok {
				compacted = append(compacted, id)
			}
		}
		s.requestOrder = compacted
	}
}

func (s *targetSession) lookupRequest(requestID string) (trackedRequest, bool) {
	if requestID == "" {
		return trackedRequest{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.requests[requestID]
	return req, ok
}

func (s *targetSession) appendNetwork(ev NetworkEvent) {
	s.mu.Lock()
	s.network = append(s.network, ev)
	if len(s.network) > maxCapturedEvents {
		s.network = s.network[len(s.network)-maxCapturedEvents:]
	}
	s.mu.Unlock()
}

func (s *targetSession) readConsole(limit int, clear bool) []ConsoleEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.console
	if len(src) > limit {
		src = src[len(src)-limit:]
	}
	out := append([]ConsoleEvent(nil), src...)
	if clear {
		s.console = nil
	}
	if out == nil {
		out = []ConsoleEvent{}
	}
	return out
}

func (s *targetSession) readNetwork(limit int, clear, errorsOnly bool) []NetworkEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NetworkEvent, 0, len(s.network))
	for _, ev := range s.network {
		if errorsOnly && ev.Error == "" && ev.Status < 400 {
			continue
		}
		out = append(out, ev)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	if clear {
		s.network = nil
	}
	return out
}

func (s *targetSession) call(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := s.nextID.Add(1)
	ch := make(chan cdpResp, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrSessionClosed
	}
	s.pend[id] = ch
	s.mu.Unlock()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		return nil, err
	}
	s.writeMu.Lock()
	err = s.ws.writeText(raw)
	s.writeMu.Unlock()
	if err != nil {
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		return nil, err
	}
	select {
	case resp := <-ch:
		return resp.Result, resp.Err
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func isRetryableSessionErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, ErrSessionClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "use of closed")
}
