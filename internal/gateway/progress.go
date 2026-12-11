package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// DefaultProgressInterval is the default cadence for periodic MCP progress notifications.
const DefaultProgressInterval = 2 * time.Second

// ProgressUpdate carries incremental execution status for MCP notifications/progress.
type ProgressUpdate struct {
	Progress float64
	Total    *float64
	Message  string
}

// ProgressReporter receives incremental progress updates during a tool call.
type ProgressReporter func(ProgressUpdate)

type (
	progressReporterKey struct{}
	progressIntervalKey struct{}
)

// WithProgressReporter attaches a progress callback to ctx.
func WithProgressReporter(ctx context.Context, reporter ProgressReporter) context.Context {
	if reporter == nil {
		return ctx
	}
	return context.WithValue(ctx, progressReporterKey{}, reporter)
}

// HasProgressReporter reports whether ctx carries an active progress callback.
func HasProgressReporter(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	reporter, ok := ctx.Value(progressReporterKey{}).(ProgressReporter)
	return ok && reporter != nil
}

// ReportProgress emits an MCP progress notification when ctx carries a progress reporter.
func ReportProgress(ctx context.Context, update ProgressUpdate) {
	if ctx == nil {
		return
	}
	if reporter, ok := ctx.Value(progressReporterKey{}).(ProgressReporter); ok && reporter != nil {
		reporter(update)
	}
}

// WithProgressInterval overrides the periodic progress cadence for operations under ctx.
func WithProgressInterval(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, progressIntervalKey{}, d)
}

// ProgressInterval returns the effective periodic progress cadence for ctx.
func ProgressInterval(ctx context.Context) time.Duration {
	if ctx != nil {
		if d, ok := ctx.Value(progressIntervalKey{}).(time.Duration); ok && d > 0 {
			return d
		}
	}
	return DefaultProgressInterval
}

// StartProgressHeartbeat emits an initial progress update and periodic updates
// until the returned stop function is called or ctx is canceled.
// When ctx has no progress reporter, it returns a no-op without spawning a goroutine.
func StartProgressHeartbeat(ctx context.Context, interval time.Duration, label string) func(finalMessage string) {
	if !HasProgressReporter(ctx) {
		return func(string) {}
	}
	if interval <= 0 {
		interval = ProgressInterval(ctx)
	}
	ReportProgress(ctx, ProgressUpdate{
		Progress: 0,
		Message:  label + ": started",
	})
	started := time.Now()
	quit := make(chan struct{})
	done := make(chan struct{})
	var tick float64
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-quit:
				return
			case <-ticker.C:
				tick++
				elapsed := time.Since(started).Truncate(100 * time.Millisecond)
				ReportProgress(ctx, ProgressUpdate{
					Progress: tick,
					Message:  fmt.Sprintf("%s: running (%s)", label, elapsed),
				})
			}
		}
	}()
	var once sync.Once
	return func(finalMessage string) {
		once.Do(func() {
			close(quit)
			<-done
			if finalMessage != "" && ctx.Err() == nil {
				final := tick + 1
				elapsed := time.Since(started).Truncate(100 * time.Millisecond)
				ReportProgress(ctx, ProgressUpdate{
					Progress: final,
					Total:    &final,
					Message:  fmt.Sprintf("%s: %s (%s)", label, finalMessage, elapsed),
				})
			}
		})
	}
}

type progressParams struct {
	ProgressToken any      `json:"progressToken"`
	Progress      float64  `json:"progress"`
	Total         *float64 `json:"total,omitempty"`
	Message       string   `json:"message,omitempty"`
}

type progressNotification struct {
	Version string         `json:"jsonrpc"`
	Method  string         `json:"method"`
	Params  progressParams `json:"params"`
}

type sseResponder struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	token   any
	started bool
	closed  bool
}

func newSSEResponder(w http.ResponseWriter, flusher http.Flusher, token any) *sseResponder {
	return &sseResponder{
		w:       w,
		flusher: flusher,
		token:   token,
	}
}

func (r *sseResponder) startLocked() {
	if r.started {
		return
	}
	r.started = true
	r.w.Header().Set("Content-Type", "text/event-stream")
	r.w.Header().Set("Cache-Control", "no-cache")
	r.w.WriteHeader(http.StatusOK)
	r.flusher.Flush()
}

func (r *sseResponder) emitProgress(update ProgressUpdate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.startLocked()
	payload, err := json.Marshal(progressNotification{
		Version: "2.0",
		Method:  "notifications/progress",
		Params: progressParams{
			ProgressToken: r.token,
			Progress:      update.Progress,
			Total:         update.Total,
			Message:       update.Message,
		},
	})
	if err != nil {
		return
	}
	_, _ = r.w.Write([]byte("data: "))
	_, _ = r.w.Write(payload)
	_, _ = r.w.Write([]byte("\n\n"))
	r.flusher.Flush()
}

func (r *sseResponder) writeEvent(payload any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	r.startLocked()
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = r.w.Write([]byte("data: "))
	_, _ = r.w.Write(encoded)
	_, _ = r.w.Write([]byte("\n\n"))
	r.flusher.Flush()
}

func (r *sseResponder) writeResult(id json.RawMessage, result any) {
	r.writeEvent(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", id, result})
}

func (r *sseResponder) writeError(id json.RawMessage, code int, message string) {
	r.writeEvent(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   RPCFailure      `json:"error"`
	}{"2.0", id, RPCFailure{code, message}})
}

func extractProgressToken(params map[string]any) (any, bool) {
	meta, ok := params["_meta"].(map[string]any)
	if !ok {
		return nil, false
	}
	tok, exists := meta["progressToken"]
	if !exists || tok == nil {
		return nil, false
	}
	switch v := tok.(type) {
	case string:
		if v == "" {
			return nil, false
		}
		return v, true
	case json.Number:
		return v, true
	default:
		return nil, false
	}
}

func acceptsEventStream(values []string) bool {
	if len(values) == 0 {
		return false
	}
	return acceptsMedia(values, "text/event-stream")
}
