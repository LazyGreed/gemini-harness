package harness_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func callAsPrincipal(t *testing.T, app *harness.Application, principal, route, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      route,
			"arguments": map[string]any{"name": name, "args": args},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := localRequest(http.MethodPost, harness.LocalURL(app.Config())+"/mcp", string(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if principal != "" {
		req.Header.Set("X-Harness-Principal", principal)
	}
	w := httptest.NewRecorder()
	app.Gateway().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("principal=%q %s/%s HTTP %d: %s", principal, route, name, w.Code, w.Body.String())
	}
	var rpcResp struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rpcResp); err != nil || len(rpcResp.Error) != 0 {
		t.Fatalf("principal=%q %s/%s RPC error=%s decode=%v", principal, route, name, rpcResp.Error, err)
	}
	if len(rpcResp.Result.Content) != 1 {
		t.Fatalf("principal=%q %s/%s unexpected content blocks: %d", principal, route, name, len(rpcResp.Result.Content))
	}
	text := rpcResp.Result.Content[0].Text
	if rpcResp.Result.IsError {
		return nil, text, true
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("principal=%q %s/%s decode body %q: %v", principal, route, name, text, err)
	}
	return out, text, false
}

func TestContinuationPrincipalBindingPreventsSpoofing(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.TrustedProxy = true
	app := runtimeFixture(t, cfg)

	// 1. Spoofing source_account on create is rejected.
	if _, text, isErr := callAsPrincipal(t, app, "acct-mallory", "act", "account_continuation", map[string]any{
		"action":         "create",
		"source_account": "acct-a",
		"target_account": "acct-b",
		"project_id":     "proj-sec",
		"summary":        "spoofed create",
	}); !isErr || !strings.Contains(text, "unauthorized") {
		t.Fatalf("expected unauthorized error on spoofed create, isErr=%v text=%q", isErr, text)
	}

	// 2. Legitimate create by acct-a defaults source_account to principal when omitted.
	created, text, isErr := callAsPrincipal(t, app, "acct-a", "act", "account_continuation", map[string]any{
		"action":         "create",
		"target_account": "acct-b",
		"project_id":     "proj-sec",
		"summary":        "legitimate handoff from acct-a to acct-b",
	})
	if isErr {
		t.Fatalf("legitimate create failed: %s", text)
	}
	bundle := created["bundle"].(map[string]any)
	bundleID := bundle["id"].(string)
	if bundle["source_account"] != "acct-a" {
		t.Fatalf("expected source_account=acct-a, got %v", bundle["source_account"])
	}

	// 3. Unrelated principal cannot get, list, consume, or revoke the bundle.
	if _, text, isErr := callAsPrincipal(t, app, "acct-mallory", "inspect", "account_continuation", map[string]any{
		"action":          "get",
		"continuation_id": bundleID,
	}); !isErr || !strings.Contains(text, "unauthorized") {
		t.Fatalf("expected unauthorized error on mallory get, isErr=%v text=%q", isErr, text)
	}

	malloryList, text, isErr := callAsPrincipal(t, app, "acct-mallory", "inspect", "account_continuation", map[string]any{
		"action": "list",
	})
	if isErr {
		t.Fatalf("mallory list failed: %s", text)
	}
	if malloryList["count"].(float64) != 0 {
		t.Fatalf("expected 0 bundles visible to mallory, got %+v", malloryList)
	}

	if _, text, isErr := callAsPrincipal(t, app, "acct-mallory", "act", "account_continuation", map[string]any{
		"action":          "consume",
		"continuation_id": bundleID,
		"actor_account":   "acct-b",
	}); !isErr || !strings.Contains(text, "unauthorized") {
		t.Fatalf("expected unauthorized error on spoofed consume, isErr=%v text=%q", isErr, text)
	}

	if _, text, isErr := callAsPrincipal(t, app, "acct-mallory", "act", "account_continuation", map[string]any{
		"action":          "revoke",
		"continuation_id": bundleID,
		"actor_account":   "acct-a",
	}); !isErr || !strings.Contains(text, "unauthorized") {
		t.Fatalf("expected unauthorized error on spoofed revoke, isErr=%v text=%q", isErr, text)
	}

	// 4. Target principal acct-b can list, get, and consume (without passing actor_account).
	listB, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "account_continuation", map[string]any{
		"action": "list",
	})
	if isErr || listB["count"].(float64) != 1 {
		t.Fatalf("expected acct-b to see 1 bundle, isErr=%v res=%+v text=%q", isErr, listB, text)
	}
	if _, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "account_continuation", map[string]any{
		"action":          "get",
		"continuation_id": bundleID,
	}); isErr {
		t.Fatalf("acct-b get failed: %s", text)
	}
	consumed, text, isErr := callAsPrincipal(t, app, "acct-b", "act", "account_continuation", map[string]any{
		"action":          "consume",
		"continuation_id": bundleID,
	})
	if isErr || consumed["bundle"].(map[string]any)["status"] != "consumed" {
		t.Fatalf("acct-b consume failed: isErr=%v res=%+v text=%q", isErr, consumed, text)
	}

	// 5. Source principal acct-a can revoke a second bundle.
	created2, text, isErr := callAsPrincipal(t, app, "acct-a", "act", "account_continuation", map[string]any{
		"action":         "create",
		"target_account": "acct-b",
		"project_id":     "proj-sec",
		"summary":        "second handoff to revoke",
	})
	if isErr {
		t.Fatalf("second create failed: %s", text)
	}
	bundleID2 := created2["bundle"].(map[string]any)["id"].(string)
	revoked, text, isErr := callAsPrincipal(t, app, "acct-a", "act", "account_continuation", map[string]any{
		"action":          "revoke",
		"continuation_id": bundleID2,
	})
	if isErr || revoked["bundle"].(map[string]any)["status"] != "revoked" {
		t.Fatalf("acct-a revoke failed: isErr=%v res=%+v text=%q", isErr, revoked, text)
	}
}

