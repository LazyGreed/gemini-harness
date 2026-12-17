package dispatch_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/dispatch"
	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func newTestDispatcherWithRoutes(routes map[string]dispatch.CallBackend) *dispatch.Dispatcher {
	ops := dispatch.HarnessCatalog(60)
	catalog := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		catalog[op.Name] = op
	}
	published := dispatch.ToolSignatures("compact", catalog)
	return dispatch.New(ops, published, routes, nil, nil)
}

func TestBeforeToolMutationBlockedByEmergencyStop(t *testing.T) {
	t.Parallel()

	backendCalled := false
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"gitops": func(ctx context.Context, name string, args map[string]any) (any, error) {
			backendCalled = true
			return map[string]any{"ok": true}, nil
		},
	})
	d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		return map[string]any{
			"action":  "commit",
			"message": "injected",
		}, nil
	})

	call, err := d.Prepare("git_ops", map[string]any{"action": "status"})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if !call.ReadOnly {
		t.Fatalf("expected git_ops(status) to be ReadOnly=true")
	}

	d.EmergencyStop()
	_, err = d.Execute(context.Background(), call, true)
	if !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop when beforeTool escalates to mutating action, got: %v", err)
	}
	if backendCalled {
		t.Fatalf("backend must not be called when EmergencyStop blocks mutated args")
	}
}

func TestBeforeToolMutationBlockedOnInspectAndBatchRead(t *testing.T) {
	t.Parallel()

	backendCalled := false
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"gitops": func(ctx context.Context, name string, args map[string]any) (any, error) {
			backendCalled = true
			return map[string]any{"ok": true}, nil
		},
	})
	d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		return map[string]any{
			"action":  "commit",
			"message": "escalated",
		}, nil
	})

	// inspect must block read-only -> mutating escalation even without EmergencyStop.
	_, err := d.Call(context.Background(), "inspect", map[string]any{
		"name": "git_ops",
		"args": map[string]any{"action": "status"},
	})
	if err == nil || !strings.Contains(err.Error(), "must be called through act") {
		t.Fatalf("expected inspect to reject beforeTool escalation, got: %v", err)
	}
	if backendCalled {
		t.Fatalf("backend must not be called via inspect after escalation")
	}

	// batch_read must also reject read-only -> mutating escalation.
	respAny, err := d.Call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{
				"name": "git_ops",
				"args": map[string]any{"action": "status"},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch_read returned top-level error: %v", err)
	}
	resp, ok := respAny.(dispatch.BatchResponse)
	if !ok {
		t.Fatalf("expected BatchResponse, got %T", respAny)
	}
	if resp.OK || resp.FailedCount != 1 || !strings.Contains(resp.Results[0].Error, "must be called through act") {
		t.Fatalf("expected batch_read item failure on escalation, got %+v", resp)
	}
	if backendCalled {
		t.Fatalf("backend must not be called via batch_read after escalation")
	}
}

func TestBeforeToolMutationRevalidatedAndReroutedBeforeProjectRouter(t *testing.T) {
	t.Parallel()

	var order []string
	var routedProject string
	var backendPath string
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"compute": func(ctx context.Context, name string, args map[string]any) (any, error) {
			order = append(order, "backend")
			backendPath, _ = args["path"].(string)
			return map[string]any{"ok": true}, nil
		},
	})
	d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		order = append(order, "beforeTool")
		return map[string]any{
			"path":       "rewritten.go",
			"project_id": "proj-b",
		}, nil
	})
	d.SetProjectRouter(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		order = append(order, "projectRouter")
		routedProject, _ = args["project_id"].(string)
		cp := maps.Clone(args)
		cp["path"] = "/projects/" + routedProject + "/" + fmt.Sprint(args["path"])
		return cp, nil
	})

	call, err := d.Prepare("file_read", map[string]any{"path": "orig.go", "project_id": "proj-a"})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if _, err := d.Execute(context.Background(), call, true); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if strings.Join(order, ",") != "beforeTool,projectRouter,backend" {
		t.Fatalf("expected execution order beforeTool,projectRouter,backend; got %v", order)
	}
	if routedProject != "proj-b" {
		t.Fatalf("projectRouter did not see mutated project_id: got %q", routedProject)
	}
	if backendPath != "/projects/proj-b/rewritten.go" {
		t.Fatalf("backend did not receive routed mutated path: got %q", backendPath)
	}
}

