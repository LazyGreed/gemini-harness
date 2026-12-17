package dispatch_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestCatalogHygieneAndAliases(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.WorkspaceRoot = t.TempDir()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	d := app.Dispatch()
	ctx := context.Background()

	// 1. project alias accepted on project_id (should not fail with unknown argument "project").
	for _, tc := range []struct {
		tool string
		name string
		args map[string]any
	}{
		{"inspect", "workspace_bootstrap", map[string]any{"project": "unknown-proj"}},
		{"inspect", "file_tree", map[string]any{"project": "unknown-proj"}},
		{"inspect", "file_search", map[string]any{"pattern": "x", "project": "unknown-proj"}},
		{"inspect", "semantic_nav", map[string]any{"action": "status", "project": "unknown-proj"}},
		{"inspect", "session_handoff", map[string]any{"project": "unknown-proj", "path": "."}},
		{"inspect", "repo_map", map[string]any{"project": "unknown-proj"}},
	} {
		_, err := d.Call(ctx, tc.tool, map[string]any{"name": tc.name, "args": tc.args})
		if err != nil && strings.Contains(err.Error(), "unknown argument") {
			t.Errorf("%s rejected alias in %+v: %v", tc.name, tc.args, err)
		}
	}

	// Verify all 15 ops define project_id in catalog.
	projectAliasOps := []string{
		"workspace_bootstrap", "file_read", "file_edit", "file_search", "file_tree",
		"git_ops", "shell_exec", "test_run", "semantic_nav", "session_handoff",
		"job_start", "job_inspect", "pty_session", "apply_patch", "repo_map",
	}
	for _, opName := range projectAliasOps {
		op, ok := d.CatalogOperation(opName)
		if !ok {
			t.Fatalf("missing catalog operation %q", opName)
		}
		if _, ok := op.Arguments["project_id"]; !ok {
			t.Errorf("%s missing project_id argument", opName)
		}
	}

	// 2. code_run signature includes project_id, stdin, max_output_chars.
	codeArgs := dispatch.CodeSignature().Arguments
	for _, k := range []string{"project_id", "stdin", "max_output_chars"} {
		if _, ok := codeArgs[k]; !ok {
			t.Errorf("CodeSignature missing %q", k)
		}
	}

	// 3. file_search context_lines & output_mode.
	fsOp, _ := d.CatalogOperation("file_search")
	if arg, ok := fsOp.Arguments["context_lines"]; !ok || arg.Type != "integer" {
		t.Errorf("file_search context_lines invalid: %+v", arg)
	}
	if arg, ok := fsOp.Arguments["output_mode"]; !ok || !slices.Contains(arg.Enum, "files") || !slices.Contains(arg.Enum, "count") {
		t.Errorf("file_search output_mode invalid: %+v", arg)
	}

	// 4. shell_exec new args.
	shOp, _ := d.CatalogOperation("shell_exec")
	for k, wantType := range map[string]string{
		"login_shell":      "boolean",
		"stdin":            "string",
		"max_output_chars": "integer",
		"merge_stderr":     "boolean",
	} {
		if arg, ok := shOp.Arguments[k]; !ok || arg.Type != wantType {
			t.Errorf("shell_exec %s: got %+v, want type %s", k, arg, wantType)
		}
	}

	// 5. pty_session exec action + data + command.
	ptyOp, _ := d.CatalogOperation("pty_session")
	if _, ok := ptyOp.Actions["exec"]; !ok {
		t.Errorf("pty_session missing exec action: %+v", ptyOp.Actions)
	}
	for _, k := range []string{"command", "data"} {
		if _, ok := ptyOp.Arguments[k]; !ok {
			t.Errorf("pty_session missing arg %q", k)
		}
	}

	// 6. skill_manage: query/scope/compact present, install_git removed.
	skOp, _ := d.CatalogOperation("skill_manage")
	if _, hasDead := skOp.Actions["install_git"]; hasDead {
		t.Errorf("skill_manage still contains dead install_git action")
	}
	for k, wantType := range map[string]string{
		"query":   "string",
		"scope":   "string",
		"compact": "boolean",
	} {
		if arg, ok := skOp.Arguments[k]; !ok || arg.Type != wantType {
			t.Errorf("skill_manage %s: got %+v, want type %s", k, arg, wantType)
		}
	}

	// 7. job_control wait_sec is number.
	jcOp, _ := d.CatalogOperation("job_control")
	if arg, ok := jcOp.Arguments["wait_sec"]; !ok || arg.Type != "number" {
		t.Errorf("job_control wait_sec: got %+v, want type number", arg)
	}

	// 8. browser_cdp inline_image.
	brOp, _ := d.CatalogOperation("browser_cdp")
	if arg, ok := brOp.Arguments["inline_image"]; !ok || arg.Type != "boolean" {
		t.Errorf("browser_cdp inline_image: got %+v, want type boolean", arg)
	}

	// 9. context_mode regex & line_numbers.
	cmOp, _ := d.CatalogOperation("context_mode")
	if arg, ok := cmOp.Arguments["regex"]; !ok || arg.Type != "boolean" || arg.Default != false {
		t.Errorf("context_mode regex invalid: %+v", arg)
	}
	if arg, ok := cmOp.Arguments["line_numbers"]; !ok || arg.Type != "boolean" || arg.Default != true {
		t.Errorf("context_mode line_numbers invalid: %+v", arg)
	}

	// 10. session_handoff full arg.
	shfOp, _ := d.CatalogOperation("session_handoff")
	if arg, ok := shfOp.Arguments["full"]; !ok || arg.Type != "boolean" || arg.Default != false {
		t.Errorf("session_handoff full invalid: %+v", arg)
	}

	// 11. codemode description advertises real helpers (no pruned pipeline()).
	cmodeOp, ok := d.CatalogOperation("codemode")
	if !ok {
		t.Fatalf("missing catalog operation %q", "codemode")
	}
	if strings.Contains(cmodeOp.Description, "pipeline()") {
		t.Errorf("codemode catalog description must not advertise pruned pipeline(): %q", cmodeOp.Description)
	}
	for _, want := range []string{"selectFields()", "select_fields()", "select()"} {
		if !strings.Contains(cmodeOp.Description, want) {
			t.Errorf("codemode catalog description missing %q: %q", want, cmodeOp.Description)
		}
	}
}

