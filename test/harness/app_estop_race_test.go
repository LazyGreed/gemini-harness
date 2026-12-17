package harness_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func newEstopTestApp(t *testing.T) *harness.Application {
	t.Helper()
	cfg := config.Default()
	cfg.WorkspaceRoot = t.TempDir()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return app
}

func TestEmergencyStopAndClearConcurrentRace(t *testing.T) {
	app := newEstopTestApp(t)
	defer app.Close()

	ctrl := app.EmergencyController()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	const iterations = 15

	// Concurrent EmergencyStop callers via EmergencyController.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				ctrl.EmergencyStop()
				runtime.Gosched()
			}
		}()
	}

	// Concurrent ClearEmergencyStop callers.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				_, _ = app.ClearEmergencyStop(ctx)
				runtime.Gosched()
			}
		}()
	}

	// Concurrent direct app.Stop() caller.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range iterations {
			app.Stop()
			runtime.Gosched()
		}
	}()

	// Concurrent reader checking dispatcher and health state.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range iterations * 2 {
			_ = ctrl.IsStopped()
			_, _ = app.Health(ctx)
			runtime.Gosched()
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("deadlock or timeout during concurrent EmergencyStop/Stop/ClearEmergencyStop")
	}

	// Wait for any in-flight stop callback, then verify deterministic final stop state.
	ctrl.EmergencyStop()
	select {
	case <-ctrl.StoppedChan():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StoppedChan after final EmergencyStop")
	}
	if !app.Dispatch().IsStopped() {
		t.Fatal("expected dispatcher to be stopped after final EmergencyStop")
	}
	if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo should-block"},
	}); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop while stopped, got %v", err)
	}
	if _, err := app.Jobs().Call(context.Background(), "job_start", map[string]any{
		"name":    "blocked-after-race",
		"command": "echo blocked",
	}); err == nil {
		t.Fatal("expected job_start to be rejected while stopped")
	}

	// Clear must recover cleanly and restore both dispatcher and job admission.
	if _, err := app.ClearEmergencyStop(context.Background()); err != nil {
		t.Fatalf("ClearEmergencyStop failed: %v", err)
	}
	if app.Dispatch().IsStopped() {
		t.Fatal("expected dispatcher to be active after ClearEmergencyStop")
	}
	if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo recovered"},
	}); err != nil {
		t.Fatalf("expected mutating act to succeed after ClearEmergencyStop, got %v", err)
	}
}

func TestClearEmergencyStopCannotResurrectAfterClose(t *testing.T) {
	app := newEstopTestApp(t)
	ctrl := app.EmergencyController()

	ctrl.EmergencyStop()
	select {
	case <-ctrl.StoppedChan():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StoppedChan")
	}
	stoppedDisp := app.Dispatch()

	if err := app.Close(); err != nil {
		t.Fatalf("app.Close: %v", err)
	}

	if _, err := app.ClearEmergencyStop(context.Background()); err == nil {
		t.Fatal("expected ClearEmergencyStop to fail after app.Close()")
	}
	if got := app.Dispatch(); got != stoppedDisp || !got.IsStopped() {
		t.Fatal("ClearEmergencyStop resurrected dispatcher after app.Close()")
	}
}

func TestEmergencyControllerClearConcurrentCloseRace(t *testing.T) {
	for range 5 {
		app := newEstopTestApp(t)
		ctrl := app.EmergencyController()
		ctrl.EmergencyStop()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = app.ClearEmergencyStop(ctx)
		}()
		go func() {
			defer wg.Done()
			_ = app.Close()
		}()

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			cancel()
			t.Fatal("deadlock or timeout racing ClearEmergencyStop against Close")
		}
		cancel()

		// Once Close() has returned, ClearEmergencyStop must never succeed or swap dispatch.
		afterClose := app.Dispatch()
		if _, err := app.ClearEmergencyStop(context.Background()); err == nil {
			t.Fatal("expected ClearEmergencyStop to fail after concurrent Close")
		}
		if app.Dispatch() != afterClose {
			t.Fatal("ClearEmergencyStop swapped dispatcher after concurrent Close")
		}
	}
}
