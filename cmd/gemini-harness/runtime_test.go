package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func runtimeFixture(t *testing.T, cfg config) *application {
	t.Helper()
	if cfg.WorkspaceRoot == "" {
		cfg.WorkspaceRoot = t.TempDir()
	}
	cfg.AllowGPU = false
	app, err := newApplication(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.close(); err != nil {
			t.Error(err)
		}
	})
	return app
}

func localRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	return req
}

func appRPC(t *testing.T, app *application, method string, params map[string]any, result any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.gateway.Credentials()
	if err != nil {
		t.Fatal(err)
	}
	req := localRequest(http.MethodPost, localURL(app.cfg)+"/mcp", string(body))
	req.Header.Set("Authorization", "Bearer "+credentials["operator_bearer_token"])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	app.gateway.ServeHTTP(w, req)
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || len(response.Error) != 0 {
		t.Fatalf("%s returned HTTP %d, RPC error %s, decode error %v", method, w.Code, response.Error, err)
	}
	if err := json.Unmarshal(response.Result, result); err != nil {
		t.Fatalf("decode %s result: %v", method, err)
	}
}

func TestRuntimeCompactDesktopResponse(t *testing.T) {
	cfg := defaultConfig()
	cfg.StructuredOutput = true
	app := runtimeFixture(t, cfg)
	var jpegData bytes.Buffer
	if err := jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	capture := desktop.Content{Type: "image", MIMEType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(jpegData.Bytes())}
	app.dispatch.routes["desktop"] = func(_ context.Context, name string, _ map[string]any) (any, error) {
		if name == "cua_get_desktop_state" {
			return desktopResult{desktop.Result{Content: []desktop.Content{capture}, StructuredContent: map[string]any{"fixture": "desktop"}}}, nil
		}
		return desktopResult{desktop.Result{Content: []desktop.Content{{Type: "text", Text: "fixture failure"}}, IsError: true}}, nil
	}
	var result desktop.Result
	appRPC(t, app, "tools/call", map[string]any{"name": "inspect", "arguments": map[string]any{"name": "cua_get_desktop_state"}}, &result)
	if result.IsError || !slices.Equal(result.Content, []desktop.Content{capture}) || result.StructuredContent["fixture"] != "desktop" {
		t.Fatalf("image, structured content or success status lost in compact response: %d blocks, structured %v, isError %v", len(result.Content), result.StructuredContent, result.IsError)
	}
	result = desktop.Result{}
	appRPC(t, app, "tools/call", map[string]any{"name": "inspect", "arguments": map[string]any{"name": "cua_get_screen_size"}}, &result)
	if !result.IsError || !slices.Equal(result.Content, []desktop.Content{{Type: "text", Text: "fixture failure"}}) || result.StructuredContent["result"] != "fixture failure" {
		t.Fatalf("failed desktop result lost in compact response: %+v", result)
	}
	for _, test := range []struct {
		name, want string
		content    []desktop.Content
	}{
		{"object text", `{"title":"Fixture"}`, []desktop.Content{{Type: "text", Text: ` {"title":"Fixture"} `}}},
		{"plain text", `{"result":"Fixture\nTitle"}`, []desktop.Content{{Type: "text", Text: "Fixture\nTitle"}}},
		{"multiple text blocks", `{"result":"Fixture\nTitle"}`, []desktop.Content{{Type: "text", Text: "Fixture"}, capture, {Type: "text", Text: "Title"}}},
		{"image only", `{}`, []desktop.Content{capture}},
	} {
		t.Run(test.name, func(t *testing.T) {
			app.dispatch.routes["desktop"] = func(context.Context, string, map[string]any) (any, error) {
				return desktopResult{desktop.Result{Content: test.content}}, nil
			}
			var reply struct {
				Content           []desktop.Content
				StructuredContent json.RawMessage
				IsError           bool
			}
			appRPC(t, app, "tools/call", map[string]any{"name": "inspect", "arguments": map[string]any{
				"name": "cua_page", "args": map[string]any{"action": "get_text", "session_id": "fixture"},
			}}, &reply)
			if reply.IsError || !slices.Equal(reply.Content, test.content) || string(reply.StructuredContent) != test.want {
				t.Fatalf("unexpected fallback response: %d content blocks, structured %s, isError %t", len(reply.Content), reply.StructuredContent, reply.IsError)
			}
		})
	}
}

