package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func triggerDashboardEmergencyStop(t *testing.T, app *harness.Application) {
	t.Helper()
	const host = "127.0.0.1:8766"
	const origin = "http://" + host
	dash, err := app.NewDashboard(host, false)
	if err != nil {
		t.Fatalf("NewDashboard: %v", err)
	}
	req := localRequest(http.MethodPost, origin+"/emergency-stop", url.Values{"token": {dash.Token()}}.Encode())
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	dash.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("POST /emergency-stop returned %d: %s", w.Code, w.Body.String())
	}
}

func waitStopped(t *testing.T, d *dispatch.Dispatcher) {
	t.Helper()
	select {
	case <-d.StoppedChan():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dispatcher StoppedChan")
	}
}

func describeOperationNames(t *testing.T, app *harness.Application) []string {
	t.Helper()
	raw, err := app.Dispatch().Call(context.Background(), "describe", map[string]any{"compact": true})
	if err != nil {
		t.Fatalf("describe failed: %v", err)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("describe returned %T, want map[string]any", raw)
	}
	ops, ok := m["operations"].([]dispatch.Operation)
	if !ok {
		t.Fatalf("describe operations type %T, want []dispatch.Operation", m["operations"])
	}
	names := make([]string, 0, len(ops))
	for _, op := range ops {
		names = append(names, op.Name)
	}
	return names
}

func TestClearEmergencyStopConcurrentRaceAndRelatch(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app := runtimeFixture(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const host = "127.0.0.1:8766"
	const origin = "http://" + host
	dash, err := app.NewDashboard(host, false)
	if err != nil {
		t.Fatalf("NewDashboard: %v", err)
	}
	tokenForm := url.Values{"token": {dash.Token()}}.Encode()
	triggerStop := func() {
		req := localRequest(http.MethodPost, origin+"/emergency-stop", tokenForm)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		dash.ServeHTTP(w, req)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	const iterations = 12

	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				triggerStop()
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				_, _ = app.ClearEmergencyStop(ctx)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range iterations {
			app.Stop()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range iterations * 2 {
			_, _ = app.Health(ctx)
		}
	}()

	close(start)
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

	// Latch final emergency stop and ensure both dispatcher and durable job marker stay latched.
	triggerStop()
	waitStopped(t, app.Dispatch())

	if !app.Dispatch().IsStopped() {
		t.Fatal("expected dispatcher to be stopped after final EmergencyStop")
	}
	stopMarker := filepath.Join(app.Config().WorkspaceRoot, jobs.StoreRelPath, jobs.EmergencyStopFile)
	if _, statErr := os.Stat(stopMarker); statErr != nil {
		t.Fatalf("expected durable %s marker to remain present while stopped: %v", stopMarker, statErr)
	}
	if _, err := app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "shell_exec",
		"args": map[string]any{"command": "echo blocked"},
	}); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop while stopped, got %v", err)
	}
	if _, err := app.Jobs().Call(ctx, "job_start", map[string]any{
		"name":    "blocked-job",
		"command": "echo blocked",
	}); err == nil {
		t.Fatal("expected job_start to be rejected while stopped")
	}

	// Clear must restore both dispatcher and job admission cleanly.
	if _, err := app.ClearEmergencyStop(ctx); err != nil {
		t.Fatalf("ClearEmergencyStop failed: %v", err)
	}
	if app.Dispatch().IsStopped() {
		t.Fatal("expected dispatcher to be active after ClearEmergencyStop")
	}
	if _, statErr := os.Stat(stopMarker); !os.IsNotExist(statErr) {
		t.Fatalf("expected durable %s marker to be removed after ClearEmergencyStop, got err=%v", stopMarker, statErr)
	}
}

func TestClearEmergencyStopConcurrentCloseRace(t *testing.T) {
	for range 6 {
		cfg := config.Default()
		cfg.WorkspaceRoot = t.TempDir()
		cfg.DisableDesktop = true
		cfg.EnablePiExtensions = false
		app, err := harness.New(cfg, true)
		if err != nil {
			t.Fatalf("harness.New: %v", err)
		}

		triggerDashboardEmergencyStop(t, app)
		waitStopped(t, app.Dispatch())

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = app.ClearEmergencyStop(ctx)
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = app.Close()
		}()
		close(start)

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

		// Once Close has returned, ClearEmergencyStop must always fail and never swap dispatch.
		afterClose := app.Dispatch()
		if _, err := app.ClearEmergencyStop(context.Background()); err == nil {
			t.Fatal("expected ClearEmergencyStop to fail after Close")
		}
		if app.Dispatch() != afterClose {
			t.Fatal("ClearEmergencyStop swapped dispatcher after Close")
		}
	}
}

