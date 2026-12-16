package harness_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
)

func TestGitSearchJobsAndPiExtIntegration(t *testing.T) {
	t.Run("catalog", func(t *testing.T) {
		cfg := config.Default()
		cfg.WorkspaceRoot = t.TempDir()
		cfg.DisableDesktop = true
		cfg.EnablePiExtensions = false
		app := runtimeFixture(t, cfg)

		gitOps, ok := app.Dispatch().CatalogOperation("git_ops")
		if !ok || gitOps.Backend() != "gitops" {
			t.Fatalf("git_ops missing or misrouted: %+v", gitOps)
		}
		for _, action := range []string{"status", "diff", "log"} {
			if readOnly, exists := gitOps.Actions[action]; !exists || !readOnly {
				t.Fatalf("git_ops %s must be read-only: %v", action, gitOps.Actions)
			}
		}
		for _, action := range []string{"branch", "commit"} {
			if readOnly, exists := gitOps.Actions[action]; !exists || readOnly {
				t.Fatalf("git_ops %s must be mutating: %v", action, gitOps.Actions)
			}
		}

		symbolSearch, ok := app.Dispatch().CatalogOperation("symbol_search")
		if !ok || symbolSearch.Backend() != "search" || !symbolSearch.ReadOnly {
			t.Fatalf("symbol_search missing, misrouted or mutating: %+v", symbolSearch)
		}
		if _, ok := symbolSearch.Arguments["query"]; !ok {
			t.Fatal("symbol_search missing query argument")
		}

		jobStart, _ := app.Dispatch().CatalogOperation("job_start")
		if priority, ok := jobStart.Arguments["priority"]; !ok || priority.Type != "integer" || priority.Required {
			t.Fatalf("job_start priority must be an optional integer: %+v", priority)
		}
		if project, ok := jobStart.Arguments["project_id"]; !ok || project.Type != "string" || project.Required {
			t.Fatalf("job_start project_id must be an optional string: %+v", project)
		}
		jobInspect, _ := app.Dispatch().CatalogOperation("job_inspect")
		if project, ok := jobInspect.Arguments["project_id"]; !ok || project.Type != "string" || project.Required {
			t.Fatalf("job_inspect project_id must be an optional string: %+v", project)
		}

		piOp, ok := app.Dispatch().CatalogOperation("pi_extensions")
		if !ok {
			t.Fatal("pi_extensions must stay registered for compat/status while enable_pi_extensions is false")
		}
		if len(piOp.Actions) != 2 || !piOp.Actions["compat"] || !piOp.Actions["status"] {
			t.Fatalf("disabled pi_extensions must expose only compat and status actions, got %+v", piOp.Actions)
		}
		if _, err := app.Dispatch().Call(context.Background(), "act", map[string]any{"name": "pi_extensions", "args": map[string]any{"action": "reload"}}); err == nil {
			t.Fatal("disabled pi_extensions must reject runtime-only reload action")
		}
	})

	t.Run("git search and jobs", func(t *testing.T) {
		root := t.TempDir()
		cfg := config.Default()
		cfg.WorkspaceRoot = root
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)
		initRuntimeRepo(t, root)
		gitRuntimeFixture(t, root, "config", "user.name", "Harness Test")
		gitRuntimeFixture(t, root, "config", "user.email", "harness@example.invalid")
		gitRuntimeFixture(t, root, "config", "commit.gpgsign", "false")

		tracked := filepath.Join(root, "tracked.txt")
		if err := os.WriteFile(tracked, []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".harness/\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRuntimeFixture(t, root, "add", "tracked.txt", ".gitignore")
		gitRuntimeFixture(t, root, "-c", "user.name=Harness Test", "-c", "user.email=harness@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "seed")

		status := v020Call(t, app, "inspect", "git_ops", map[string]any{"action": "status"})
		if status["head"] == "" || status["clean"] != true {
			t.Fatalf("unexpected git_ops status: %+v", status)
		}

		if err := os.WriteFile(tracked, []byte("two\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		diff := v020Call(t, app, "inspect", "git_ops", map[string]any{"action": "diff", "paths_csv": "tracked.txt"})
		text, _ := diff["text"].(string)
		if !strings.Contains(text, "two") || !strings.Contains(text, "tracked.txt") {
			t.Fatalf("unexpected git_ops diff: %+v", diff)
		}
		logRes := v020Call(t, app, "inspect", "git_ops", map[string]any{"action": "log", "max_count": 1})
		if entries, _ := logRes["entries"].([]any); len(entries) != 1 {
			t.Fatalf("unexpected git_ops log: %+v", logRes)
		}

		gitRuntimeFixture(t, root, "add", "tracked.txt")
		commit := v020Call(t, app, "act", "git_ops", map[string]any{"action": "commit", "message": "change"})
		if commit["subject"] != "change" || commit["commit"] == "" {
			t.Fatalf("unexpected git_ops commit: %+v", commit)
		}
		branch := v020Call(t, app, "act", "git_ops", map[string]any{"action": "branch", "branch_action": "create", "name": "feature"})
		if branch["created"] != "feature" {
			t.Fatalf("unexpected git_ops branch: %+v", branch)
		}

		if err := os.WriteFile(filepath.Join(root, "greet.go"), []byte("package fixture\n\nfunc Greet(name string) string { return name }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		found := v020Call(t, app, "inspect", "symbol_search", map[string]any{"query": "^Greet$", "regex": true, "mode": "go"})
		matches, _ := found["matches"].([]any)
		if len(matches) != 1 {
			t.Fatalf("unexpected symbol_search result: %+v", found)
		}
		match, _ := matches[0].(map[string]any)
		if match["symbol"] != "Greet" || match["kind"] != "func" {
			t.Fatalf("unexpected symbol_search match: %+v", match)
		}

		proj := v020Call(t, app, "act", "project_manage", map[string]any{"action": "upsert", "name": "alpha", "root_path": "."})
		projRow, _ := proj["project"].(map[string]any)
		projectID, _ := projRow["project_id"].(string)
		if projectID == "" {
			t.Fatalf("project_manage did not return project_id: %+v", proj)
		}
		job := v020Call(t, app, "act", "job_start", map[string]any{"command": "true", "project_id": projectID, "priority": 7})
		jobID, _ := job["id"].(string)
		if jobID == "" {
			t.Fatalf("job_start did not return an id: %+v", job)
		}
		v020Call(t, app, "inspect", "job_control", map[string]any{"job_id": jobID, "action": "wait"})
		list := v020Call(t, app, "inspect", "job_inspect", map[string]any{"project_id": projectID, "tail_lines": 0})
		if list["project_id"] != projectID || list["count"] != float64(1) {
			t.Fatalf("unexpected project-scoped job list: %+v", list)
		}
		jobs, _ := list["jobs"].([]any)
		if len(jobs) != 1 {
			t.Fatalf("unexpected project-scoped jobs: %+v", jobs)
		}
		row, _ := jobs[0].(map[string]any)
		if row["project_id"] != projectID || row["priority"] != float64(7) {
			t.Fatalf("job priority or project scope lost: %+v", row)
		}
	})

	t.Run("pi extensions enabled", func(t *testing.T) {
		cfg := config.Default()
		cfg.WorkspaceRoot = t.TempDir()
		cfg.DisableDesktop = true
		cfg.EnablePiExtensions = true
		cfg.PiExtensionPaths = []string{}
		app := runtimeFixture(t, cfg)

		if app.PiExt() == nil {
			t.Fatal("piext manager was not initialized")
		}
		if _, ok := app.Dispatch().CatalogOperation("pi_extensions"); !ok {
			t.Fatal("pi_extensions missing from enabled catalog")
		}
		health, err := app.Health(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if health.(map[string]any)["pi_extensions_enabled"] != true {
			t.Fatalf("health did not report enabled Pi extensions: %+v", health)
		}

		result := v020Call(t, app, "inspect", "pi_extensions", map[string]any{"action": "status"})
		status, _ := result["status"].(map[string]any)
		if result["ok"] != true || status["execution_mode"] != "sandbox" || status["sandboxed"] != false || status["runtime"] == "" {
			t.Fatalf("unexpected pi_extensions status: %+v", result)
		}

		data := app.DashboardData(context.Background())
		if !data.PiExtensionsEnabled || data.PiExt.ExecutionMode != "sandbox" {
			t.Fatalf("dashboard data did not surface Pi extensions: %+v", data.PiExt)
		}

		handler, err := app.NewDashboard("127.0.0.1:8766", true)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8766/", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		page := recorder.Body.String()
		if recorder.Code != http.StatusOK || !strings.Contains(page, "Pi Extensions") || !strings.Contains(page, "/action/piext/reload") {
			t.Fatalf("Pi Extensions panel missing from Control Center: HTTP %d", recorder.Code)
		}
	})

	t.Run("git_ops nested repo_path", func(t *testing.T) {
		root := t.TempDir()
		sub := filepath.Join(root, "subrepo")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		initRuntimeRepo(t, sub)
		cfg := config.Default()
		cfg.WorkspaceRoot = root
		cfg.DisableDesktop = true
		app := runtimeFixture(t, cfg)

		status := v020Call(t, app, "inspect", "git_ops", map[string]any{"action": "status", "repo_path": "subrepo"})
		if status["branch"] == "" {
			t.Fatalf("nested git_ops status failed: %+v", status)
		}
		if _, err := app.Dispatch().Call(context.Background(), "inspect", map[string]any{
			"name": "git_ops", "args": map[string]any{"action": "status", "repo_path": "../escape"},
		}); err == nil {
			t.Fatal("expected workspace escape error for repo_path=../escape")
		}
	})
}
