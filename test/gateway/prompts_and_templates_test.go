package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

func TestMCPPromptsAndResourceTemplates(t *testing.T) {
	s := testServer(t, gateway.Config{
		Resources: []gateway.Resource{
			{URI: "harness://workspace/agents", Name: "agents", MIMEType: "text/markdown"},
		},
		ResourceTemplates: []gateway.ResourceTemplate{
			{
				URITemplate: "harness://project/{project}/agents",
				Name:        "Project instructions",
				Description: "Read a registered project's AGENTS.md",
				MIMEType:    "text/markdown",
			},
			{
				URITemplate: "harness://skill/{name}",
				Name:        "Skill content",
				Description: "Read a skill's SKILL.md",
				MIMEType:    "text/markdown",
			},
		},
		ReadResource: func(_ context.Context, uri string) (string, error) {
			switch uri {
			case "harness://workspace/agents":
				return "# Workspace Agents", nil
			case "harness://project/demo/agents":
				return "# Demo Project Agents", nil
			case "harness://skill/tdd":
				return "# TDD Skill", nil
			default:
				return "", fmt.Errorf("resource %q not found: %w", uri, os.ErrNotExist)
			}
		},
		ListPrompts: func(context.Context) ([]gateway.Prompt, error) {
			return []gateway.Prompt{
				{
					Name:        "tdd",
					Description: "Test-driven development workflow",
					Arguments: []gateway.PromptArgument{
						{Name: "project_id", Description: "Optional project ID"},
					},
				},
			}, nil
		},
		GetPrompt: func(_ context.Context, name string, args map[string]string) (*gateway.PromptResult, error) {
			if name != "tdd" {
				return nil, fmt.Errorf("skill %q not found: %w", name, os.ErrNotExist)
			}
			body := "# TDD Skill"
			if pid := args["project_id"]; pid != "" {
				body += " (" + pid + ")"
			}
			return &gateway.PromptResult{
				Description: "Test-driven development workflow",
				Messages: []gateway.PromptMessage{
					{
						Role:    "user",
						Content: gateway.TextContent{Type: "text", Text: body},
					},
				},
			}, nil
		},
	})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	// 1. initialize advertises prompts capability and execution hint under 1200 bytes.
	initResp := response[struct {
		Result struct {
			Capabilities map[string]any `json:"capabilities"`
			Instructions string         `json:"instructions"`
		} `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, localHeaders), http.StatusOK)
	if _, ok := initResp.Result.Capabilities["prompts"]; !ok {
		t.Fatalf("expected prompts capability when ListPrompts is configured, got %v", initResp.Result.Capabilities)
	}
	if len(initResp.Result.Instructions) > 1200 {
		t.Fatalf("initialize instructions exceeded 1200 bytes: %d", len(initResp.Result.Instructions))
	}
	for _, want := range []string{"code_run", "shell_exec", "job_start"} {
		if !strings.Contains(initResp.Result.Instructions, want) {
			t.Fatalf("initialize instructions missing %q: %s", want, initResp.Result.Instructions)
		}
	}

	// 2. prompts/list returns configured prompts.
	listResp := response[struct {
		Result struct {
			Prompts []gateway.Prompt `json:"prompts"`
		} `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":2,"method":"prompts/list"}`, localHeaders), http.StatusOK)
	if len(listResp.Result.Prompts) != 1 || listResp.Result.Prompts[0].Name != "tdd" {
		t.Fatalf("unexpected prompts/list result: %+v", listResp.Result.Prompts)
	}

	// 3. prompts/get returns prompt messages with arguments forwarded.
	getResp := response[struct {
		Result gateway.PromptResult `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"tdd","arguments":{"project_id":"demo"}}}`, localHeaders), http.StatusOK)
	if len(getResp.Result.Messages) != 1 || getResp.Result.Messages[0].Role != "user" || getResp.Result.Messages[0].Content.Text != "# TDD Skill (demo)" {
		t.Fatalf("unexpected prompts/get result: %+v", getResp.Result)
	}

	// 4. prompts/get returns -32602 for missing prompt.
	missingPrompt := response[struct {
		Error *gateway.RPCFailure `json:"error"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":4,"method":"prompts/get","params":{"name":"nonexistent"}}`, localHeaders), http.StatusOK)
	if missingPrompt.Error == nil || missingPrompt.Error.Code != -32602 {
		t.Fatalf("expected -32602 for missing prompt, got %+v", missingPrompt.Error)
	}

	// 5. resources/templates/list returns configured templates sorted by uriTemplate.
	tmplResp := response[struct {
		Result struct {
			ResourceTemplates []gateway.ResourceTemplate `json:"resourceTemplates"`
		} `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":5,"method":"resources/templates/list"}`, localHeaders), http.StatusOK)
	if len(tmplResp.Result.ResourceTemplates) != 2 ||
		tmplResp.Result.ResourceTemplates[0].URITemplate != "harness://project/{project}/agents" ||
		tmplResp.Result.ResourceTemplates[1].URITemplate != "harness://skill/{name}" {
		t.Fatalf("unexpected resources/templates/list result: %+v", tmplResp.Result.ResourceTemplates)
	}

	// 6. Parameterized resources/read resolves template URIs with matching mimeType.
	for _, tc := range []struct {
		uri  string
		want string
	}{
		{"harness://project/demo/agents", "# Demo Project Agents"},
		{"harness://skill/tdd", "# TDD Skill"},
	} {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      6,
			"method":  "resources/read",
			"params":  map[string]string{"uri": tc.uri},
		})
		readResp := response[struct {
			Result struct {
				Contents []map[string]string `json:"contents"`
			} `json:"result"`
		}](t, mcpTestRequest(s, bearer, string(raw), localHeaders), http.StatusOK)
		if len(readResp.Result.Contents) != 1 ||
			readResp.Result.Contents[0]["uri"] != tc.uri ||
			readResp.Result.Contents[0]["mimeType"] != "text/markdown" ||
			readResp.Result.Contents[0]["text"] != tc.want {
			t.Fatalf("unexpected parameterized resources/read for %s: %+v", tc.uri, readResp.Result.Contents)
		}
	}

	// 7. Parameterized resources/read returns -32002 when handler returns os.ErrNotExist.
	missingRes := response[struct {
		Error *gateway.RPCFailure `json:"error"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"harness://skill/missing"}}`, localHeaders), http.StatusOK)
	if missingRes.Error == nil || missingRes.Error.Code != -32002 {
		t.Fatalf("expected -32002 for missing dynamic resource, got %+v", missingRes.Error)
	}
}

func TestMCPPromptsCapabilityOmittedWhenUnconfigured(t *testing.T) {
	s := testServer(t, gateway.Config{})
	creds, _ := s.Credentials()
	bearer := creds["operator_bearer_token"]

	initResp := response[struct {
		Result struct {
			Capabilities map[string]any `json:"capabilities"`
		} `json:"result"`
	}](t, mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, localHeaders), http.StatusOK)
	if _, ok := initResp.Result.Capabilities["prompts"]; ok {
		t.Fatalf("did not expect prompts capability when ListPrompts is nil: %v", initResp.Result.Capabilities)
	}

	tmplResp := mcpTestRequest(s, bearer, `{"jsonrpc":"2.0","id":2,"method":"resources/templates/list"}`, localHeaders)
	expectStatus(t, tmplResp, http.StatusOK)
	if got := tmplResp.Body.String(); !strings.Contains(got, `"resourceTemplates":[]`) {
		t.Fatalf("expected empty resourceTemplates array, got %s", got)
	}
}