func TestUpdatePolicyLiveReloadsDescribeCatalogVisibility(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".harness")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("allow_machine_route = false\nallow_browser_cdp = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	cfg.AllowMachineRoute = false
	cfg.AllowBrowserCDP = false
	app := runtimeFixture(t, cfg)
	app.SetConfigPath(cfgPath)

	// Initially both operations are hidden from default describe listing.
	initialOps := describeOperationNames(t, app)
	if slices.Contains(initialOps, "machine_route") {
		t.Fatalf("expected machine_route hidden initially, got %v", initialOps)
	}
	if slices.Contains(initialOps, "browser_cdp") {
		t.Fatalf("expected browser_cdp hidden initially, got %v", initialOps)
	}

	// Enable both via SaveSettings live reload and confirm describe immediately exposes both.
	snap, err := app.SettingsSnapshot()
	if err != nil {
		t.Fatalf("SettingsSnapshot: %v", err)
	}
	res, err := app.SaveSettings(snap.Revision, map[string]any{
		"allow_machine_route": true,
		"allow_browser_cdp":   true,
	})
	if err != nil || !res.Valid {
		t.Fatalf("SaveSettings(enable both) failed: err=%v valid=%v", err, res.Valid)
	}

	enabledOps := describeOperationNames(t, app)
	if !slices.Contains(enabledOps, "machine_route") {
		t.Fatalf("expected machine_route visible in describe after live enable, got %v", enabledOps)
	}
	if !slices.Contains(enabledOps, "browser_cdp") {
		t.Fatalf("expected browser_cdp visible in describe after live enable, got %v", enabledOps)
	}

	// Disable machine_route via config.toml + ReloadConfig while keeping browser_cdp enabled.
	if err := os.WriteFile(cfgPath, []byte("allow_machine_route = false\nallow_browser_cdp = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	mixedOps := describeOperationNames(t, app)
	if slices.Contains(mixedOps, "machine_route") {
		t.Fatalf("expected machine_route hidden after ReloadConfig disable, got %v", mixedOps)
	}
	if !slices.Contains(mixedOps, "browser_cdp") {
		t.Fatalf("expected browser_cdp still visible after ReloadConfig, got %v", mixedOps)
	}

	// Reloading visibility while EmergencyStop is latched must NOT resurrect the stopped dispatcher,
	// and the updated visibility must take effect once ClearEmergencyStop restores dispatch.
	triggerDashboardEmergencyStop(t, app)
	waitStopped(t, app.Dispatch())

	if err := os.WriteFile(cfgPath, []byte("allow_machine_route = false\nallow_browser_cdp = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig while stopped: %v", err)
	}
	if !app.Dispatch().IsStopped() {
		t.Fatal("ReloadConfig resurrected a stopped dispatcher")
	}
	if _, err := app.ClearEmergencyStop(context.Background()); err != nil {
		t.Fatalf("ClearEmergencyStop after ReloadConfig: %v", err)
	}
	finalOps := describeOperationNames(t, app)
	if slices.Contains(finalOps, "browser_cdp") {
		t.Fatalf("expected browser_cdp hidden after ClearEmergencyStop, got %v", finalOps)
	}
}

func TestClearEmergencyStopCannotResurrectAfterClose(t *testing.T) {
	cfg := config.Default()
	cfg.WorkspaceRoot = t.TempDir()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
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

func TestPausedCodeRunSurfacesMaxSyncTimeoutSec(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, jobs.StoreRelPath)
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, jobs.AdmissionGuardFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.DisableDesktop = true
	cfg.ExecutionMode = config.ModeHost
	cfg.AutoResumeUnclean = false
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatalf("harness.New: %v", err)
	}
	defer app.Close()

	text, failed := schemaCall(t, app, "code_run", map[string]any{
		"language":    "bash",
		"code":        "echo hello",
		"timeout_sec": 50,
	}, nil)
	if !failed {
		t.Fatalf("expected paused auto-promoted code_run to fail, got %s", text)
	}
	var errBody map[string]any
	if err := json.Unmarshal([]byte(text), &errBody); err != nil {
		t.Fatalf("unmarshal error payload %q: %v", text, err)
	}
	if errBody["ok"] != false || errBody["max_sync_timeout_sec"] != float64(45) || errBody["auto_promoted"] != true {
		t.Fatalf("expected structured max_sync_timeout_sec=45 + auto_promoted=true, got %+v", errBody)
	}
}