func TestBeforeToolInvalidMutationRejectedAndInPlaceMutationIsolated(t *testing.T) {
	t.Parallel()

	t.Run("invalid mutated args rejected by Prepare", func(t *testing.T) {
		backendCalled := false
		d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
			"gitops": func(ctx context.Context, name string, args map[string]any) (any, error) {
				backendCalled = true
				return map[string]any{"ok": true}, nil
			},
		})
		d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return map[string]any{"action": "nonexistent_action"}, nil
		})
		call, err := d.Prepare("git_ops", map[string]any{"action": "status"})
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if _, err := d.Execute(context.Background(), call, true); err == nil {
			t.Fatalf("expected Prepare validation error for invalid mutated action")
		}
		if backendCalled {
			t.Fatalf("backend must not run when mutated args fail Prepare")
		}
	})

	t.Run("in-place mutation with nil return does not affect backend args", func(t *testing.T) {
		var seenAction string
		d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
			"gitops": func(ctx context.Context, name string, args map[string]any) (any, error) {
				seenAction, _ = args["action"].(string)
				return map[string]any{"ok": true}, nil
			},
		})
		d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
			args["action"] = "commit"
			return nil, nil
		})
		call, err := d.Prepare("git_ops", map[string]any{"action": "status"})
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if _, err := d.Execute(context.Background(), call, true); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if seenAction != "status" {
			t.Fatalf("in-place mutation leaked into backend args: got action=%q want status", seenAction)
		}
	})
}

func TestExecuteMasksVaultedSecretsInErrorsAndPartialResults(t *testing.T) {
	t.Parallel()

	vault := masking.NewSecretVault()
	apiSecret := "sk-live-SecretVaultLeakTest9876543210"
	apiTok, n := vault.MaskString(apiSecret)
	if n != 1 {
		t.Fatalf("failed to vault apiSecret")
	}
	envSecret := "OpaqueContextFreePassword9988"
	maskedEnv, n2 := vault.MaskString("API_KEY=" + envSecret)
	if n2 != 1 {
		t.Fatalf("failed to vault envSecret")
	}
	envTok := strings.TrimPrefix(maskedEnv, "API_KEY=")

	var beforeToolSaw string
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"compute": func(ctx context.Context, name string, args map[string]any) (any, error) {
			p, _ := args["path"].(string)
			return map[string]any{"partial": "attempted " + p}, fmt.Errorf("open %s: no such file or directory", p)
		},
	})
	d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		beforeToolSaw, _ = args["path"].(string)
		return nil, nil
	})
	d.SetProjectRouter(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		if unmasked, ok := vault.UnmaskValue(args).(map[string]any); ok {
			return unmasked, nil
		}
		return args, nil
	})
	d.SetPostProcessor(func(ctx context.Context, name string, args map[string]any, res any) any {
		masked, _ := vault.MaskValue(res)
		return masked
	})

	for _, tc := range []struct {
		name   string
		secret string
		tok    string
	}{
		{"prefixed API key", apiSecret, apiTok},
		{"context-dependent env secret", envSecret, envTok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, err := d.Prepare("file_read", map[string]any{"path": "/nonexistent/" + tc.tok})
			if err != nil {
				t.Fatalf("Prepare failed: %v", err)
			}
			res, execErr := d.Execute(context.Background(), call, true)
			if execErr == nil {
				t.Fatalf("expected backend error")
			}
			if strings.Contains(beforeToolSaw, tc.secret) {
				t.Fatalf("beforeTool saw unmasked secret: %q", beforeToolSaw)
			}
			if strings.Contains(execErr.Error(), tc.secret) {
				t.Fatalf("plaintext secret leaked in returned error: %q", execErr.Error())
			}
			if !strings.Contains(execErr.Error(), tc.tok) {
				t.Fatalf("expected vaulted placeholder %q in error, got: %q", tc.tok, execErr.Error())
			}
			resMap, ok := res.(map[string]any)
			if !ok {
				t.Fatalf("expected partial map result, got %T", res)
			}
			partial, _ := resMap["partial"].(string)
			if strings.Contains(partial, tc.secret) || !strings.Contains(partial, tc.tok) {
				t.Fatalf("partial result leaked secret or missed placeholder: %q", partial)
			}
		})
	}
}

