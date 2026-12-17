package dispatch_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func testCatalogMap(ops []dispatch.Operation) map[string]dispatch.Operation {
	m := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		m[op.Name] = op
	}
	return m
}

func newTestDispatcherWithConfig(cfg config.Config) *dispatch.Dispatcher {
	ops := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(60), cfg)
	cat := testCatalogMap(ops)
	published := dispatch.ToolSignatures("compact", cat)
	return dispatch.New(ops, published, nil, nil, nil)
}

func TestPruneDisabledOperations_FeatureFlagsAndProfiles(t *testing.T) {
	base := dispatch.HarnessCatalog(60)

	t.Run("default config hides disabled flags and adaptive_plan but keeps in catalog", func(t *testing.T) {
		cfg := config.Default()
		pruned := dispatch.PruneDisabledOperations(base, cfg)
		byName := testCatalogMap(pruned)

		for _, name := range []string{"team_board", "machine_route", "browser_cdp", "adaptive_plan"} {
			op, ok := byName[name]
			if !ok {
				t.Fatalf("expected %q to remain in catalog", name)
			}
			if !op.HideFromDescribe() {
				t.Errorf("expected %q to be hidden from describe under default config", name)
			}
		}
		for _, name := range []string{"file_read", "file_edit", "shell_exec", "git_ops", "test_run"} {
			op, ok := byName[name]
			if !ok {
				t.Fatalf("expected core op %q in catalog", name)
			}
			if op.HideFromDescribe() {
				t.Errorf("expected core op %q to be visible in describe", name)
			}
		}

		// Hidden ops remain directly callable via Prepare.
		d := newTestDispatcherWithConfig(cfg)
		if _, err := d.Prepare("team_board", map[string]any{"action": "status"}); err != nil {
			t.Errorf("expected hidden team_board to remain callable: %v", err)
		}
		if _, err := d.Prepare("machine_route", map[string]any{"action": "list"}); err != nil {
			t.Errorf("expected hidden machine_route to remain callable: %v", err)
		}
		if _, err := d.Prepare("browser_cdp", map[string]any{"action": "targets"}); err != nil {
			t.Errorf("expected hidden browser_cdp to remain callable: %v", err)
		}
	})

	t.Run("full profile exposes enabled ops including adaptive_plan", func(t *testing.T) {
		cfg := config.Default()
		cfg.ToolProfile = "full"
		cfg.EnableTeamBoard = true
		cfg.AllowMachineRoute = true
		cfg.AllowBrowserCDP = true

		byName := testCatalogMap(dispatch.PruneDisabledOperations(base, cfg))
		for _, name := range []string{"team_board", "machine_route", "browser_cdp", "adaptive_plan", "codemode", "monitor"} {
			op, ok := byName[name]
			if !ok {
				t.Fatalf("expected %q in catalog", name)
			}
			if op.HideFromDescribe() {
				t.Errorf("expected %q visible under full profile with flags enabled", name)
			}
		}
	})

	t.Run("standard profile hides only adaptive_plan when optional flags enabled", func(t *testing.T) {
		cfg := config.Default()
		cfg.ToolProfile = "standard"
		cfg.EnableTeamBoard = true
		cfg.AllowMachineRoute = true
		cfg.AllowBrowserCDP = true

		byName := testCatalogMap(dispatch.PruneDisabledOperations(base, cfg))
		if !byName["adaptive_plan"].HideFromDescribe() {
			t.Errorf("expected adaptive_plan hidden under standard profile")
		}
		for _, name := range []string{"team_board", "machine_route", "browser_cdp", "codemode", "monitor"} {
			if byName[name].HideFromDescribe() {
				t.Errorf("expected %q visible under standard profile when enabled", name)
			}
		}
	})

	t.Run("lean profile hides all non-core ops from describe", func(t *testing.T) {
		cfg := config.Default()
		cfg.ToolProfile = "lean"
		cfg.EnableTeamBoard = true
		cfg.AllowMachineRoute = true
		cfg.AllowBrowserCDP = true

		leanHidden := []string{
			"adaptive_plan", "artifact_manage", "resource_lock", "semantic_nav",
			"pty_session", "codemode", "monitor", "task_manage", "config_reload",
			"pi_extensions", "team_board", "machine_route", "browser_cdp",
		}
		d := newTestDispatcherWithConfig(cfg)
		raw, err := d.Call(context.Background(), "describe", map[string]any{})
		if err != nil {
			t.Fatalf("describe failed: %v", err)
		}
		resp := raw.(map[string]any)
		ops := resp["operations"].([]dispatch.Operation)
		listed := make(map[string]bool, len(ops))
		for _, op := range ops {
			listed[op.Name] = true
		}
		for _, hidden := range leanHidden {
			if listed[hidden] {
				t.Errorf("expected %q omitted from describe() under lean profile", hidden)
			}
		}
		for _, core := range []string{"file_read", "file_write", "file_edit", "file_search", "shell_exec", "git_ops", "test_run"} {
			if !listed[core] {
				t.Errorf("expected core op %q present in describe() under lean profile", core)
			}
		}
	})
}