func TestContextModeCrossPrincipalIsolation(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	cfg.TrustedProxy = true
	app := runtimeFixture(t, cfg)

	// Principal A indexes an entry directly.
	idxA, text, isErr := callAsPrincipal(t, app, "acct-a", "act", "context_mode", map[string]any{
		"action":  "index",
		"source":  "private/a",
		"content": "acct_a_confidential_secret_line_1\nline_2\n",
	})
	if isErr {
		t.Fatalf("acct-a index failed: %s", text)
	}
	entryIDA := idxA["entry"].(map[string]any)["id"].(string)

	// Principal A also triggers auto-indexed output via shell_exec.
	largeA, text, isErr := callAsPrincipal(t, app, "acct-a", "act", "shell_exec", map[string]any{
		"command": `i=1; while [ "$i" -le 180 ]; do echo "acct-a-shell-secret-line-$i payload-xyz-secret"; i=$((i+1)); done`,
	})
	if isErr {
		t.Fatalf("acct-a shell_exec failed: %s", text)
	}
	autoIDA, _ := largeA["context_id"].(string)
	if autoIDA == "" {
		t.Fatalf("expected auto-indexed context_id from shell_exec, got %+v", largeA)
	}

	// Principal B cannot list, get, read_range, query, or delete Principal A's entries.
	listB, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "context_mode", map[string]any{
		"action": "list",
	})
	if isErr {
		t.Fatalf("acct-b list failed: %s", text)
	}
	if listB["count"].(float64) != 0 {
		t.Fatalf("expected 0 entries visible to acct-b, got %+v", listB)
	}

	for _, targetID := range []string{entryIDA, autoIDA} {
		if _, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "context_mode", map[string]any{
			"action":   "get",
			"entry_id": targetID,
		}); !isErr {
			t.Fatalf("expected acct-b get(%s) to fail, got %q", targetID, text)
		}
		if _, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "context_mode", map[string]any{
			"action":     "read_range",
			"entry_id":   targetID,
			"start_line": 1,
			"end_line":   5,
		}); !isErr {
			t.Fatalf("expected acct-b read_range(%s) to fail, got %q", targetID, text)
		}
		if _, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "context_mode", map[string]any{
			"action":   "query",
			"query":    "secret",
			"entry_id": targetID,
		}); !isErr {
			t.Fatalf("expected acct-b explicit query(%s) to fail, got %q", targetID, text)
		}
		if _, text, isErr := callAsPrincipal(t, app, "acct-b", "act", "context_mode", map[string]any{
			"action":   "delete",
			"entry_id": targetID,
		}); !isErr {
			t.Fatalf("expected acct-b delete(%s) to fail, got %q", targetID, text)
		}
	}

	qB, text, isErr := callAsPrincipal(t, app, "acct-b", "inspect", "context_mode", map[string]any{
		"action": "query",
		"query":  "secret",
	})
	if isErr {
		t.Fatalf("acct-b unscoped query failed: %s", text)
	}
	resB := qB["result"].(map[string]any)
	if hits, _ := resB["hits"].([]any); len(hits) != 0 {
		t.Fatalf("expected 0 unscoped query hits for acct-b, got %+v", hits)
	}

	// Principal A can still list and read both of its entries.
	listA, text, isErr := callAsPrincipal(t, app, "acct-a", "inspect", "context_mode", map[string]any{
		"action": "list",
	})
	if isErr || listA["count"].(float64) != 2 {
		t.Fatalf("expected acct-a to see 2 entries, isErr=%v res=%+v text=%q", isErr, listA, text)
	}
}
