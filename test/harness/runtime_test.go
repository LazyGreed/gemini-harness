package harness_test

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

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestRuntimeCompactDesktopResponse(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = false
	cfg.StructuredOutput = true
	app := runtimeFixture(t, cfg)
	var jpegData bytes.Buffer
	if err := jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	capture := desktop.Content{Type: "image", MIMEType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(jpegData.Bytes())}
	app.Dispatch().SetRoute("desktop", func(_ context.Context, name string, _ map[string]any) (any, error) {
		if name == "cua_get_desktop_state" {
			return harness.DesktopResult{Result: desktop.Result{Content: []desktop.Content{capture}, StructuredContent: map[string]any{"fixture": "desktop"}}}, nil
		}
		return harness.DesktopResult{Result: desktop.Result{Content: []desktop.Content{{Type: "text", Text: "fixture failure"}}, IsError: true}}, nil
	})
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
			app.Dispatch().SetRoute("desktop", func(context.Context, string, map[string]any) (any, error) {
				return harness.DesktopResult{Result: desktop.Result{Content: test.content}}, nil
			})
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
	cfg := config.Default()
	cfg.WorkspaceRoot = t.TempDir()
	app := runtimeFixture(t, cfg)
	checkout := filepath.Join(cfg.WorkspaceRoot, "gemini-harness")
	if err := os.Mkdir(checkout, 0o700); err != nil {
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
	var described dispatch.Operation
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

func compactProjectImport(ctx context.Context, app *harness.Application) (any, error) {
	return app.Dispatch().Call(ctx, "act", map[string]any{
		"name": "project_manage", "args_json": `{"action":"upsert","repo_url":"https://github.com/LazyGreed/gemini-harness"}`,
	})
}

func TestRuntimeProjectImportRejectsCheckoutOverSandboxDepth(t *testing.T) {
	source := t.TempDir()
	initRuntimeRepo(t, source)
	gitRuntimeFixture(t, source, "remote", "add", "origin", "https://github.com/LazyGreed/gemini-harness.git")
	if err := os.MkdirAll(filepath.Join(source, strings.Repeat("d/", 128)), 0o700); err != nil {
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
	app := runtimeFixture(t, config.Default())
	ctx := context.Background()
	if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "workspace nesting exceeds inspection limit") {
		t.Fatalf("import over depth limit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Config().WorkspaceRoot, "gemini-harness")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected import changed destination: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(app.Config().WorkspaceRoot, ".harness", "compute-metadata.json"))
	if err != nil || bytes.Contains(body, []byte("gemini-harness/.git")) {
		t.Fatalf("rejected import changed masks: %q, %v", body, err)
	}
	if err := app.Compute().EnrollProjectMetadata(ctx, "gemini-harness", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "workspace nesting exceeds inspection limit") {
		t.Fatalf("import over depth limit with existing metadata mask: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Config().WorkspaceRoot, "gemini-harness")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected retry changed destination: %v", err)
	}
	result, err := app.Workflow().Call(ctx, "project_manage", nil)
	listing, ok := result.(map[string]any)
	if err != nil || !ok || listing["count"] != float64(0) {
		t.Fatalf("rejected imports changed project records: %v, %v", result, err)
	}
	t.Run("shell remains usable", func(t *testing.T) {
		if out, err := exec.Command("bwrap", "--unshare-user", "--uid", "0", "--gid", "0", "--ro-bind", "/", "/", "--", "true").CombinedOutput(); err != nil {
			t.Skipf("Bubblewrap namespace unavailable: %v %s", err, out)
		}
		call, err := app.Dispatch().Prepare("shell_exec", map[string]any{"command": "true"})
		if err != nil {
			t.Fatal(err)
		}
		value, err := app.Dispatch().Execute(ctx, call, false)
		if !dispatch.CallSucceeded(value, err) {
			t.Fatalf("shell after rejected import: %v, %v", value, err)
		}
	})
}

func TestRuntimeProjectImportAllowsLiveCompute(t *testing.T) {
	source := t.TempDir()
	initRuntimeRepo(t, source)
	gitRuntimeFixture(t, source, "remote", "add", "origin", "https://github.com/LazyGreed/gemini-harness.git")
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
	for _, name := range []string{"shell_exec", "code_run"} {
		t.Run(name, func(t *testing.T) {
			app := runtimeFixture(t, config.Default())
			ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			const script = `: > started; while [ ! -e release ]; do sleep 0.02; done`
			args := map[string]any{"command": script}
			if name == "code_run" {
				args = map[string]any{"code": script, "language": "shell"}
			}
			call, err := app.Dispatch().Prepare(name, args)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				value, err := app.Dispatch().Execute(ctx, call, false)
				if !dispatch.CallSucceeded(value, err) {
					err = fmt.Errorf("%s failed: %v, %v", name, value, err)
				}
				done <- err
			}()
			waitRuntimeMarker(t, filepath.Join(app.Config().WorkspaceRoot, "started"), done)
			if _, err := compactProjectImport(ctx, app); err != nil {
				t.Fatalf("import during live %s failed: %v", name, err)
			}
			if _, err := os.Stat(filepath.Join(app.Config().WorkspaceRoot, "gemini-harness")); err != nil {
				t.Fatalf("import during live %s did not publish checkout: %v", name, err)
			}
			if err := os.WriteFile(filepath.Join(app.Config().WorkspaceRoot, "release"), nil, 0o600); err != nil {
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
			if !app.TryLockProjectImport() {
				t.Fatal("completed project import retained its lock")
			}
			app.UnlockProjectImport()
		})
	}
}

func TestRuntimeProjectImportAllowsComputeAndJobAdmission(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "cloning")
	projectCloneFixture(t, fmt.Sprintf(": > %q\nexec sleep 15", marker))
	app := runtimeFixture(t, config.Default())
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
	} {
		value, err := app.Dispatch().Call(ctx, "act", map[string]any{"name": tc.tool, "args_json": tc.args})
		if !dispatch.CallSucceeded(value, err) {
			t.Errorf("%s during clone failed: %v, %v", tc.tool, value, err)
		}
	}
	var jobReply struct {
		Content []struct{ Text string }
		IsError bool
	}
	appRPC(t, app, "tools/call", map[string]any{
		"name":      "act",
		"arguments": map[string]any{"name": "job_start", "args_json": `{"command":"true"}`},
	}, &jobReply)
	if jobReply.IsError || len(jobReply.Content) == 0 {
		t.Errorf("job_start during clone failed: %+v", jobReply)
	}
	if _, err := compactProjectImport(ctx, app); err == nil || !strings.Contains(err.Error(), "another GitHub project import is in progress; retry when it finishes") {
		t.Errorf("concurrent project import during clone: %v", err)
	}
	for _, name := range []string{"file_tree", "project_manage"} {
		if _, err := app.Dispatch().Call(ctx, "inspect", map[string]any{"name": name}); err != nil {
			t.Errorf("%s during clone: %v", name, err)
		}
	}
	app.Dispatch().EmergencyStop()
	select {
	case err := <-done:
		if err == nil || (!errors.Is(err, context.Canceled) && err.Error() != "workflow manager stopped") {
			t.Fatalf("emergency stop did not cancel clone: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("clone and emergency stop waited for each other")
	}
	if !app.TryLockProjectImport() {
		t.Fatal("canceled clone retained its project import lock")
	}
	app.UnlockProjectImport()
}

func TestRuntimeProjectImportAllowsDetachedJobs(t *testing.T) {
	source := t.TempDir()
	initRuntimeRepo(t, source)
	gitRuntimeFixture(t, source, "remote", "add", "origin", "https://github.com/LazyGreed/gemini-harness.git")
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
	cfg := config.Default()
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
			"command": `: > job-started; exec sleep 60`, "timeout_sec": 60,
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
	t.Cleanup(app.Dispatch().EmergencyStop)
	importCtx, importCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer importCancel()
	if _, err := compactProjectImport(importCtx, app); err != nil {
		t.Fatalf("import failed with active detached job: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkspaceRoot, "gemini-harness")); err != nil {
		t.Fatalf("import with active detached job did not publish checkout: %v", err)
	}
	if _, err := app.Jobs().Call(jobs.WithOwner(importCtx, "fixture:another-principal"), "job_control", map[string]any{"job_id": active["id"], "action": "kill"}); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeWorkflowReadsAfterStop(t *testing.T) {
	app := runtimeFixture(t, config.Default())
	const task = "retained-workflow-task"
	_, err := app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "task_manage", "args_json": `{"action":"create","task_id":"retained-workflow-task","title":"Retained workflow task"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://127.0.0.1:8766"
	dash, err := app.NewDashboard("127.0.0.1:8766", false)
	if err != nil {
		t.Fatal(err)
	}
	req := localRequest(http.MethodPost, origin+"/emergency-stop", url.Values{"token": {dash.Token()}}.Encode())
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	dash.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("emergency stop returned HTTP %d", w.Code)
	}
	select {
	case <-app.Dispatch().StoppedChan():
	case <-time.After(5 * time.Second):
		t.Fatal("emergency stop did not finish")
	}
	w = httptest.NewRecorder()
	dash.ServeHTTP(w, localRequest(http.MethodGet, origin+"/", ""))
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
	_, err = app.Dispatch().Call(context.Background(), "act", map[string]any{
		"name": "task_manage", "args_json": `{"action":"create","title":"Must stay blocked"}`,
	})
	if !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("mutation after emergency stop returned %v", err)
	}
}

func TestRuntimeListenerHost(t *testing.T) {
	cfg := config.Default()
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
		app.Gateway().ServeHTTP(w, localRequest(http.MethodGet, "http://"+tc.authority+"/.well-known/oauth-protected-resource", ""))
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
			cfg := config.Default()
			listener, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			cfg.Host, cfg.Port = host, listener.Addr().(*net.TCPAddr).Port
			app := runtimeFixture(t, cfg)
			server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: app.Gateway()}}
			server.Start()
			t.Cleanup(server.Close)

			metadata := filepath.Join(app.Config().WorkspaceRoot, ".harness", "private", "google-verification.json")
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
						if err := os.WriteFile(metadata, []byte(tc.document), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					var report bytes.Buffer
					exit, err := harness.Doctor(context.Background(), app.Config(), false, true, &report)
					if err != nil || exit != tc.exit {
						t.Fatalf("Doctor exit %d, want %d, error %v: %s", exit, tc.exit, err, &report)
					}
					var result struct {
						LocalHTTP struct{ Checks map[string]harness.HTTPCheck } `json:"local_http"`
					}
					if err := json.Unmarshal(report.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					checks := result.LocalHTTP.Checks
					if registry := checks[harness.GoogleConnectedAppsPath]; registry.Status != tc.status || registry.OK != (tc.exit == 0) || !checks["/mcp (unauth)"].OK {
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
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.DisableDesktop = false
	cfg.Port = listener.Addr().(*net.TCPAddr).Port
	app := runtimeFixture(t, cfg)
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: app.Gateway()}}
	server.Start()
	t.Cleanup(server.Close)

	check := func(noDesktop, wantSkip bool, wantExit int) {
		t.Helper()
		var report bytes.Buffer
		exit, err := harness.Doctor(context.Background(), app.Config(), false, noDesktop, &report)
		if err != nil || exit != wantExit {
			t.Fatalf("Doctor exit %d, want %d, error %v: %s", exit, wantExit, err, &report)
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
	if err := os.WriteFile(driver, []byte("unsafe fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(driver, 0o777); err != nil {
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
		if harness.GoogleMetadataOK(resp) {
			t.Errorf("accepted registry response %d %s", tc.status, tc.body)
		}
		resp.Body.Close()
	}
}

func TestRuntimeV2TaskArgument(t *testing.T) {
	enabled := true
	cfg := config.Default()
	cfg.EnableWorkflowV2 = &enabled
	app := runtimeFixture(t, cfg)
	for name, args := range map[string]map[string]any{
		"v2_verify_stream":      {"stream_id": "app", "worktree_path": ".wt/task/app", "base_ref": "base", "write_globs_csv": "cmd/**", "check_commands_json": `["true"]`},
		"v2_verify_integration": {"integration_ref": "integration", "check_commands_json": `["true"]`},
		"v2_record_verdict":     {"stream_id": "app", "verdict": "NOT RUN", "gui_evidence_ids_csv": "gui-fixture"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := app.Dispatch().Prepare(name, args); err == nil || !strings.Contains(err.Error(), `missing argument "task_id"`) {
				t.Errorf("compact operation accepted absent task_id: %v", err)
			}
			op, _ := app.Dispatch().CatalogOperation(name)
			if tool := dispatch.GatewayTools([]dispatch.Operation{op})[0]; !slices.Contains(tool.Required, "task_id") {
				t.Error("legacy schema omitted required task_id")
			}
			args["task_id"] = "fixture"
			bound, err := app.Dispatch().Prepare(name, args)
			if err != nil || (name == "v2_record_verdict" && !slices.Equal(bound.Args["gui_evidence_ids"].([]any), []any{"gui-fixture"})) {
				t.Fatalf("valid arguments or GUI evidence IDs lost: %+v, %v", bound.Args, err)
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
		if got := harness.WorkflowTimeoutSeconds(tc.remaining, 4); got != tc.want {
			t.Errorf("timeout for %v = %d, want %d", tc.remaining, got, tc.want)
		}
	}
}

func TestRuntimeRepositoryRootsMustBeRelative(t *testing.T) {
	cfg := config.Default()
	for _, root := range []string{t.TempDir(), "../outside", ""} {
		cfg.RepositoryRoots = []string{root}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "workspace-relative") {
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
			if err := os.Mkdir(project, 0o700); err != nil {
				t.Fatal(err)
			}
			initRuntimeRepo(t, project)
			configPath := filepath.Join(workspace, "config.toml")
			if configured {
				if err := os.WriteFile(configPath, []byte(`repository_roots = ["project"]`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, _, err := config.Load(workspace, configPath, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			enabled := true
			cfg.EnableWorkflowV2 = &enabled
			app := runtimeFixture(t, cfg)
			ctx := context.Background()
			if _, err := app.Dispatch().Call(ctx, "act", map[string]any{"name": "task_manage", "args_json": `{"action":"create","task_id":"fixture","title":"Nested checkout","root_path":"project"}`}); err != nil {
				t.Fatal(err)
			}
			_, err = app.Dispatch().Call(ctx, "act", map[string]any{"name": "worktree_manage", "args_json": `{"action":"create","repo_path":"project","task_id":"fixture","stream_id":"app"}`})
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
		cfg, _, err := config.Load(workspace, "", func(key string) string {
			if key == "GEMINI_HARNESS_ALLOW_NETWORK" {
				return env
			}
			return ""
		})
		if err != nil || cfg.AllowNetwork != want {
			t.Fatalf("override %q: allow_network=%t, want %t, error %v", env, cfg.AllowNetwork, want, err)
		}
	}
	read("", true)
	read("false", false)
	path := filepath.Join(workspace, ".harness", "config.toml")
	cfg := config.Default()
	cfg.WorkspaceRoot, cfg.AllowNetwork = workspace, false
	if err := config.Write(cfg, path, false); err != nil {
		t.Fatal(err)
	}
	read("", false)
	read("true", true)
}

func TestRuntimeCommandNetworking(t *testing.T) {
	if _, err := exec.LookPath("/bin/bash"); err != nil {
		t.Skip("/bin/bash unavailable")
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

	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)
	for _, name := range []string{"shell_exec", "code_run", "job_start", "task_manage"} {
		_, err := app.Dispatch().Prepare(name, map[string]any{"allow_network": false})
		if err == nil || !strings.Contains(err.Error(), "unknown argument") {
			t.Fatalf("%s accepted a network override: %v", name, err)
		}
	}
	out := v020Call(t, app, "act", "shell_exec", map[string]any{"command": script})
	if out["exit_code"] != float64(0) {
		t.Fatalf("native shell_exec networking failed: %v", out)
	}
}

func TestRuntimeWorkflowDeadlines(t *testing.T) {
	cfg := config.Default()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.WorkspaceRoot = workspace
	cfg.DefaultTimeoutSec, cfg.MaxTimeoutSec = 1, 4
	initRuntimeRepo(t, workspace)
	worktree := filepath.Join(workspace, ".wt", "task", "app")
	gitRuntimeFixture(t, workspace, "worktree", "add", "--detach", "-q", worktree)
	app := harness.NewWorkflowTestApp(cfg)
	t.Run("workflow budget exceeds compute default", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		value, err := app.RunWorkflow(ctx, worktree, "sleep 2; printf finished", true)
		if output, ok := value.(map[string]any); err != nil || !ok || output["stdout"] != "finished" {
			t.Fatalf("command failed within workflow budget: %v, %v", value, err)
		}
	})
	t.Run("compute maximum stops the command", func(t *testing.T) {
		capped := cfg
		capped.MaxTimeoutSec = 2
		app := harness.NewWorkflowTestApp(capped)
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		started := time.Now()
		value, err := app.RunWorkflow(ctx, worktree, "sleep 5", true)
		output, ok := value.(map[string]any)
		if err == nil || !ok || output["timed_out"] != true || time.Since(started) < 2*time.Second || ctx.Err() != nil {
			t.Fatalf("command did not terminate at the compute maximum: %v, %v, context %v", value, err, ctx.Err())
		}
	})
	t.Run("parent deadline stops the command", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		value, err := app.RunWorkflow(ctx, worktree, "printf started; sleep 5", true)
		output, ok := value.(map[string]any)
		if err == nil || !ok || output["timed_out"] != true || output["stdout"] != "started" || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("command did not terminate at the parent deadline: %v, %v, context %v", value, err, ctx.Err())
		}
	})
}
