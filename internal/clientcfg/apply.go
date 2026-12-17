package clientcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// Apply atomically merges the rendered client configuration into the target's
// JSON or TOML configuration file using internal/safefs. When DryRun is true,
// no directories or files are created or modified.
func Apply(opts ApplyOptions) (ApplyResult, error) {
	r, err := resolveOptions(opts.RenderOptions)
	if err != nil {
		return ApplyResult{}, err
	}
	if !r.info.SupportsApply || r.info.Format == FormatConnector {
		return ApplyResult{}, fmt.Errorf("%w: %s", ErrApplyUnsupported, r.info.Target)
	}

	configPath := resolveConfigPath(r)
	if configPath == "" {
		return ApplyResult{}, fmt.Errorf("%w: no local config path for %s", ErrApplyUnsupported, r.info.Target)
	}

	existing, created, mode, err := readExistingConfig(configPath, r.scope)
	if err != nil {
		return ApplyResult{}, err
	}

	var merged []byte
	switch r.info.Format {
	case FormatJSON:
		merged, err = mergeJSONConfig(existing, r)
	case FormatTOML:
		merged, err = mergeTOMLConfig(existing, r)
	default:
		return ApplyResult{}, fmt.Errorf("unsupported apply format %q", r.info.Format)
	}
	if err != nil {
		return ApplyResult{}, err
	}

	changed := created || !bytes.Equal(existing, merged)
	res := ApplyResult{
		Target:     r.info.Target,
		Transport:  r.transport,
		Scope:      r.scope,
		ConfigPath: configPath,
		DryRun:     opts.DryRun,
		Changed:    changed,
		Created:    created,
		Content:    string(merged),
		Notes:      buildNotes(r),
	}

	if opts.DryRun || !changed {
		return res, nil
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return ApplyResult{}, fmt.Errorf("create config directory %s: %w", filepath.Dir(configPath), err)
	}
	if err := safefs.WriteFileAtomic(configPath, merged, mode); err != nil {
		return ApplyResult{}, fmt.Errorf("write %s atomically: %w", configPath, err)
	}
	return res, nil
}

func readExistingConfig(path string, scope Scope) ([]byte, bool, os.FileMode, error) {
	defaultMode := os.FileMode(0o600)
	if scope == ScopeProject {
		defaultMode = 0o644
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, defaultMode, nil
		}
		return nil, false, defaultMode, fmt.Errorf("stat existing config %s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, defaultMode, fmt.Errorf("read existing config %s: %w", path, err)
	}
	return data, false, info.Mode().Perm(), nil
}

func mergeJSONConfig(existing []byte, r resolvedOptions) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("parse existing JSON config for %s: %w", r.info.Target, err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}

	rootKey := jsonRootKey(r.info.Target, r.scope)
	var servers map[string]any
	if raw, ok := doc[rootKey]; ok && raw != nil {
		cast, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("existing JSON key %q is not an object", rootKey)
		}
		servers = cast
	} else {
		servers = map[string]any{}
	}

	servers[r.serverName] = buildServerEntry(r)
	doc[rootKey] = servers

	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal merged JSON config for %s: %w", r.info.Target, err)
	}
	return append(encoded, '\n'), nil
}

func mergeTOMLConfig(existing []byte, r resolvedOptions) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if _, err := toml.Decode(string(existing), &doc); err != nil {
			return nil, fmt.Errorf("parse existing TOML config for %s: %w", r.info.Target, err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}

	var servers map[string]any
	if raw, ok := doc["mcp_servers"]; ok && raw != nil {
		cast, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("existing TOML table %q is not a table", "mcp_servers")
		}
		servers = cast
	} else {
		servers = map[string]any{}
	}

	servers[r.serverName] = buildServerEntry(r)
	doc["mcp_servers"] = servers

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, fmt.Errorf("encode merged TOML config for %s: %w", r.info.Target, err)
	}
	return buf.Bytes(), nil
}
