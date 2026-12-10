package harness_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/harness"
)

func TestShowCredentialsDoesNotCreateDotHarnessInUninitializedDir(t *testing.T) {
	emptyDir := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = emptyDir

	var buf bytes.Buffer
	err := harness.ShowCredentials(cfg, true, &buf)
	if err == nil {
		t.Fatalf("expected error for uninitialized directory, got nil (output=%s)", buf.String())
	}
	if !strings.Contains(err.Error(), "no initialized credentials") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(emptyDir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("ShowCredentials must not create .harness directory in uninitialized dir (statErr=%v)", statErr)
	}
}

func TestShowCredentialsWorksAfterInit(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = ws
	var initBuf bytes.Buffer
	code, err := harness.InitWorkspace(cfg, filepath.Join(ws, ".harness", "config.toml"), false, &initBuf)
	if err != nil || code != 0 {
		t.Fatalf("InitWorkspace failed: code=%d err=%v", code, err)
	}
	var showBuf bytes.Buffer
	if err := harness.ShowCredentials(cfg, true, &showBuf); err != nil {
		t.Fatalf("ShowCredentials failed after init: %v", err)
	}
	if !strings.Contains(showBuf.String(), "operator_bearer_token") {
		t.Fatalf("expected operator_bearer_token in output, got: %s", showBuf.String())
	}
}

func TestDefaultWorkspacePrefersParentHarnessOverNestedGit(t *testing.T) {
	root := t.TempDir()
	// Initialize parent workspace with .harness/config.toml
	if err := os.MkdirAll(filepath.Join(root, ".harness"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".harness", "config.toml"), []byte("host = \"127.0.0.1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create nested git repo inside workspace
	nested := filepath.Join(root, "subrepo")
	if err := os.MkdirAll(filepath.Join(nested, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	if err := os.Chdir(nested); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.Load("", "", func(string) string { return "" })
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	resolvedRoot, _ := filepath.EvalSymlinks(root)
	if cfg.WorkspaceRoot != resolvedRoot {
		t.Fatalf("expected parent harness workspace %q, got %q", resolvedRoot, cfg.WorkspaceRoot)
	}
}
