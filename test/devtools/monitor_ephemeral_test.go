package devtools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/devtools"
)

func TestMonitorEphemeralPropagation(t *testing.T) {
	matchRes, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
		Kind:       "pid",
		Target:     "99999999",
		TimeoutSec: 2,
		IntervalMs: 50,
		Ephemeral:  true,
	})
	if err != nil {
		t.Fatalf("Monitor ephemeral match error: %v", err)
	}
	if !matchRes.OK || !matchRes.Matched || !matchRes.Ephemeral {
		t.Fatalf("expected ephemeral matched result, got %+v", matchRes)
	}

	raw, err := json.Marshal(matchRes)
	if err != nil {
		t.Fatalf("marshal matchRes: %v", err)
	}
	var matchMap map[string]any
	if err := json.Unmarshal(raw, &matchMap); err != nil {
		t.Fatalf("unmarshal matchRes: %v", err)
	}
	if matchMap["ephemeral"] != true {
		t.Fatalf("expected ephemeral:true in JSON, got %+v", matchMap)
	}

	timeoutRes, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
		Kind:       "pid",
		Target:     fmt.Sprintf("%d", os.Getpid()),
		TimeoutSec: 1,
		IntervalMs: 100,
		Ephemeral:  true,
	})
	if err != nil {
		t.Fatalf("Monitor ephemeral timeout error: %v", err)
	}
	if timeoutRes.OK || timeoutRes.Matched || !timeoutRes.TimedOut || !timeoutRes.Ephemeral {
		t.Fatalf("expected ephemeral timed_out result, got %+v", timeoutRes)
	}

	defaultRes, err := devtools.Monitor(context.Background(), t.TempDir(), devtools.MonitorOptions{
		Kind:       "pid",
		Target:     "99999999",
		TimeoutSec: 2,
		IntervalMs: 50,
	})
	if err != nil {
		t.Fatalf("Monitor default error: %v", err)
	}
	if defaultRes.Ephemeral {
		t.Fatalf("expected Ephemeral=false by default, got %+v", defaultRes)
	}
	defaultRaw, err := json.Marshal(defaultRes)
	if err != nil {
		t.Fatalf("marshal defaultRes: %v", err)
	}
	var defaultMap map[string]any
	if err := json.Unmarshal(defaultRaw, &defaultMap); err != nil {
		t.Fatalf("unmarshal defaultRes: %v", err)
	}
	if _, exists := defaultMap["ephemeral"]; exists {
		t.Fatalf("expected ephemeral omitted when false, got %+v", defaultMap)
	}
}