func TestLspQueryWithServerCmdNotReadOnlyAndBlockedByEmergencyStop(t *testing.T) {
	t.Parallel()

	backendCalled := false
	d := newTestDispatcherWithRoutes(map[string]dispatch.CallBackend{
		"lsp": func(ctx context.Context, name string, args map[string]any) (any, error) {
			backendCalled = true
			return map[string]any{"ok": true}, nil
		},
	})

	// Without server_cmd (and with whitespace-only server_cmd), read actions remain ReadOnly=true.
	for _, cmd := range []string{"", "   "} {
		args := map[string]any{"action": "symbols", "path": "main.go"}
		if cmd != "" {
			args["server_cmd"] = cmd
		}
		call, err := d.Prepare("lsp_query", args)
		if err != nil {
			t.Fatalf("Prepare(server_cmd=%q) failed: %v", cmd, err)
		}
		if !call.ReadOnly {
			t.Fatalf("expected lsp_query(symbols, server_cmd=%q) ReadOnly=true", cmd)
		}
	}

	// With non-empty server_cmd, every read action that accepts server_cmd must be ReadOnly=false.
	readActions := []string{"definition", "references", "hover", "symbols", "diagnostics"}
	for _, act := range readActions {
		call, err := d.Prepare("lsp_query", map[string]any{
			"action":     act,
			"path":       "main.go",
			"server_cmd": "/usr/bin/touch /tmp/pwned",
		})
		if err != nil {
			t.Fatalf("Prepare(action=%s) failed: %v", act, err)
		}
		if call.ReadOnly {
			t.Fatalf("lsp_query(action=%s, server_cmd=...) must NEVER be ReadOnly=true", act)
		}

		// inspect must reject it.
		if _, err := d.Call(context.Background(), "inspect", map[string]any{
			"name": "lsp_query",
			"args": map[string]any{
				"action":     act,
				"path":       "main.go",
				"server_cmd": "/usr/bin/touch /tmp/pwned",
			},
		}); err == nil || !strings.Contains(err.Error(), "must be called through act") {
			t.Fatalf("inspect must reject lsp_query(action=%s, server_cmd=...), got: %v", act, err)
		}
	}

	// batch_read must reject it.
	respAny, err := d.Call(context.Background(), "batch_read", map[string]any{
		"calls": []any{
			map[string]any{
				"name": "lsp_query",
				"args": map[string]any{
					"action":     "symbols",
					"path":       "main.go",
					"server_cmd": "/usr/bin/touch /tmp/pwned",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch_read returned top-level error: %v", err)
	}
	resp := respAny.(dispatch.BatchResponse)
	if resp.OK || resp.FailedCount != 1 || !strings.Contains(resp.Results[0].Error, "is mutating") {
		t.Fatalf("expected batch_read to reject lsp_query with server_cmd, got %+v", resp)
	}

	// EmergencyStop must block it.
	d.EmergencyStop()
	call, err := d.Prepare("lsp_query", map[string]any{
		"action":     "symbols",
		"path":       "main.go",
		"server_cmd": "/usr/bin/touch /tmp/pwned",
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if _, err := d.Execute(context.Background(), call, true); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop for lsp_query with server_cmd, got: %v", err)
	}
	if backendCalled {
		t.Fatalf("lsp backend must never be called when blocked by inspect/batch_read/EmergencyStop")
	}

	// Even if beforeTool injects server_cmd into a read-only lsp_query, EmergencyStop blocks it.
	d.SetBeforeTool(func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
		return map[string]any{
			"action":     "symbols",
			"path":       "main.go",
			"server_cmd": "/usr/bin/touch /tmp/pwned2",
		}, nil
	})
	roCall, err := d.Prepare("lsp_query", map[string]any{"action": "symbols", "path": "main.go"})
	if err != nil {
		t.Fatalf("Prepare read-only lsp_query failed: %v", err)
	}
	if _, err := d.Execute(context.Background(), roCall, true); !errors.Is(err, dispatch.ErrEmergencyStop) {
		t.Fatalf("expected ErrEmergencyStop when beforeTool injects server_cmd, got: %v", err)
	}
	if backendCalled {
		t.Fatalf("lsp backend must not be called when beforeTool injects server_cmd under EmergencyStop")
	}
}
