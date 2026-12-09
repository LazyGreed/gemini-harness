package routing

// CompactToolReceipt strips noisy default-false, nil, and empty fields from execution
// receipts to reduce MCP tool-result token overhead without dropping semantic data.
func CompactToolReceipt(opName string, res any) any {
	m, ok := res.(map[string]any)
	if !ok {
		return res
	}
	switch opName {
	case "shell_exec", "code_run":
		for _, k := range []string{"canceled", "timed_out", "truncated", "used_systemd_scope", "read_only"} {
			if b, ok := m[k].(bool); ok && !b {
				delete(m, k)
			}
		}
		if m["spill_path"] == nil {
			delete(m, "spill_path")
		}
		if s, ok := m["stderr"].(string); ok && s == "" {
			delete(m, "stderr")
		}
	case "file_write", "file_edit", "multi_edit", "apply_patch":
		for _, k := range []string{"diff_truncated", "dry_run"} {
			if b, ok := m[k].(bool); ok && !b {
				delete(m, k)
			}
		}
	}
	return m
}