func TestRuntimeProjectRegistration(t *testing.T) {
	cfg := defaultConfig()
	cfg.WorkspaceRoot = t.TempDir()
	app := runtimeFixture(t, cfg)
	checkout := filepath.Join(cfg.WorkspaceRoot, "gemini-harness")
	if err := os.Mkdir(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	initRuntimeRepo(t, checkout)
	gitRuntimeFixture(t, checkout, "remote", "add", "origin", "https://github.com/LazyGreed/gemini-harness.git")
	var tools struct {
		Tools []struct{ Name, Description string }
	}
	appRPC(t, app, "tools/list", map[string]any{}, &tools)
	if !slices.ContainsFunc(tools.Tools, func(tool struct{ Name, Description string }) bool {
		return tool.Name == "act" && strings.Contains(tool.Description, "project_manage") && strings.Contains(tool.Description, "repo_url")
	}) {
		t.Fatal("compact act schema does not advertise GitHub project registration")
	}
	toolCall := func(name string, args map[string]any, value any) {
		t.Helper()
		var result struct {
			Content []struct{ Text string }
			IsError bool
		}
		appRPC(t, app, "tools/call", map[string]any{"name": name, "arguments": args}, &result)
		if result.IsError || len(result.Content) != 1 {
			t.Fatalf("%s returned %+v", name, result)
		}
		if err := json.Unmarshal([]byte(result.Content[0].Text), value); err != nil {
			t.Fatalf("decode %s result: %v", name, err)
		}
	}
	var described operation
	toolCall("describe", map[string]any{"name": "project_manage"}, &described)
	projectSchema := decodeTestSchema(t, described.InputSchema)
	properties := projectSchema["properties"].(map[string]any)
	repoURL, _ := properties["repo_url"].(map[string]any)
	required, _ := projectSchema["required"].([]any)
	if repoURL["type"] != "string" || slices.Contains(required, "repo_url") || !strings.Contains(described.Description, "without shell access or an existing folder") {
		t.Fatalf("missing URL upsert schema: %+v", described)
	}
	var registered struct {
		Project struct {
			ID   string `json:"project_id"`
			Root string `json:"root_path"`
		}
	}
	toolCall("act", map[string]any{
		"name": "project_manage", "args_json": `{"action":"upsert","repo_url":"https://github.com/LazyGreed/gemini-harness"}`,
	}, &registered)
	if registered.Project.ID == "" || registered.Project.Root != "gemini-harness" {
		t.Fatalf("URL upsert did not register the checkout: %+v", registered)
	}
	body, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ".harness", "compute-metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	if err := json.Unmarshal(body, &paths); err != nil || !slices.Contains(paths, "gemini-harness/.git") {
		t.Fatalf("URL upsert did not persist the metadata mask: %q, %v", body, err)
	}
}

func compactProjectImport(ctx context.Context, app *application) (any, error) {
	return app.dispatch.call(ctx, "act", map[string]any{
		"name": "project_manage", "args_json": `{"action":"upsert","repo_url":"https://github.com/LazyGreed/gemini-harness"}`,
	})
}

func waitRuntimeMarker(t *testing.T, path string, done <-chan error) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("call finished before creating marker: %v", err)
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", path)
		case <-tick.C:
		}
	}
}