func TestBuildArgsHintAndDescribePropagation(t *testing.T) {
	t.Run("ordering skips action and hidden and formats suffixes", func(t *testing.T) {
		op := dispatch.Operation{
			Name: "sample",
			Actions: map[string]bool{
				"list": true,
				"set":  false,
			},
			Arguments: map[string]dispatch.Argument{
				"action": {Type: "string", Default: "list"},
				"secret": {Type: "string", Hidden: true},
				"z_req":  {Type: "string", Required: true},
				"a_req":  {Type: "string", Required: true},
				"b_def":  {Type: "integer", Default: 42},
				"a_def":  {Type: "boolean", Default: false},
				"empty":  {Type: "string", Default: ""},
				"z_opt":  {Type: "string"},
				"a_opt":  {Type: "string"},
			},
		}
		got := op.BuildArgsHint()
		want := `a_req*, z_req*, a_def=false, b_def=42, empty="", a_opt?, z_opt?`
		if got != want {
			t.Fatalf("BuildArgsHint() = %q, want %q", got, want)
		}
	})

	t.Run("caps cleanly at 120 chars on token boundary", func(t *testing.T) {
		args := map[string]dispatch.Argument{}
		for _, name := range []string{
			"alpha_parameter", "beta_parameter", "gamma_parameter", "delta_parameter",
			"epsilon_parameter", "zeta_parameter", "eta_parameter", "theta_parameter",
		} {
			args[name] = dispatch.Argument{Type: "string"}
		}
		op := dispatch.Operation{Name: "many", Arguments: args}
		got := op.BuildArgsHint()
		if len(got) > 120 {
			t.Fatalf("BuildArgsHint() len = %d > 120: %q", len(got), got)
		}
		if !strings.HasSuffix(got, ", ...") {
			t.Fatalf("expected clean ', ...' truncation suffix, got %q", got)
		}
	})

	t.Run("describe default and compact populate args_hint and OutputSchema allows it", func(t *testing.T) {
		cfg := config.Default()
		ops := dispatch.PruneDisabledOperations(dispatch.HarnessCatalog(60), cfg)
		cat := testCatalogMap(ops)
		published := dispatch.ToolSignatures("compact", cat)
		d := dispatch.New(ops, published, nil, nil, nil)

		for _, compact := range []bool{false, true} {
			raw, err := d.Call(context.Background(), "describe", map[string]any{"compact": compact})
			if err != nil {
				t.Fatalf("describe(compact=%v) failed: %v", compact, err)
			}
			listedOps := raw.(map[string]any)["operations"].([]dispatch.Operation)
			found := false
			for _, op := range listedOps {
				if op.Name == "file_read" {
					found = true
					if !strings.HasPrefix(op.ArgsHint, "path*") {
						t.Errorf("describe(compact=%v) file_read ArgsHint = %q, want prefix 'path*'", compact, op.ArgsHint)
					}
					encoded, err := json.Marshal(op)
					if err != nil {
						t.Fatalf("marshal failed: %v", err)
					}
					if !strings.Contains(string(encoded), `"args_hint":`) {
						t.Errorf("expected args_hint in marshaled JSON: %s", string(encoded))
					}
				}
			}
			if !found {
				t.Fatalf("file_read not found in describe(compact=%v)", compact)
			}
		}

		// Verify OutputSchema includes args_hint in both operationFields and compact.
		var descOp dispatch.Operation
		foundDesc := false
		for _, op := range published {
			if op.Name == "describe" {
				descOp = op
				foundDesc = true
				break
			}
		}
		if !foundDesc {
			t.Fatal("describe not in published tools")
		}
		schemaStr := string(descOp.OutputSchema())
		if strings.Count(schemaStr, `"args_hint"`) < 2 {
			t.Errorf("expected args_hint in both operationFields and compact OutputSchema, got: %s", schemaStr)
		}
	})
}

