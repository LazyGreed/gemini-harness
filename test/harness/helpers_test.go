package harness_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"errors"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func runtimeFixture(t *testing.T, cfg config.Config) *harness.Application {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if cfg.WorkspaceRoot == "" {
		cfg.WorkspaceRoot = t.TempDir()
	}
	cfg.AllowGPU = false
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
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

func appRPC(t *testing.T, app *harness.Application, method string, params map[string]any, result any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.Gateway().Credentials()
	if err != nil {
		t.Fatal(err)
	}
	req := localRequest(http.MethodPost, harness.LocalURL(app.Config())+"/mcp", string(body))
	req.Header.Set("Authorization", "Bearer "+credentials["operator_bearer_token"])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	app.Gateway().ServeHTTP(w, req)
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

func listedSchemas(t *testing.T, app *harness.Application) map[string]json.RawMessage {
	t.Helper()
	var listing struct {
		Tools []struct {
			Name         string
			InputSchema  json.RawMessage
			OutputSchema json.RawMessage
			Annotations  map[string]any
			Title        json.RawMessage
		}
	}
	appRPC(t, app, "tools/list", map[string]any{}, &listing)
	schemas := make(map[string]json.RawMessage, len(listing.Tools))
	for _, tool := range listing.Tools {
		if _, exists := schemas[tool.Name]; exists {
			t.Fatalf("duplicate tool %s", tool.Name)
		}
		if _, exists := tool.Annotations["title"]; exists || tool.Title != nil {
			t.Fatalf("unexpected title for %s", tool.Name)
		}
		if app.Config().StructuredOutput {
			output := decodeTestSchema(t, tool.OutputSchema)
			if output["type"] != "object" {
				t.Fatalf("tool %s does not advertise an object output: %v", tool.Name, output)
			}
			if tool.Name == "describe" {
				named := output["anyOf"].([]any)[2].(map[string]any)
				required := named["required"].([]any)
				if !slices.Contains(required, "input_schema") || slices.Contains(required, "arguments") ||
					len(named["not"].(map[string]any)) == 0 {
					t.Fatalf("unexpected named describe output variant: %v", named)
				}
			}
		} else if len(tool.OutputSchema) != 0 {
			t.Fatalf("tool %s unexpectedly advertised outputSchema when structured_output=false: %s", tool.Name, tool.OutputSchema)
		}
		schemas[tool.Name] = tool.InputSchema
	}
	return schemas
}

func schemaCall(t *testing.T, app *harness.Application, name string, args map[string]any, out any) (string, bool) {
	t.Helper()
	var response struct {
		Content           []struct{ Text string }
		StructuredContent json.RawMessage
		IsError           bool
	}
	appRPC(t, app, "tools/call", map[string]any{"name": name, "arguments": args}, &response)
	if len(response.Content) != 1 {
		t.Fatalf("%s response had %d content blocks", name, len(response.Content))
	}
	text := response.Content[0].Text
	if app.Config().StructuredOutput {
		if string(response.StructuredContent) != text {
			t.Fatalf("%s structured content %s differs from JSON text %s", name, response.StructuredContent, text)
		}
	} else if len(response.StructuredContent) != 0 {
		t.Fatalf("%s unexpectedly returned structuredContent when structured_output=false: %s", name, response.StructuredContent)
	}
	if out != nil && (response.IsError || json.Unmarshal([]byte(text), out) != nil) {
		t.Fatalf("unexpected %s response: %s", name, text)
	}
	return text, response.IsError
}

func decodeTestSchema(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func v020Call(t *testing.T, app *harness.Application, route, name string, args map[string]any) map[string]any {
	t.Helper()
	var out map[string]any
	text, failed := schemaCall(t, app, route, map[string]any{"name": name, "args": args}, &out)
	if failed {
		t.Fatalf("%s %s failed: %s", route, name, text)
	}
	return out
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
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