func projectCloneFixture(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRuntimeProjectImportRejectsCheckoutOverSandboxDepth(t *testing.T) {
	source := t.TempDir()
	initRuntimeRepo(t, source)
	gitRuntimeFixture(t, source, "remote", "add", "origin", "https://github.com/LazyGreed/gemini-harness.git")
	// The last directory fits when scanned at depth zero, but the published slug adds a level.
	if err := os.MkdirAll(filepath.Join(source, strings.Repeat("d/", 128)), 0700); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	projectCloneFixture(t, fmt.Sprintf(`for arg do
    if [ "$arg" = clone ]; then
        exec cp -R %q checkout
    fi
    if [ "$arg" = -C ]; then
        break
    fi
done
exec %q "$@"`, source, git))
	app := runtimeFixture(t, defaultConfig())
	ctx := context.Background()
	if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "workspace nesting exceeds sandbox inspection limit") {
		t.Fatalf("import over depth limit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.cfg.WorkspaceRoot, "gemini-harness")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected import changed destination: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(app.cfg.WorkspaceRoot, ".harness", "compute-metadata.json"))
	if err != nil || bytes.Contains(body, []byte("gemini-harness/.git")) {
		t.Fatalf("rejected import changed masks: %q, %v", body, err)
	}
	if err := app.compute.EnrollProjectMetadata(ctx, "gemini-harness", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "workspace nesting exceeds sandbox inspection limit") {
		t.Fatalf("import over depth limit with existing metadata mask: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.cfg.WorkspaceRoot, "gemini-harness")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected retry changed destination: %v", err)
	}
	result, err := app.workflow.Call(ctx, "project_manage", nil)
	listing, ok := result.(map[string]any)
	if err != nil || !ok || listing["count"] != float64(0) {
		t.Fatalf("rejected imports changed project records: %v, %v", result, err)
	}
	t.Run("shell remains usable", func(t *testing.T) {
		if out, err := exec.Command("bwrap", "--unshare-user", "--uid", "0", "--gid", "0", "--ro-bind", "/", "/", "--", "true").CombinedOutput(); err != nil {
			t.Skipf("Bubblewrap namespace unavailable: %v %s", err, out)
		}
		call, err := app.dispatch.prepare("shell_exec", map[string]any{"command": "true"})
		if err != nil {
			t.Fatal(err)
		}
		value, err := app.dispatch.execute(ctx, call, false)
		if !callSucceeded(value, err) {
			t.Fatalf("shell after rejected import: %v, %v", value, err)
		}
	})
}

func TestRuntimeProjectImportRejectsLiveCompute(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("Bubblewrap is unavailable")
	}
	if out, err := exec.Command("bwrap", "--unshare-user", "--uid", "0", "--gid", "0", "--ro-bind", "/", "/", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("Bubblewrap namespace unavailable: %v %s", err, out)
	}
	projectCloneFixture(t, "exit 99")
	for _, name := range []string{"shell_exec", "code_run"} {
		t.Run(name, func(t *testing.T) {
			app := runtimeFixture(t, defaultConfig())
			ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			const script = `: > started; while [ ! -e release ]; do sleep 0.02; done`
			args := map[string]any{"command": script}
			if name == "code_run" {
				args = map[string]any{"code": script, "language": "shell"}
			}
			call, err := app.dispatch.prepare(name, args)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				value, err := app.dispatch.execute(ctx, call, false)
				if !callSucceeded(value, err) {
					err = fmt.Errorf("%s failed: %v, %v", name, value, err)
				}
				done <- err
			}()
			waitRuntimeMarker(t, filepath.Join(app.cfg.WorkspaceRoot, "started"), done)
			if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "shell, code or job admission is active") {
				t.Fatalf("import during live %s: %v", name, err)
			}
			if _, err := os.Stat(filepath.Join(app.cfg.WorkspaceRoot, "gemini-harness")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("blocked import changed destination: %v", err)
			}
			if err := os.WriteFile(filepath.Join(app.cfg.WorkspaceRoot, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if !app.projectImport.TryLock() {
				t.Fatal("completed compute call retained its admission lock")
			}
			app.projectImport.Unlock()
		})
	}
}

func TestRuntimeProjectImportBlocksComputeAndJobAdmission(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "cloning")
	projectCloneFixture(t, fmt.Sprintf(": > %q\nexec sleep 15", marker))
	app := runtimeFixture(t, defaultConfig())
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := compactProjectImport(ctx, app)
		done <- err
	}()
	waitRuntimeMarker(t, marker, done)
	for _, tc := range []struct{ tool, args string }{
		{"shell_exec", `{"command":"true"}`},
		{"code_run", `{"code":"true","language":"shell"}`},
		{"job_start", `{"command":"true"}`},
	} {
		_, err := app.dispatch.call(ctx, "act", map[string]any{"name": tc.tool, "args_json": tc.args})
		if !errors.Is(err, errProjectImportBusy) {
			t.Errorf("%s during clone: %v", tc.tool, err)
		}
	}
	for _, name := range []string{"file_tree", "project_manage"} {
		if _, err := app.dispatch.call(ctx, "inspect", map[string]any{"name": name}); err != nil {
			t.Errorf("%s during clone: %v", name, err)
		}
	}
	app.dispatch.emergencyStop()
	select {
	case err := <-done:
		if err == nil || (!errors.Is(err, context.Canceled) && err.Error() != "workflow manager stopped") {
			t.Fatalf("emergency stop did not cancel clone: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("clone and emergency stop waited for each other")
	}
	if !app.projectImport.TryRLock() {
		t.Fatal("canceled clone retained its admission lock")
	}
	app.projectImport.RUnlock()
}

func TestRuntimeProjectImportRejectsDetachedJobs(t *testing.T) {
	projectCloneFixture(t, "exit 99")
	cfg := defaultConfig()
	cfg.WorkspaceRoot = t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	owner := jobs.WithOwner(ctx, "fixture:another-principal")
	manager, err := jobs.NewWithOptions(cfg.WorkspaceRoot, func(ctx context.Context, args map[string]any) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args["command"].(string))
		cmd.Dir = cfg.WorkspaceRoot
		return cmd, nil
	}, jobs.Options{MaxRunning: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	start := func() map[string]any {
		t.Helper()
		value, err := manager.Call(owner, "job_start", map[string]any{
			"command": `: > job-started; exec sleep 10`, "timeout_sec": 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		return value.(map[string]any)
	}
	active := start()
	waitRuntimeMarker(t, filepath.Join(cfg.WorkspaceRoot, "job-started"), nil)
	queued := start()
	queueState, err := manager.Call(owner, "job_inspect", map[string]any{"job_id": queued["id"]})
	if err != nil || queueState.(map[string]any)["status"] != "queued" {
		t.Fatalf("second job should stay queued: %v, %v", queueState, err)
	}
	if _, err := manager.Call(owner, "job_control", map[string]any{"job_id": queued["id"], "action": "kill"}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	app := runtimeFixture(t, cfg)
	t.Cleanup(app.dispatch.emergencyStop)
	if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "workspace has queued or active jobs") || strings.Contains(err.Error(), active["id"].(string)) {
		t.Fatalf("import did not reject restored cross-principal job safely: %v", err)
	}
	if _, err := app.jobs.Call(owner, "job_control", map[string]any{"job_id": active["id"], "action": "kill"}); err != nil {
		t.Fatal(err)
	}
	if err := app.jobs.CheckIdle(); err != nil {
		t.Fatalf("stopped job still blocks registration: %v", err)
	}
}

func TestRuntimeWorkflowReadsAfterStop(t *testing.T) {
	app := runtimeFixture(t, defaultConfig())
	const task = "retained-workflow-task"
	_, err := app.dispatch.call(context.Background(), "act", map[string]any{
		"name": "task_manage", "args_json": `{"action":"create","task_id":"retained-workflow-task","title":"Retained workflow task"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://127.0.0.1:8766"
	handler, err := newDashboard("127.0.0.1:8766", app.dispatch, app.dashboardData)
	if err != nil {
		t.Fatal(err)
	}
	req := localRequest(http.MethodPost, origin+"/emergency-stop", url.Values{"token": {handler.(*dashboard).token}}.Encode())
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("emergency stop returned HTTP %d", w.Code)
	}
	select {
	case <-app.dispatch.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("emergency stop did not finish")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, localRequest(http.MethodGet, origin+"/", ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Retained workflow task") || !strings.Contains(w.Body.String(), "Emergency stop engaged") {
		t.Errorf("dashboard lost task or stop state (HTTP %d)", w.Code)
	}
	var resource struct {
		Contents []struct{ Text string }
	}
	appRPC(t, app, "resources/read", map[string]any{"uri": "harness://tasks"}, &resource)
	if len(resource.Contents) != 1 || !strings.Contains(resource.Contents[0].Text, task) {
		t.Errorf("task resource lost task data: %+v", resource)
	}
	_, err = app.dispatch.call(context.Background(), "act", map[string]any{
		"name": "task_manage", "args_json": `{"action":"create","title":"Must stay blocked"}`,
	})
	if !errors.Is(err, errEmergencyStop) {
		t.Fatalf("mutation after emergency stop returned %v", err)
	}
}

func TestRuntimeListenerHost(t *testing.T) {
	cfg := defaultConfig()
	cfg.Host = "127.0.0.2"
	app := runtimeFixture(t, cfg)
	for _, tc := range []struct {
		authority string
		want      int
	}{
		{"127.0.0.2:8765", http.StatusOK},
		{"127.0.0.2:8764", http.StatusForbidden},
		{"127.0.0.3:8765", http.StatusForbidden},
	} {
		w := httptest.NewRecorder()
		app.gateway.ServeHTTP(w, localRequest(http.MethodGet, "http://"+tc.authority+"/.well-known/oauth-protected-resource", ""))
		if w.Code != tc.want {
			t.Errorf("Host %s returned HTTP %d, want %d", tc.authority, w.Code, tc.want)
		}
		if w.Code == http.StatusOK && !strings.Contains(w.Body.String(), cfg.PublicURL+"/mcp") {
			t.Errorf("unexpected advertised resource: %s", w.Body.String())
		}
	}
}

func TestRuntimeDoctorRegistry(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("Bubblewrap is unavailable")
	}
	for _, host := range []string{"127.0.0.1", "127.0.0.2"} {
		t.Run(host, func(t *testing.T) {
			cfg := defaultConfig()
			listener, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			cfg.Host, cfg.Port = host, listener.Addr().(*net.TCPAddr).Port
			app := runtimeFixture(t, cfg)
			server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: app.gateway}}
			server.Start()
			t.Cleanup(server.Close)

			metadata := filepath.Join(app.cfg.WorkspaceRoot, ".harness", "private", "google-verification.json")
			for _, tc := range []struct {
				name, document string
				status, exit   int
			}{
				{"unconfigured", "", http.StatusNotFound, 0},
				{"registered", `{"verified":true}`, http.StatusOK, 0},
				{"invalid file", `{} {}`, http.StatusInternalServerError, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if tc.document != "" {
						if err := os.WriteFile(metadata, []byte(tc.document), 0600); err != nil {
							t.Fatal(err)
						}
					}
					var report bytes.Buffer
					exit, err := doctor(context.Background(), app.cfg, false, true, &report)
					if err != nil || exit != tc.exit {
						t.Fatalf("doctor exit %d, want %d, error %v: %s", exit, tc.exit, err, &report)
					}
					var result struct {
						LocalHTTP struct{ Checks map[string]httpCheck } `json:"local_http"`
					}
					if err := json.Unmarshal(report.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					checks := result.LocalHTTP.Checks
					if registry := checks[googleConnectedAppsPath]; registry.Status != tc.status || registry.OK != (tc.exit == 0) || !checks["/mcp (unauth)"].OK {
						t.Fatalf("unexpected registry or unauthenticated MCP check: %v", checks)
					}
					if !checks["/mcp (auth initialize)"].OK {
						t.Fatalf("operator bearer probe failed on %s: %v", host, checks)
					}
				})
			}
		})
	}
}

func TestDoctorOptionalDesktop(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("Bubblewrap is unavailable")
	}
	bin := t.TempDir()
	if err := os.Symlink(bwrap, filepath.Join(bin, "bwrap")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cfg := defaultConfig()
	cfg.Port = listener.Addr().(*net.TCPAddr).Port
	app := runtimeFixture(t, cfg)
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: app.gateway}}
	server.Start()
	t.Cleanup(server.Close)

	check := func(noDesktop, wantSkip bool, wantExit int) {
		t.Helper()
		var report bytes.Buffer
		exit, err := doctor(context.Background(), app.cfg, false, noDesktop, &report)
		if err != nil || exit != wantExit {
			t.Fatalf("doctor exit %d, want %d, error %v: %s", exit, wantExit, err, &report)
		}
		var result struct {
			Desktop map[string]any `json:"desktop"`
			Driver  map[string]any `json:"cua_driver"`
		}
		if err := json.Unmarshal(report.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if (result.Desktop["skipped"] == true) != wantSkip || (result.Driver["skipped"] == true) != wantSkip {
			t.Fatalf("driver and desktop skipped = %v, %v, want %t", result.Driver, result.Desktop, wantSkip)
		}
		if !wantSkip && (result.Desktop["error"] == nil || result.Driver["error"] == nil) {
			t.Fatalf("expected desktop and driver errors: %s", &report)
		}
	}
	check(false, true, 0)

	driver := filepath.Join(bin, "cua-driver")
	if err := os.WriteFile(driver, []byte("unsafe fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(driver, 0777); err != nil {
		t.Fatal(err)
	}
	check(false, false, 1)
	check(true, true, 0)

	if err := os.Remove(driver); err != nil {
		t.Fatal(err)
	}
	server.Close()
	check(false, false, 1)
}

func TestRuntimeDoctorRejectsBadRegistryResponse(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusNotFound, `{"error":"not_found"}`},
		{http.StatusNotFound, `{"error":"not_configured"} {}`},
		{http.StatusOK, `<html>proxy error</html>`},
		{http.StatusOK, `{"error":"not_configured"}`},
		{http.StatusBadGateway, `{"error":"not_configured"}`},
	} {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(tc.status)
		w.Body.WriteString(tc.body)
		resp := w.Result()
		if googleMetadataOK(resp) {
			t.Errorf("accepted registry response %d %s", tc.status, tc.body)
		}
		resp.Body.Close()
	}
}

func TestRuntimeV2TaskArgument(t *testing.T) {
	enabled := true
	cfg := defaultConfig()
	cfg.EnableWorkflowV2 = &enabled
	app := runtimeFixture(t, cfg)
	for name, args := range map[string]map[string]any{
		"v2_verify_stream":      {"stream_id": "app", "worktree_path": ".wt/task/app", "base_ref": "base", "write_globs_csv": "cmd/**", "check_commands_json": `["true"]`},
		"v2_verify_integration": {"integration_ref": "integration", "check_commands_json": `["true"]`},
		"v2_record_verdict":     {"stream_id": "app", "verdict": "NOT RUN", "gui_evidence_ids_csv": "gui-fixture"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := app.dispatch.prepare(name, args); err == nil || !strings.Contains(err.Error(), `missing argument "task_id"`) {
				t.Errorf("compact operation accepted absent task_id: %v", err)
			}
			if tool := gatewayTools([]operation{app.dispatch.catalog[name]})[0]; !slices.Contains(tool.Required, "task_id") {
				t.Error("legacy schema omitted required task_id")
			}
			args["task_id"] = "fixture"
			bound, err := app.dispatch.prepare(name, args)
			if err != nil || (name == "v2_record_verdict" && !slices.Equal(bound.args["gui_evidence_ids"].([]any), []any{"gui-fixture"})) {
				t.Fatalf("valid arguments or GUI evidence IDs lost: %+v, %v", bound.args, err)
			}
		})
	}
}

func TestWorkflowTimeoutSeconds(t *testing.T) {
	for _, tc := range []struct {
		remaining time.Duration
		want      int
	}{
		{-time.Second, 1},
		{time.Nanosecond, 1},
		{2 * time.Second, 2},
		{2*time.Second + time.Nanosecond, 3},
		{time.Minute, 4},
	} {
		if got := workflowTimeoutSeconds(tc.remaining, 4); got != tc.want {
			t.Errorf("timeout for %v = %d, want %d", tc.remaining, got, tc.want)
		}
	}
}

func initRuntimeRepo(t *testing.T, repo string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git is unavailable")
	}
	gitRuntimeFixture(t, repo, "init", "-q")
	gitRuntimeFixture(t, repo, "-c", "user.name=Harness Test", "-c", "user.email=harness@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
}

func gitRuntimeFixture(t *testing.T, repo string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v %s", args[0], err, out)
	}
}

func TestRuntimeRepositoryRootsMustBeRelative(t *testing.T) {
	cfg := defaultConfig()
	for _, root := range []string{t.TempDir(), "../outside", ""} {
		cfg.RepositoryRoots = []string{root}
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "workspace-relative") {
			t.Errorf("repository_roots accepted %q: %v", root, err)
		}
	}
}

func TestRuntimeWorktreeAdmission(t *testing.T) {
	for _, configured := range []bool{false, true} {
		name := "unconfigured"
		if configured {
			name = "configured"
		}
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			project := filepath.Join(workspace, "project")
			if err := os.Mkdir(project, 0700); err != nil {
				t.Fatal(err)
			}
			initRuntimeRepo(t, project)
			configPath := filepath.Join(workspace, "config.toml")
			if configured {
				if err := os.WriteFile(configPath, []byte(`repository_roots = ["project"]`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, _, err := loadConfig(workspace, configPath, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			enabled := true
			cfg.EnableWorkflowV2 = &enabled
			app := runtimeFixture(t, cfg)
			ctx := context.Background()
			if _, err := app.dispatch.call(ctx, "act", map[string]any{"name": "task_manage", "args_json": `{"action":"create","task_id":"fixture","title":"Nested checkout","root_path":"project"}`}); err != nil {
				t.Fatal(err)
			}
			_, err = app.dispatch.call(ctx, "act", map[string]any{"name": "worktree_manage", "args_json": `{"action":"create","repo_path":"project","task_id":"fixture","stream_id":"app"}`})
			checkout := filepath.Join(project, ".wt", "fixture", "app")
			if configured {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(checkout, ".git")); err != nil {
					t.Fatal(err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "startup-reserved") {
					t.Fatalf("unexpected admission result for unconfigured repository: %v", err)
				}
				if _, err := os.Stat(checkout); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unconfigured checkout was created: %v", err)
				}
			}
		})
	}
}

func TestWorkspaceNetworkConfig(t *testing.T) {
	workspace := t.TempDir()
	read := func(env string, want bool) {
		t.Helper()
		cfg, _, err := loadConfig(workspace, "", func(key string) string {
			if key == "GEMINI_HARNESS_ALLOW_NETWORK" {
				return env
			}
			return ""
		})
		if err != nil || cfg.AllowNetwork != want {
			t.Fatalf("override %q: allow_network=%t, want %t, error %v", env, cfg.AllowNetwork, want, err)
		}
	}
	read("", false)
	read("true", true)
	path := filepath.Join(workspace, ".harness", "config.toml")
	cfg := defaultConfig()
	cfg.WorkspaceRoot, cfg.AllowNetwork = workspace, true
	if err := writeConfig(cfg, path, false); err != nil {
		t.Fatal(err)
	}
	read("", true)
	read("false", false)
}

func TestRuntimeCommandNetworking(t *testing.T) {
	if out, err := exec.Command("bwrap", "--unshare-user", "--ro-bind", "/", "/", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("Bubblewrap namespace unavailable: %v %s", err, out)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "network fixture")
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	script := fmt.Sprintf(`exec /bin/bash -c 'exec 3<>/dev/tcp/127.0.0.1/%d || exit 23
printf "GET / HTTP/1.0\r\n\r\n" >&3
/usr/bin/grep -q "network fixture" <&3'`, port)

	workspace := t.TempDir()
	initRuntimeRepo(t, workspace)
	baseBranch, err := exec.Command("git", "-C", workspace, "branch", "--show-current").Output()
	if err != nil {
		t.Fatal(err)
	}
	var app *application
	call := func(t *testing.T, route, name string, args map[string]any) map[string]any {
		t.Helper()
		if route != "" {
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			name, args = route, map[string]any{"name": name, "args_json": string(raw)}
		}
		var response struct {
			Content []struct{ Text string }
			IsError bool
		}
		appRPC(t, app, "tools/call", map[string]any{"name": name, "arguments": args}, &response)
		if response.IsError || len(response.Content) != 1 {
			t.Fatalf("%s: %+v", name, response)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(response.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	configPath := filepath.Join(workspace, ".harness", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		t.Fatal(err)
	}
	checks, err := json.Marshal([]string{script})
	if err != nil {
		t.Fatal(err)
	}
	const task = "net-fixture"
	var streamArgs, integrationArgs map[string]any
	for _, allowed := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow_network=%t", allowed), func(t *testing.T) {
			if err := os.WriteFile(configPath, fmt.Appendf(nil, "allow_network = %t\n", allowed), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := loadConfig(workspace, "", func(string) string { return "" })
			if err != nil || cfg.AllowNetwork != allowed {
				t.Fatalf("load allow_network=%t: %v, %v", allowed, cfg.AllowNetwork, err)
			}
			enabled := true
			cfg.EnableWorkflowV2 = &enabled
			app = runtimeFixture(t, cfg)
			if streamArgs == nil {
				call(t, "act", "task_manage", map[string]any{"action": "create", "task_id": task, "title": "Networking fixture"})
				stream := call(t, "act", "worktree_manage", map[string]any{"action": "create", "task_id": task, "stream_id": "command"})
				worktree := stream["worktree"].(string)
				base := strings.TrimSpace(string(baseBranch)) + "@" + stream["head"].(string)
				call(t, "act", "v2_stream_plan", map[string]any{"action": "define_stream", "task_id": task, "stream_id": "command", "base_ref": base, "write_globs_csv": "fixture"})
				if err := os.WriteFile(filepath.Join(worktree, "fixture"), []byte("tracked"), 0600); err != nil {
					t.Fatal(err)
				}
				gitRuntimeFixture(t, worktree, "add", "fixture")
				gitRuntimeFixture(t, worktree, "-c", "user.name=Harness Test", "-c", "user.email=harness@example.invalid", "commit", "-qm", "network fixture")
				stream = call(t, "inspect", "worktree_manage", map[string]any{"action": "verify", "path": worktree})
				streamArgs = map[string]any{
					"task_id": task, "stream_id": "command", "worktree_path": worktree, "base_ref": base,
					"expected_ref": stream["ref"], "write_globs_csv": "fixture", "check_commands_json": `["true"]`,
				}
				verified := call(t, "act", "v2_verify_stream", streamArgs)
				verdict := call(t, "act", "v2_record_verdict", map[string]any{
					"task_id": task, "stream_id": "command", "verdict": "PASS", "ref": stream["ref"], "base_ref": base,
					"reviewer_kind": "mechanical_only", "mechanical_evidence_id": verified["mechanical_evidence_id"],
				})
				if verdict["verdict"] != "PASS" {
					t.Fatalf("setup verdict: %v", verdict)
				}
				streamArgs["check_commands_json"] = string(checks)
				integration := call(t, "act", "worktree_manage", map[string]any{"action": "create", "task_id": task, "kind": "integration"})
				path := integration["worktree"].(string)
				gitRuntimeFixture(t, path, "merge", "--ff-only", stream["branch"].(string))
				integration = call(t, "inspect", "worktree_manage", map[string]any{"action": "verify", "path": path})
				integrationArgs = map[string]any{"task_id": task, "integration_ref": integration["ref"], "check_commands_json": string(checks)}
			}
			for _, name := range []string{"shell_exec", "code_run", "job_start", "task_manage", "v2_verify_stream", "v2_verify_integration"} {
				_, err := app.dispatch.prepare(name, map[string]any{"allow_network": !allowed})
				if err == nil || !strings.Contains(err.Error(), "unknown argument") {
					t.Fatalf("%s accepted a network override: %v", name, err)
				}
			}
			wantExit := float64(23)
			if allowed {
				wantExit = 0
			}
			foreground := []struct {
				route string
				name  string
				args  map[string]any
			}{
				{"act", "shell_exec", map[string]any{"command": script}},
				{"", "code_run", map[string]any{"code": script, "language": "shell"}},
			}
			for _, tool := range foreground {
				out := call(t, tool.route, tool.name, tool.args)
				if out["exit_code"] != wantExit || out["allow_network"] != allowed {
					t.Fatalf("%s: %v", tool.name, out)
				}
			}
			job := call(t, "act", "job_start", map[string]any{"command": script, "timeout_sec": 5})
			out := call(t, "inspect", "job_control", map[string]any{"job_id": job["id"], "action": "wait"})
			if out["exit_code"] != wantExit || out["allow_network"] != allowed {
				t.Fatalf("job: %v", out)
			}

			worker := call(t, "act", "task_manage", map[string]any{
				"action": "schedule", "task_id": task, "stream_id": "command", "expected_ref": streamArgs["expected_ref"], "command": script,
			})["session"].(map[string]any)
			for deadline := time.Now().Add(5 * time.Second); worker["status"] == "running" || worker["status"] == "queued"; {
				if time.Now().After(deadline) {
					t.Fatalf("worker did not finish: %v", worker)
				}
				time.Sleep(10 * time.Millisecond)
				worker = call(t, "inspect", "task_manage", map[string]any{"action": "session", "session_id": worker["session_id"]})["session"].(map[string]any)
			}
			result, ok := worker["result"].(map[string]any)
			if !ok || result["exit_code"] != wantExit || result["allow_network"] != allowed {
				t.Fatalf("worker: %v", worker)
			}
			for name, args := range map[string]map[string]any{"v2_verify_stream": streamArgs, "v2_verify_integration": integrationArgs} {
				verified := call(t, "act", name, args)
				evidence := verified["evidence"].(map[string]any)
				checks := evidence["checks"].([]any)
				check := checks[0].(map[string]any)["result"].(map[string]any)
				if verified["ok"] != allowed || check["allow_network"] != allowed || check["exit_code"] != wantExit {
					t.Fatalf("%s: %v", name, verified)
				}
			}
		})
	}
}

func TestRuntimeWorkflowDeadlines(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("Bubblewrap is unavailable")
	}
	if out, err := exec.Command("bwrap", "--unshare-user", "--uid", "0", "--gid", "0", "--ro-bind", "/", "/", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("Bubblewrap namespace unavailable: %v %s", err, out)
	}
	cfg := defaultConfig()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.WorkspaceRoot = workspace
	cfg.DefaultTimeoutSec, cfg.MaxTimeoutSec = 1, 4
	initRuntimeRepo(t, workspace)
	worktree := filepath.Join(workspace, ".wt", "task", "app")
	gitRuntimeFixture(t, workspace, "worktree", "add", "--detach", "-q", worktree)
	app := &application{cfg: cfg}
	t.Run("workflow budget exceeds compute default", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		value, err := app.runWorkflow(ctx, worktree, "sleep 2; printf finished", true)
		if output, ok := value.(map[string]any); err != nil || !ok || output["stdout"] != "finished" {
			t.Fatalf("command failed within workflow budget: %v, %v", value, err)
		}
	})
	t.Run("compute maximum stops the command", func(t *testing.T) {
		capped := cfg
		capped.MaxTimeoutSec = 2
		app := &application{cfg: capped}
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		started := time.Now()
		value, err := app.runWorkflow(ctx, worktree, "sleep 5", true)
		output, ok := value.(map[string]any)
		if err == nil || !ok || output["timed_out"] != true || time.Since(started) < 2*time.Second || ctx.Err() != nil {
			t.Fatalf("command did not terminate at the compute maximum: %v, %v, context %v", value, err, ctx.Err())
		}
	})
	t.Run("parent deadline stops the command", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		value, err := app.runWorkflow(ctx, worktree, "printf started; sleep 5", true)
		output, ok := value.(map[string]any)
		if err == nil || !ok || output["timed_out"] != true || output["stdout"] != "started" || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("command did not terminate at the parent deadline: %v, %v, context %v", value, err, ctx.Err())
		}
	})
}
