package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const (
	stdioBearerEnvVar       = "GEMINI_HARNESS_BEARER_TOKEN"
	stdioHealthProbeTimeout = 1500 * time.Millisecond
	maxCredentialsFileBytes = 1 << 20
)

func runStdio(ctx context.Context, workspaceRoot, configPath string, args []string, stdout, stderr io.Writer) (int, error) {
	return RunStdio(ctx, workspaceRoot, configPath, args, os.Stdin, stdout, stderr)
}

// RunStdio executes the `gemini-harness stdio [--direct | --connect URL]` command.
// JSON-RPC 2.0 traffic is read from stdin and written strictly to stdout; all
// diagnostics and flag messages are written strictly to stderr.
func RunStdio(ctx context.Context, workspaceRoot, configPath string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if stderr == nil {
		stderr = io.Discard
	}
	if stdout == nil {
		return 1, errors.New("stdio stdout writer is required")
	}
	if stdin == nil {
		return 1, errors.New("stdio stdin reader is required")
	}

	flags := flag.NewFlagSet("gemini-harness stdio", flag.ContinueOnError)
	flags.SetOutput(stderr)
	direct := flags.Bool("direct", false, "run an in-process harness instance over stdio")
	connectURL := flags.String("connect", "", "proxy stdio JSON-RPC to a running loopback /mcp URL")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: gemini-harness stdio [--direct | --connect URL]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	target := strings.TrimSpace(*connectURL)
	if *direct && target != "" {
		return 2, errors.New("--direct and --connect are mutually exclusive")
	}

	if target != "" {
		return runStdioConnect(ctx, workspaceRoot, configPath, target, stdin, stdout, stderr)
	}

	cfg, _, err := config.Load(workspaceRoot, configPath, os.Getenv)
	if err != nil {
		return 1, fmt.Errorf("load stdio config: %w", err)
	}

	if !*direct {
		if endpoint, bearer, ok := detectLocalDaemon(ctx, cfg); ok {
			fmt.Fprintf(stderr, "gemini-harness stdio: proxying to local daemon %s\n", endpoint)
			if err := gateway.StdioProxy(ctx, endpoint, bearer, stdin, stdout); err != nil {
				return 1, err
			}
			return 0, nil
		}
	}

	return runStdioDirect(ctx, cfg, stdin, stdout, stderr)
}

func runStdioConnect(ctx context.Context, workspaceRoot, configPath, rawURL string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	endpoint, err := normalizeLoopbackMCPEndpoint(rawURL)
	if err != nil {
		return 2, fmt.Errorf("invalid --connect URL: %w", err)
	}

	bearer := resolveStdioBearerToken(workspaceRoot, configPath)
	fmt.Fprintf(stderr, "gemini-harness stdio: connecting to %s\n", endpoint)
	if err := gateway.StdioProxy(ctx, endpoint, bearer, stdin, stdout); err != nil {
		return 1, err
	}
	return 0, nil
}

func runStdioDirect(ctx context.Context, cfg config.Config, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fmt.Fprintf(stderr, "gemini-harness stdio: starting in-process (%s mode)\n", cfg.ExecutionMode.Normalize())
	app, err := harness.New(cfg, cfg.DisableDesktop)
	if err != nil {
		return 1, fmt.Errorf("initialize stdio harness: %w", err)
	}
	defer func() {
		if closeErr := app.Close(); closeErr != nil {
			fmt.Fprintf(stderr, "gemini-harness stdio: shutdown warning: %v\n", closeErr)
		}
	}()

	if err := gateway.ServeStdio(ctx, app.Gateway(), stdin, stdout); err != nil {
		return 1, err
	}
	return 0, nil
}

func normalizeLoopbackMCPEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if err := netguard.ValidateLoopbackURL(trimmed); err != nil {
		return "", err
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse endpoint URL: %w", err)
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/mcp"
	}
	return parsed.String(), nil
}

func detectLocalDaemon(ctx context.Context, cfg config.Config) (endpoint, bearer string, ok bool) {
	baseURL := strings.TrimRight(harness.LocalURL(cfg), "/")
	if err := netguard.ValidateLoopbackURL(baseURL); err != nil {
		return "", "", false
	}
	bearer = loadBearerToken(cfg.WorkspaceRoot)
	if bearer == "" {
		return "", "", false
	}
	if !probeLoopbackHealth(ctx, baseURL+"/healthz") {
		return "", "", false
	}
	return baseURL + "/mcp", bearer, true
}

func probeLoopbackHealth(ctx context.Context, healthURL string) bool {
	if err := netguard.ValidateLoopbackURL(healthURL); err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, stdioHealthProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return false
	}
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   stdioHealthProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode == http.StatusOK
}

func resolveStdioBearerToken(workspaceRoot, configPath string) string {
	if token := strings.TrimSpace(os.Getenv(stdioBearerEnvVar)); token != "" {
		return token
	}
	if cfg, _, err := config.Load(workspaceRoot, configPath, os.Getenv); err == nil && cfg.WorkspaceRoot != "" {
		if token := readBearerFromWorkspace(cfg.WorkspaceRoot); token != "" {
			return token
		}
	}
	if workspaceRoot != "" {
		if token := readBearerFromWorkspace(workspaceRoot); token != "" {
			return token
		}
	}
	return ""
}

func loadBearerToken(workspaceRoot string) string {
	if token := strings.TrimSpace(os.Getenv(stdioBearerEnvVar)); token != "" {
		return token
	}
	return readBearerFromWorkspace(workspaceRoot)
}

func readBearerFromWorkspace(workspaceRoot string) string {
	if strings.TrimSpace(workspaceRoot) == "" {
		return ""
	}
	candidates := []string{
		filepath.Join(workspaceRoot, ".harness", "private", "go-oauth", "credentials.json"),
		filepath.Join(workspaceRoot, ".harness", "private", "credentials.json"),
		filepath.Join(workspaceRoot, ".harness", "private", "auth-credentials.json"),
	}
	for _, path := range candidates {
		token := readBearerFromFile(path)
		if token != "" {
			return token
		}
	}
	return ""
}

func readBearerFromFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialsFileBytes))
	if err != nil {
		return ""
	}
	var payload struct {
		OperatorBearerToken string `json:"operator_bearer_token"`
		BearerToken         string `json:"bearer_token"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return ""
	}
	if token := strings.TrimSpace(payload.OperatorBearerToken); token != "" {
		return token
	}
	return strings.TrimSpace(payload.BearerToken)
}
