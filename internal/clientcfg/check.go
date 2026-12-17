package clientcfg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const defaultCheckTimeout = 5 * time.Second

// Check runs read-only diagnostics for a target client: validating local config
// syntax, server entry presence, project-scope secret hygiene, and (when an
// EndpointURL is provided) HTTP endpoint and OAuth well-known reachability.
func Check(ctx context.Context, opts CheckOptions) (CheckResult, error) {
	info, ok := LookupTarget(opts.Target)
	if !ok {
		return CheckResult{}, fmt.Errorf("%w: %q", ErrUnsupportedTarget, opts.Target)
	}

	scope := opts.Scope
	if scope == "" {
		scope = info.DefaultScope
	}
	if !info.supportsScope(scope) {
		return CheckResult{}, fmt.Errorf("%w: client %q does not support scope %q", ErrUnsupportedScope, info.Target, scope)
	}

	serverName := strings.TrimSpace(opts.ServerName)
	if serverName == "" {
		serverName = DefaultServerName
	}

	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			homeDir = h
		}
	}
	workspaceRoot := strings.TrimSpace(opts.WorkspaceRoot)
	if workspaceRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			workspaceRoot = wd
		}
	}

	r := resolvedOptions{
		info:          info,
		scope:         scope,
		serverName:    serverName,
		endpointURL:   strings.TrimSpace(opts.EndpointURL),
		homeDir:       homeDir,
		workspaceRoot: workspaceRoot,
		goos:          strings.TrimSpace(opts.GOOS),
	}

	configPath := resolveConfigPath(r)
	result := CheckResult{
		Target:      info.Target,
		OK:          true,
		ConfigPath:  configPath,
		EndpointURL: r.endpointURL,
		Checks:      make([]CheckItem, 0, 4),
	}

	if configPath != "" {
		checkLocalConfig(configPath, r, &result)
	} else {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "local_config",
			Status: "skip",
			Detail: "remote connector client has no local config file",
		})
	}

	if r.endpointURL != "" {
		client := opts.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: defaultCheckTimeout}
		}
		checkEndpointReachability(ctx, client, r.endpointURL, &result)
	}

	for _, item := range result.Checks {
		if item.Status == "fail" {
			result.OK = false
			break
		}
	}
	return result, nil
}

func checkLocalConfig(path string, r resolvedOptions, result *CheckResult) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			result.Checks = append(result.Checks, CheckItem{
				Name:   "config_file",
				Status: "warn",
				Detail: fmt.Sprintf("config file not found at %s (run `gemini-harness client setup %s`)", path, r.info.Target),
			})
			return
		}
		result.Checks = append(result.Checks, CheckItem{
			Name:   "config_file",
			Status: "fail",
			Detail: fmt.Sprintf("failed to read %s: %v", path, err),
		})
		return
	}

	if len(bytes.TrimSpace(data)) == 0 {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "config_syntax",
			Status: "warn",
			Detail: fmt.Sprintf("%s is empty", path),
		})
		return
	}

	doc := map[string]any{}
	switch r.info.Format {
	case FormatJSON:
		if err := json.Unmarshal(data, &doc); err != nil {
			result.Checks = append(result.Checks, CheckItem{
				Name:   "config_syntax",
				Status: "fail",
				Detail: fmt.Sprintf("invalid JSON in %s: %v", path, err),
			})
			return
		}
	case FormatTOML:
		if _, err := toml.Decode(string(data), &doc); err != nil {
			result.Checks = append(result.Checks, CheckItem{
				Name:   "config_syntax",
				Status: "fail",
				Detail: fmt.Sprintf("invalid TOML in %s: %v", path, err),
			})
			return
		}
	}

	result.Checks = append(result.Checks, CheckItem{
		Name:   "config_syntax",
		Status: "ok",
		Detail: fmt.Sprintf("valid %s syntax in %s", strings.ToUpper(string(r.info.Format)), path),
	})

	rootKey := "mcp_servers"
	if r.info.Format == FormatJSON {
		rootKey = jsonRootKey(r.info.Target, r.scope)
	}
	servers, _ := doc[rootKey].(map[string]any)
	entry, exists := servers[r.serverName]
	if !exists {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "server_entry",
			Status: "warn",
			Detail: fmt.Sprintf("entry %q not found under %q in %s", r.serverName, rootKey, path),
		})
		return
	}

	result.Checks = append(result.Checks, CheckItem{
		Name:   "server_entry",
		Status: "ok",
		Detail: fmt.Sprintf("entry %q configured under %q", r.serverName, rootKey),
	})

	if r.scope == ScopeProject {
		if entryMap, ok := entry.(map[string]any); ok && hasRawBearerSecret(entryMap) {
			result.Checks = append(result.Checks, CheckItem{
				Name:   "secret_hygiene",
				Status: "fail",
				Detail: fmt.Sprintf("project-scoped config %s contains a literal Bearer token; use stdio or an environment variable reference", path),
			})
		} else {
			result.Checks = append(result.Checks, CheckItem{
				Name:   "secret_hygiene",
				Status: "ok",
				Detail: "no literal bearer secrets found in project-scoped server entry",
			})
		}
	}
}