func TestDescribeCompactTruncationAndActionSchemas(t *testing.T) {
	cfg := config.Default()
	cfg.ExecutionMode = config.ModeHost
	cfg.WorkspaceRoot = t.TempDir()
	cfg.DisableDesktop = true
	cfg.EnablePiExtensions = false
	app, err := harness.New(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	d := app.Dispatch()
	res, err := d.Call(context.Background(), "describe", map[string]any{"compact": true})
	if err != nil {
		t.Fatalf("describe compact: %v", err)
	}
	wire := toWireMap(t, res)
	ops := wire["operations"].([]any)
	for _, raw := range ops {
		op := raw.(map[string]any)
		desc, _ := op["description"].(string)
		if utf8.RuneCountInString(desc) > 80 {
			t.Errorf("describe(compact=true) op %v description exceeds 80 runes (%d): %q", op["name"], utf8.RuneCountInString(desc), desc)
		}
	}

	// Verify describe OutputSchema allows pi_extensions in listed branch.
	descSchema := toWireMap(t, dispatch.Operation{Name: "describe"}.OutputSchema())
	anyOf, _ := descSchema["anyOf"].([]any)
	if len(anyOf) == 0 {
		t.Fatalf("expected anyOf in describe OutputSchema, got %+v", descSchema)
	}
	listed, _ := anyOf[0].(map[string]any)
	listedProps, _ := listed["properties"].(map[string]any)
	if _, ok := listedProps["pi_extensions"]; !ok {
		t.Fatalf("expected pi_extensions allowed in describe OutputSchema listed properties, got %+v", listedProps)
	}

	// Verify semantic_nav action schemas all include project_id.
	for _, action := range []string{"affected_files", "dependencies", "references", "refresh", "symbols"} {
		schema, err := d.Call(context.Background(), "describe", map[string]any{"name": "semantic_nav", "action": action})
		if err != nil {
			t.Fatalf("describe semantic_nav(%s): %v", action, err)
		}
		w := toWireMap(t, schema)
		inSchema, _ := w["input_schema"].(map[string]any)
		props, _ := inSchema["properties"].(map[string]any)
		if _, ok := props["project_id"]; !ok {
			t.Errorf("semantic_nav(%s) schema missing project_id: %+v", action, props)
		}
	}

	// Verify new action-scoped schemas exist for browser_cdp, pty_session, lsp_query, machine_route, context_mode.
	actionChecks := []struct {
		op     string
		action string
		want   string
	}{
		{"browser_cdp", "screenshot", "inline_image"},
		{"pty_session", "exec", "command"},
		{"lsp_query", "definition", "line"},
		{"machine_route", "exec", "command"},
		{"context_mode", "query", "regex"},
		{"context_mode", "read_range", "line_numbers"},
	}
	for _, tc := range actionChecks {
		schema, err := d.Call(context.Background(), "describe", map[string]any{"name": tc.op, "action": tc.action})
		if err != nil {
			t.Fatalf("describe %s(%s): %v", tc.op, tc.action, err)
		}
		w := toWireMap(t, schema)
		inSchema, _ := w["input_schema"].(map[string]any)
		props, _ := inSchema["properties"].(map[string]any)
		if _, ok := props[tc.want]; !ok {
			t.Errorf("%s(%s) action schema missing %q: %+v", tc.op, tc.action, tc.want, props)
		}
	}

	// Verify skill_manage(install_git) is not in action schemas.
	if _, err := d.Call(context.Background(), "describe", map[string]any{"name": "skill_manage", "action": "install_git"}); err == nil || !strings.Contains(err.Error(), "unknown action") {
		t.Errorf("expected unknown action error for skill_manage(install_git), got err=%v", err)
	}
}
