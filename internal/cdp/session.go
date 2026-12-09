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

type targetSession struct {
	ws      *wsConn
	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	pend    map[int64]chan cdpResp
	console []ConsoleEvent
	network []NetworkEvent
	closed  bool
	onClose func(*targetSession)
}

func newTargetSession(ws *wsConn, onClose func(*targetSession)) *targetSession {
	s := &targetSession{
		ws:      ws,
		pend:    make(map[int64]chan cdpResp),
		onClose: onClose,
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
			s.appendConsole(ConsoleEvent{At: time.Now().UTC(), Level: p.Type, Text: strings.Join(parts, " ")})
		}
	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &p) == nil {
			msg := p.ExceptionDetails.Exception.Description
			if msg == "" {
				msg = p.ExceptionDetails.Text
			}
			s.appendConsole(ConsoleEvent{At: time.Now().UTC(), Level: "exception", Text: msg})
		}
	case "Network.responseReceived":
		var p struct {
			Type     string `json:"type"`
			Response struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &p) == nil && p.Response.URL != "" {
			s.appendNetwork(NetworkEvent{At: time.Now().UTC(), Status: p.Response.Status, URL: p.Response.URL, Type: p.Type})
		}
	case "Network.loadingFailed":
		var p struct {
			Type      string `json:"type"`
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.appendNetwork(NetworkEvent{At: time.Now().UTC(), Status: 0, Type: p.Type, Error: p.ErrorText})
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