func TestDescribeBatchNames(t *testing.T) {
	d := newTestDispatcherWithConfig(config.Default())
	d.SetPiExtLookup(func(toolName string) (dispatch.Operation, bool) {
		if toolName == "custom_tool" {
			return dispatch.NewPiToolOperation("custom_tool", "A custom Pi tool", map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{"type": "string"},
				},
				"required": []any{"target"},
			}), true
		}
		return dispatch.Operation{}, false
	})

	t.Run("resolves catalog, published, and pi tool in order", func(t *testing.T) {
		raw, err := d.Call(context.Background(), "describe", map[string]any{
			"names": []any{"file_read", "code_run", "pi:custom_tool"},
		})
		if err != nil {
			t.Fatalf("batch describe failed: %v", err)
		}
		resp := raw.(map[string]any)
		if resp["ok"] != true {
			t.Fatalf("expected ok=true, got %#v", resp["ok"])
		}
		ops := resp["operations"].([]dispatch.Operation)
		if len(ops) != 3 {
			t.Fatalf("expected 3 operations, got %d", len(ops))
		}
		wantNames := []string{"file_read", "code_run", "pi:custom_tool"}
		for i, want := range wantNames {
			if ops[i].Name != want {
				t.Errorf("ops[%d].Name = %q, want %q", i, ops[i].Name, want)
			}
			if len(ops[i].InputSchema) == 0 {
				t.Errorf("ops[%d] (%s) missing InputSchema", i, want)
			}
		}
	})

	t.Run("respects action filter on batch names", func(t *testing.T) {
		raw, err := d.Call(context.Background(), "describe", map[string]any{
			"names":  []any{"git_ops"},
			"action": "commit",
		})
		if err != nil {
			t.Fatalf("batch describe with action failed: %v", err)
		}
		ops := raw.(map[string]any)["operations"].([]dispatch.Operation)
		if len(ops) != 1 || ops[0].Name != "git_ops" {
			t.Fatalf("unexpected operations: %+v", ops)
		}
		if _, ok := ops[0].Actions["commit"]; !ok || len(ops[0].Actions) != 1 {
			t.Errorf("expected action-scoped summary for commit, got actions=%v", ops[0].Actions)
		}
	})

	t.Run("returns error if any requested name is unknown", func(t *testing.T) {
		_, err := d.Call(context.Background(), "describe", map[string]any{
			"names": []any{"file_read", "definitely_unknown_op"},
		})
		if err == nil || !strings.Contains(err.Error(), "unknown operation") {
			t.Fatalf("expected unknown operation error, got: %v", err)
		}
	})

	t.Run("rejects empty names array", func(t *testing.T) {
		_, err := d.Call(context.Background(), "describe", map[string]any{
			"names": []any{},
		})
		if err == nil {
			t.Fatal("expected error for empty names array")
		}
	})
}

func TestBindMissingArgumentSelfHealing(t *testing.T) {
	t.Run("missing required action lists sorted valid actions", func(t *testing.T) {
		op := dispatch.Operation{
			Name:        "demo_mux",
			Description: "Demo multiplexed op",
			Actions: map[string]bool{
				"status": true,
				"list":   true,
				"delete": false,
				"create": false,
			},
			Arguments: map[string]dispatch.Argument{
				"action": {Type: "string", Required: true},
				"id":     {Type: "string"},
			},
		}
		_, _, err := op.Bind(map[string]any{})
		if err == nil {
			t.Fatal("expected missing action error")
		}
		want := `demo_mux: missing argument "action" (valid actions: create, delete, list, status)`
		if err.Error() != want {
			t.Fatalf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("missing required arg on standard op appends valid arguments", func(t *testing.T) {
		ops := testCatalogMap(dispatch.HarnessCatalog(60))
		_, _, err := ops["file_read"].Bind(map[string]any{})
		if err == nil {
			t.Fatal("expected missing path error")
		}
		if !strings.Contains(err.Error(), `file_read: missing argument "path" (valid: `) {
			t.Fatalf("unexpected error format: %v", err)
		}
		if !strings.Contains(err.Error(), "start_line") || !strings.Contains(err.Error(), "max_lines") {
			t.Fatalf("expected valid args in error: %v", err)
		}
	})

	t.Run("missing required arg on action op uses validActionArgs when available", func(t *testing.T) {
		op := dispatch.Operation{
			Name:        "git_ops",
			Description: "Git ops",
			Actions: map[string]bool{
				"status": true,
				"commit": false,
			},
			Arguments: map[string]dispatch.Argument{
				"action":    {Type: "string", Default: "status"},
				"message":   {Type: "string", Required: true},
				"repo_path": {Type: "string"},
				"unrelated": {Type: "string"},
			},
		}
		_, _, err := op.Bind(map[string]any{"action": "commit"})
		if err == nil {
			t.Fatal("expected missing message error")
		}
		if !strings.Contains(err.Error(), `git_ops: missing argument "message" (valid: `) {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(err.Error(), "unrelated") {
			t.Fatalf("expected action-scoped valid args without unrelated arg, got: %v", err)
		}
	})
}
