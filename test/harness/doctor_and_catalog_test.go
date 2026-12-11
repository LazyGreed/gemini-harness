package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/piext"
)

func TestContextModeQueryAcceptsSingleEntryID(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	first := v020Call(t, app, "act", "context_mode", map[string]any{
		"action":  "index",
		"source":  "unit:first",
		"content": "shared_needle alpha_only_token\n",
	})
	firstID := first["entry"].(map[string]any)["id"].(string)

	second := v020Call(t, app, "act", "context_mode", map[string]any{
		"action":  "index",
		"source":  "unit:second",
		"content": "shared_needle beta_only_token\n",
	})
	secondID := second["entry"].(map[string]any)["id"].(string)
	if firstID == "" || secondID == "" || firstID == secondID {
		t.Fatalf("expected distinct entry IDs, got %q and %q", firstID, secondID)
	}

	// Query with singular entry_id (matching context_hint) must filter to firstID only.
	qRes := v020Call(t, app, "inspect", "context_mode", map[string]any{
		"action":   "query",
		"entry_id": firstID,
		"query":    "shared_needle",
	})
	result, _ := qRes["result"].(map[string]any)
	hits, _ := result["hits"].([]any)
	if len(hits) != 1 {
		t.Fatalf("expected exactly 1 hit scoped to entry_id %q, got %+v", firstID, qRes)
	}
	hit, _ := hits[0].(map[string]any)
	if hit["entry_id"] != firstID {
		t.Fatalf("expected hit from %q, got %+v", firstID, hit)
	}
}

func TestHealthzExcludesLegacySandboxAndBwrapFields(t *testing.T) {
	cfg := config.Default()
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil)
	rec := httptest.NewRecorder()
	app.Gateway().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /healthz: %v", err)
	}
	if payload["ok"] != true || payload["runtime"] != "native" {
		t.Fatalf("unexpected /healthz payload: %+v", payload)
	}
	for _, legacyKey := range []string{"sandbox", "bwrap", "execution_mode"} {
		if _, present := payload[legacyKey]; present {
			t.Fatalf("/healthz must not expose legacy key %q: %+v", legacyKey, payload)
		}
	}
	lowerBody := strings.ToLower(rec.Body.String())
	if strings.Contains(lowerBody, "bwrap") || strings.Contains(lowerBody, "sandbox") {
		t.Fatalf("/healthz body must not contain legacy bwrap/sandbox fields: %s", rec.Body.String())
	}
}

func TestWorkspaceBootstrapLeanIncludesAgentsMD(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("# Workspace Rules\nStay deterministic.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	cfg.DisableDesktop = true
	app := runtimeFixture(t, cfg)

	res := v020Call(t, app, "inspect", "workspace_bootstrap", map[string]any{"full": false})
	eff, _ := res["effective_context"].(map[string]any)
	agents, ok := eff["AGENTS.md"].(map[string]any)
	if !ok {
		t.Fatalf("expected AGENTS.md in effective_context on full=false, got %+v", res)
	}
	if agents["source"] != "root" {
		t.Fatalf("unexpected AGENTS.md source: %+v", agents)
	}
	merged, _ := eff["merged_content"].(string)
	if !strings.Contains(merged, "Stay deterministic.") {
		t.Fatalf("unexpected AGENTS.md merged_content: %+v", eff)
	}
}

func writeTestPiPackage(t *testing.T, ws, pkgName, entryCode string) string {
	t.Helper()
	pkgDir := filepath.Join(ws, ".pi", "packages", pkgName)
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"` + pkgName + `","version":"1.0.0","pi":{"extensions":["index.js"]}}`
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "index.js"), []byte(entryCode), 0o644); err != nil {
		t.Fatal(err)
	}
	return pkgDir
}

func TestDoctorPiPreflightCompatibleAndIncompatiblePackages(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		if _, bunErr := exec.LookPath("bun"); bunErr != nil {
			t.Skip("neither node nor bun is installed")
		}
	}

	t.Run("compatible tier1 package passes preflight", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ws := t.TempDir()
		writeTestPiPackage(t, ws, "hello-pkg", `
module.exports = {
  activate(pi) {
    pi.registerTool({
      name: "hello_tool",
      description: "Simple Tier 1 greeting tool",
      inputSchema: { type: "object", properties: {} },
      async execute() { return { greeting: "hi" }; },
    });
  },
};
`)
		cfg := config.Default()
		cfg.WorkspaceRoot = ws
		cfg.DisableDesktop = true

		var buf bytes.Buffer
		code, err := harness.DoctorPi(context.Background(), cfg, &buf)
		if err != nil {
			t.Fatalf("DoctorPi error: %v", err)
		}
		if code != 0 {
			t.Fatalf("DoctorPi exit code = %d, want 0; output:\n%s", code, buf.String())
		}

		var report harness.PiDoctorReport
		if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal DoctorPi JSON: %v\nraw:\n%s", err, buf.String())
		}
		if !report.OK {
			t.Fatalf("expected OK=true, got %+v", report)
		}
		if !report.RuntimeDetails.Available || report.Runtime == "" {
			t.Fatalf("expected detected JS runtime, got %+v", report.RuntimeDetails)
		}
		if len(report.Packages) != 1 || report.Packages[0].Compat == nil || !report.Packages[0].Compat.Compatible {
			t.Fatalf("expected 1 compatible package, got %+v", report.Packages)
		}
		if report.TierSummary.LoadedExtensions != 1 || report.TierSummary.FailedExtensions != 0 {
			t.Fatalf("expected 1 loaded extension, got %+v", report.TierSummary)
		}
		if len(report.Extensions) != 1 || report.Extensions[0].Status != piext.StatusLoaded {
			t.Fatalf("expected loaded extension status, got %+v", report.Extensions)
		}
		if report.TierSummary.Tier1Supported == 0 {
			t.Fatalf("expected Tier 1 supported checks > 0, got %+v", report.TierSummary)
		}
	})

	t.Run("incompatible tier3 package fails preflight with diagnostics", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ws := t.TempDir()
		writeTestPiPackage(t, ws, "tui-pkg", `
module.exports = {
  activate(pi) {
    pi.on("compaction", () => {});
    pi.registerTuiComponent("panel", () => {});
  },
};
`)
		cfg := config.Default()
		cfg.WorkspaceRoot = ws
		cfg.DisableDesktop = true

		var buf bytes.Buffer
		code, err := harness.DoctorPi(context.Background(), cfg, &buf)
		if err != nil {
			t.Fatalf("DoctorPi returned unexpected error: %v", err)
		}
		if code != 1 {
			t.Fatalf("DoctorPi exit code = %d, want 1 for Tier 3 incompatible package; output:\n%s", code, buf.String())
		}

		var report harness.PiDoctorReport
		if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal DoctorPi JSON: %v", err)
		}
		if report.OK {
			t.Fatalf("expected OK=false for Tier 3 incompatible package, got %+v", report)
		}
		if len(report.Packages) != 1 || report.Packages[0].Compat == nil || report.Packages[0].Compat.Compatible {
			t.Fatalf("expected 1 incompatible package report, got %+v", report.Packages)
		}
		if report.TierSummary.Tier3Unsupported == 0 {
			t.Fatalf("expected Tier3Unsupported > 0, got %+v", report.TierSummary)
		}
	})
}