func hasRawBearerSecret(entry map[string]any) bool {
	headers, ok := entry["headers"].(map[string]any)
	if !ok {
		return false
	}
	for k, v := range headers {
		if !strings.EqualFold(k, "Authorization") {
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) > len("Bearer ") && strings.EqualFold(trimmed[:len("Bearer ")], "Bearer ") {
			token := strings.TrimSpace(trimmed[len("Bearer "):])
			if token != "" && !strings.HasPrefix(token, "$") {
				return true
			}
		}
	}
	return false
}

func withNetguardRedirectCheck(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: defaultCheckTimeout}
	}
	cloned := *client
	origCheckRedirect := cloned.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("clientcfg: stopped after 10 redirects")
		}
		if err := netguard.ValidateFetchURL(req.Context(), req.URL); err != nil {
			return fmt.Errorf("clientcfg: redirect target blocked: %w", err)
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}
		return nil
	}
	return &cloned
}

func checkEndpointReachability(ctx context.Context, client *http.Client, rawURL string, result *CheckResult) {
	client = withNetguardRedirectCheck(client)
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "endpoint_url",
			Status: "fail",
			Detail: fmt.Sprintf("invalid endpoint URL %q (expected http:// or https://)", rawURL),
		})
		return
	}

	origin := parsed.Scheme + "://" + parsed.Host
	wellKnownPaths := []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-authorization-server",
	}
	var wkOK bool
	var wkDetail string
	for _, p := range wellKnownPaths {
		status, err := probeHTTP(ctx, client, http.MethodGet, origin+p)
		if err != nil {
			wkDetail = fmt.Sprintf("GET %s failed: %v", origin+p, err)
			continue
		}
		if status >= 200 && status < 300 {
			wkOK = true
			wkDetail = fmt.Sprintf("GET %s returned HTTP %d", origin+p, status)
			break
		}
		wkDetail = fmt.Sprintf("GET %s returned HTTP %d", origin+p, status)
	}
	if wkOK {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "oauth_well_known",
			Status: "ok",
			Detail: wkDetail,
		})
	} else {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "oauth_well_known",
			Status: "fail",
			Detail: wkDetail,
		})
	}

	status, err := probeHTTP(ctx, client, http.MethodGet, rawURL)
	if err != nil {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "mcp_endpoint",
			Status: "fail",
			Detail: fmt.Sprintf("GET %s failed: %v", rawURL, err),
		})
		return
	}
	if status >= 500 {
		result.Checks = append(result.Checks, CheckItem{
			Name:   "mcp_endpoint",
			Status: "fail",
			Detail: fmt.Sprintf("GET %s returned server error HTTP %d", rawURL, status),
		})
		return
	}
	result.Checks = append(result.Checks, CheckItem{
		Name:   "mcp_endpoint",
		Status: "ok",
		Detail: fmt.Sprintf("GET %s reachable (HTTP %d)", rawURL, status),
	})
}

func probeHTTP(ctx context.Context, client *http.Client, method, targetURL string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build request for %s: %w", targetURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	return resp.StatusCode, nil
}
