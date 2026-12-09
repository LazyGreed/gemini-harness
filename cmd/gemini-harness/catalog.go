package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

type argument struct {
	Type         string   `json:"type"`
	Required     bool     `json:"required,omitempty"`
	Default      any      `json:"default,omitempty"`
	Enum         []string `json:"enum,omitempty"`
	Description  string   `json:"description,omitempty"`
	enumAction   string
	blankDefault bool
	alias        string
	packed       bool
	csv          bool
	hidden       bool
	items        string
	minItems     int
	maxItems     int
	desktop      desktopArgumentShape
}

type operation struct {
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	ReadOnly         bool                `json:"read_only"`
	Arguments        map[string]argument `json:"arguments,omitempty"`
	Actions          map[string]bool     `json:"actions_read_only,omitempty"`
	InputSchema      json.RawMessage     `json:"input_schema,omitempty"`
	runStepsSchema   schemaFields
	backend          string
	hideFromDescribe bool
	hideFromTools    bool
}

type arg struct {
	name string
	argument
}

func required(name, kind string) arg {
	return arg{name, argument{Type: kind, Required: true}}
}

func optional(name, kind string) arg {
	return arg{name, argument{Type: kind}}
}

func array(name, items string, minItems, maxItems int) arg {
	return arg{name, argument{Type: "array", Required: minItems > 0, items: items, minItems: minItems, maxItems: maxItems}}
}

func (a arg) withAlias(name string, packed bool) arg {
	a.alias, a.packed = name, packed
	return a
}

func csvArray(name string, minItems int) arg {
	a := array(name, "string", minItems, 64)
	a.alias, a.csv = name+"_csv", true
	return a
}

func (a arg) described(description string) arg {
	a.Description = description
	return a
}

func (a arg) choices(action string, values ...string) arg {
	a.enumAction, a.Enum = action, values
	return a
}

func (a arg) withBlankDefault() arg {
	a.blankDefault = true
	a.Description = strings.TrimSpace(a.Description + " An empty string selects the default.")
	return a
}

const profileDescription = "Operator-configured profile name. The client must know the name configured for this workspace."

func (a argument) aliasType() string {
	if a.packed || a.csv {
		return "string"
	}
	return a.Type
}

func defaulted(name string, value any) arg {
	var kind string
	switch value.(type) {
	case string:
		kind = "string"
	case int:
		kind = "integer"
	case bool:
		kind = "boolean"
	default:
		panic("invalid argument default")
	}
	return arg{name, argument{Type: kind, Default: value}}
}

func signature(backend, name, description string, readOnly bool, args ...arg) operation {
	properties := make(map[string]argument, len(args))
	for _, a := range args {
		properties[a.name] = a.argument
	}
	return operation{Name: name, Description: description, ReadOnly: readOnly, Arguments: properties, backend: backend}
}

func actions(op operation, reads, writes string) operation {
	op.Actions = make(map[string]bool)
	for _, name := range strings.Fields(reads) {
		op.Actions[name] = true
	}
	for _, name := range strings.Fields(writes) {
		op.Actions[name] = false
	}
	action := op.Arguments["action"]
	action.Enum = slices.Sorted(maps.Keys(op.Actions))
	op.Arguments["action"] = action
	return op
}

func harnessCatalog(defaultTimeout int, executionMode ...string) []operation {
	hostMode := len(executionMode) > 0 && executionMode[0] == "host"
	shellExecDesc := "Run a foreground shell command in the Bubblewrap sandbox."
	jobStartDesc := "Start a sandboxed background job and capture its logs. Scope is the authenticated connection. Pass dedupe_key to reuse an active matching job instead of spawning a duplicate."
	verifyStreamDesc := "Verify Git stream ownership and run bounded Bubblewrap checks (supports Quintet v2 single-stream fast-path landing gate)."
	verifyIntegrationDesc := "Verify a bound integration checkout using read-only Bubblewrap checks."
	fileReadDesc := "Read numbered lines from a workspace file or list a directory."
	fileWriteDesc := "Write a workspace file atomically with an optional expected SHA-256 and optional inline LSP diagnostics."
	fileEditDesc := "Replace exact text in a workspace file with an optional expected SHA-256 and optional inline LSP diagnostics."
	multiEditDesc := "Apply multiple exact-text workspace file edits with unpredictable temp files, rollback error reporting, and optional inline LSP diagnostics."
	fileSearchDesc := "Find matching lines in workspace files."
	fileTreeDesc := "List files and directories in a bounded workspace tree."
	if hostMode {
		shellExecDesc = "Run a foreground shell command directly on the host."
		jobStartDesc = "Start a background job directly on the host and capture its logs. Scope is the authenticated connection. Pass dedupe_key to reuse an active matching job instead of spawning a duplicate."
		verifyStreamDesc = "Verify Git stream ownership and run bounded host checks (supports Quintet v2 single-stream fast-path landing gate)."
		verifyIntegrationDesc = "Verify a bound integration checkout using read-only host checks."
		fileReadDesc = "Read numbered lines from a file or list a directory (host mode allows paths outside workspace root)."
		fileWriteDesc = "Write a file atomically with an optional expected SHA-256 and optional inline LSP diagnostics (host mode allows paths outside workspace root)."
		fileEditDesc = "Replace exact text in a file with an optional expected SHA-256 and optional inline LSP diagnostics (host mode allows paths outside workspace root)."
		multiEditDesc = "Apply multiple exact-text file edits with unpredictable temp files, rollback error reporting, and optional inline LSP diagnostics (host mode allows paths outside workspace root)."
		fileSearchDesc = "Find matching lines in files relative to workspace (host mode allows paths outside workspace root)."
		fileTreeDesc = "List files and directories in a bounded tree relative to workspace (host mode allows paths outside workspace root)."
	}
	s := func(name string) arg { return optional(name, "string") }
	i := func(name string) arg { return optional(name, "integer") }
	r := func(name string) arg { return required(name, "string") }
	d := defaulted
	return []operation{
		signature("workflow", "workspace_bootstrap", "Read lean workspace/project bootstrap state (active tasks, Pi skills/tools/commands, counts). Pass full=true for verbose telemetry and AGENTS.md.", true, s("project_id"), d("full", false)),
		signature("handoff", "session_handoff", "Build a compact one-shot session handoff snapshot (projects, tasks, git status/diff stat, running jobs, active PTYs, checkpoints, Pi extensions, LSP, CDP) for fresh-chat continuity.", true, s("repo_path"), s("project_id")),
		signature("config_reload", "config_reload", "Hot-reload workspace .harness/config.toml policy flags (execution_mode, allow_git, allow_network, allow_gpu, cdp_url) without restarting.", false),
		signature("devtools", "repo_map", "Generate a compressed Aider-style repository map (file tree + top-level signatures across common languages or custom regex) in one bounded call.", true, d("path", "."), s("project_id"), d("max_depth", 5), d("max_files", 200), d("max_chars", 12000), s("pattern")),
		signature("devtools", "multi_edit", multiEditDesc, false, array("edits", "object", 1, 64), s("project_id"), d("dry_run", false), d("diagnostics", false)),
		signature("devtools", "test_run", "Run project tests inside the active execution boundary (auto-detect go/pytest/unittest/cargo/npm or pass custom command) with structured pass/fail counts and failure tail.", false, d("repo_path", "."), s("project_id"), d("runner", "auto").choices("", "auto", "go", "pytest", "unittest", "cargo", "npm", "custom"), s("command"), s("target"), s("filter"), d("timeout_sec", 120)),
		signature("devtools", "web_fetch", "Fetch an HTTP(S) URL (including local loopback dev servers) and return readable stripped text or pretty JSON.", true, r("url"), d("max_chars", 12000), d("timeout_sec", 15)),
		signature("devtools", "monitor", "Wait until a condition is met (http, tcp, file, log regex, or pid exit) with bounded polling and early return on match.", true, r("kind").choices("", "http", "tcp", "file", "log", "pid"), r("target"), s("project_id"), s("pattern"), d("status_code", 0), d("invert", false), d("from_start", false), d("on_change", false), d("timeout_sec", 20), d("interval_ms", 250)),
		signature("compute", "file_read", fileReadDesc, true, r("path"), s("project_id"), d("start_line", 1), i("end_line"), i("max_lines")),
		signature("compute", "file_search", fileSearchDesc, true, r("pattern"), d("path", "."), s("project_id"), d("regex", false), s("glob"), d("max_results", 50)),
		signature("compute", "file_tree", fileTreeDesc, true, d("path", "."), s("project_id"), d("max_depth", 3), d("max_entries", 200)),
		signature("jobs", "gpu_status", "Read GPU, CPU, memory and disk telemetry.", true),
		signature("jobs", "job_inspect", "List recent jobs or read a job's status, log tail and metrics.", true, s("job_id"), d("tail_lines", 80), i("cursor"), optional("wait_sec", "number"), optional("include_command", "boolean"), s("project_id")),
		signature("jobs", "job_progress", "Read a compact, low-token progress snapshot for one job (status, elapsed_sec, process-group RSS, cached GPU VRAM/util, latest metrics, and last N log lines).", true, r("job_id"), d("tail_lines", 15), d("include_gpu", true), s("project_id")),
		actions(signature("locks", "resource_lock", "Acquire, renew, release, or inspect lightweight advisory resource leases (e.g. gpu, git, build, port:8091) to coordinate concurrent subagents and jobs.", false,
			d("action", "status"), s("resource"), s("holder"), s("owner_job_id"), d("ttl_sec", 600), s("note"), d("force", false), s("project_id")),
			"status list", "acquire renew release"),
		signature("workflow", "skill_list", "List workspace skills and project overrides.", true, s("project_id")),
		actions(signature("workflow", "skill_manage", "Read a skill or reference file, install a local skill, or remove a workspace skill. Remote installation is unavailable.", false,
			d("action", "read"), s("name"), s("source"), s("project_id"), s("path")), "read read_file", "install_local install_git remove"),
		signature("compute", "file_write", fileWriteDesc, false,
			r("path"), r("content"), s("project_id"), s("expected_sha256"), d("create_parents", true), d("diagnostics", false)),
		signature("compute", "file_edit", fileEditDesc, false,
			r("path"), r("old_text"), r("new_text"), s("project_id"), d("replace_all", false), s("expected_sha256"), d("diagnostics", false)),
		signature("compute", "shell_exec", shellExecDesc, false,
			r("command"), d("cwd", "."), s("project_id"), d("timeout_sec", defaultTimeout), d("read_only", false), d("allow_gpu", true), s("memory_max"), s("credential_profile").described(profileDescription)),
		signature("jobs", "job_start", jobStartDesc, false,
			r("command"), d("cwd", "."), s("name"), s("dedupe_key"), d("allow_gpu", false), i("timeout_sec"), s("metric_regex"), s("task_id"), s("credential_profile").described(profileDescription+" Alias for env_profile."), s("env_profile").described(profileDescription), array("artifact_paths", "string", 0, 0), array("checkpoint_paths", "string", 0, 0), s("checkpoint_path"), optional("cancel_active", "boolean"), i("priority"), s("project_id")),
		actions(signature("jobs", "job_control", "Stop, kill, wait for a background job, or resume job admission.", false,
			s("job_id"), d("action", "stop"), d("wait_sec", 5)), "wait", "stop kill resume_admission"),
		signature("jobs", "job_stop", "Cancel a running or queued background job by job_id.", false, r("job_id")),
		actions(signature("workflow", "project_manage", "List, get, add, refresh, or delete workspace project registrations. To register a public GitHub HTTPS URL without shell access or an existing folder, call upsert with repo_url and omit root_path. The checkout goes under the workspace using the repository slug, which also supplies the default name. For an existing local directory, call upsert with root_path and name. Refresh requires project_id on a GitHub-imported project and fast-forwards a clean checkout from origin. Delete requires project_id and preserves checkout files and task history.", false,
			d("action", "list"), s("project_id"), s("name"), s("root_path"), s("repo_url"), s("description")), "list get", "upsert delete refresh"),
		actions(signature("workflow", "task_manage", "Manage workspace tasks, checkpoints, and worker sessions.", false,
			d("action", "list"), s("task_id"), s("project_id"), s("title"), s("status"), s("goal"), s("label"), s("git_ref"), optional("state", "object").withAlias("state_json", true), s("root_path"),
			s("stream_id"), s("session_id"), s("expected_ref"), s("command"), s("handoff"), i("timeout_sec"), i("cursor"), i("limit"), s("result").choices("complete_handoff", "reported_complete", "reported_failed"), s("summary")),
			"list get list_checkpoints poll session", "create update checkpoint schedule handoff cancel complete_handoff"),
		actions(signature("workflow", "recovery_ledger", "Inspect or transition a task's V2 recovery ledger.", false,
			r("task_id"), d("action", "status"), s("scope").described("Task-specific scope name. Ledger writes other than init require 1 to 80 bytes after trimming surrounding whitespace."), s("evidence"), i("limit"), i("attempt"), s("kind").choices("begin", "edit", "recheck"), s("result").choices("finish", "pass", "fail", "abandoned"), csvArray("failures", 0), s("check_set"), d("incomparable", false), s("progress_key"), s("progress_evidence"), d("assumption", false), i("block_sequence")),
			"status", "init baseline begin finish reopen strategy assumption replan block unblock"),
		actions(signature("workflow", "worktree_manage", "List, verify, create or remove V2 linked Git worktrees.", false,
			d("action", "list"), d("repo_path", "."), s("task_id"), d("kind", "stream").choices("create", "stream", "integration", "review").withBlankDefault(), s("stream_id"), i("attempt"), s("commit"), s("branch"), s("path"), d("force", false), d("include_ignored", false), d("recover", false)),
			"list verify", "create remove"),
		actions(signature("workflow", "v2_stream_plan", "List, define or gate a V2 stream plan.", false,
			d("action", "list"), d("task_id", ""), s("stream_id"), s("worktree_path"), s("base_ref"), csvArray("write_globs", 0), csvArray("read_globs", 0), csvArray("depends", 0), csvArray("read_depends", 0), d("status", "planned").choices("define_stream", "planned").withBlankDefault(), s("repo_path"), s("integration_worktree"), s("integration_ref")),
			"list", "define_stream preflight ready invalidate join_check"),
		signature("workflow", "v2_verify_stream", verifyStreamDesc, false,
			r("stream_id"), s("worktree_path"), s("base_ref"), csvArray("write_globs", 0), array("check_commands", "string", 1, 12).withAlias("check_commands_json", true), r("task_id"), s("expected_ref"), d("landing", false), d("allow_gpu", false), d("require_changes", true), i("timeout_sec")),
		signature("workflow", "v2_verify_integration", verifyIntegrationDesc, false,
			r("task_id"), r("integration_ref"), array("check_commands", "string", 1, 12).withAlias("check_commands_json", true), s("integration_worktree"), s("base_ref"), i("timeout_sec")),
		signature("workflow", "v2_record_verdict", "Record a V2 verdict bound to revisions and evidence.", false,
			r("stream_id"), r("verdict").choices("", "PASS", "FAIL", "NOT RUN", "BLOCKED"), r("task_id"), s("ref"), s("base_ref"), s("mechanical_evidence_id"), csvArray("gui_evidence_ids", 0), d("reviewer_kind", "self_review").choices("", "self_review", "mechanical_only").withBlankDefault(), s("verified_against"), s("summary")),
		actions(signature("desktop", "desktop_manage", "Inspect desktop status or evidence, or manage the isolated desktop.", false,
			d("action", "status"), s("url"), s("task_id"), d("limit", 20)), "status list_evidence", "start stop restart launch_browser"),
		actions(signature("pty", "pty_session", "Manage persistent interactive PTY terminal sessions (shells, REPLs, dev servers) confined to the workspace.", false,
			d("action", "list"), s("session_id"), s("name"), s("command"), d("cwd", "."), s("project_id"), s("input"), d("append_newline", false), s("signal"),
			i("cursor"), d("max_bytes", 16384), d("strip_ansi", true), d("wait_ms", 200), d("settle_ms", 0), s("expect_regex"), d("cols", 120), d("rows", 36)),
			"list read", "open write resize close"),
		actions(signature("lsp", "lsp_query", "Query or refactor via any local language server (auto-detects gopls, ruff, rust-analyzer, tsserver, clangd, or pass server_cmd for any installed LSP).", false,
			d("action", "servers"), s("path"), s("project_id"), s("language"), s("server_cmd"), s("root"), s("query"), s("new_name"), d("line", 1), d("character", 1)),
			"servers definition references hover symbols diagnostics", "rename format stop"),
		signature("search", "symbol_search", "Search workspace symbols and text with Go AST indexing, ripgrep, or a bounded native walker.", true,
			r("query"), d("regex", false), d("case_sensitive", false), d("mode", "auto").choices("", "auto", "go", "text"), csvArray("kinds", 0), csvArray("extensions", 0), d("path", "."), s("project_id"), d("max_results", 100)),
		actions(signature("gitops", "git_ops", "Inspect or update a workspace Git checkout with bounded, workspace-confined commands.", false,
			d("action", "status"), d("repo_path", "."), s("project_id"), csvArray("paths", 0), d("staged", false), s("ref"), d("context", 3), d("stat", false), i("max_count"),
			d("branch_action", "list").choices("", "list", "create", "delete"), s("name"), s("start"), s("message"), d("amend", false), d("allow_empty", false), d("no_verify", false),
			s("remote"), csvArray("refspecs", 0), d("set_upstream", false), d("prune", false), d("tags", false), d("rebase", false),
			d("tag_action", "list").choices("", "list", "create", "delete"),
			d("stash_action", "list").choices("", "list", "push", "pop", "apply", "drop"), d("include_untracked", false).described("Include untracked files for commit or stash."), s("stash_ref")),
			"status diff log", "branch commit fetch pull push tag stash"),
		actions(signature("cdp", "browser_cdp", "Inspect and control a local Chrome/Chromium browser via persistent Chrome DevTools Protocol (CDP) sessions with per-project isolation, responsive resize, console/network capture, and auto-launching headless Chrome.", false,
			d("action", "targets"), s("project_id"), s("target_id"), s("url"), s("expression"), s("selector"), s("text"), s("path"), d("width", 1280), d("height", 720), optional("device_scale_factor", "number"), d("mobile", false), d("max_chars", 8000), d("limit", 50), d("clear", false), d("errors_only", false)),
			"targets dom_snapshot console network", "launch close close_project resize navigate eval click type screenshot"),
		signature("compute", "apply_patch", "Apply a multi-file, multi-hunk unified diff patch atomically inside the workspace with optional inline LSP diagnostics.", false,
			r("patch"), s("project_id"), d("dry_run", false), d("diagnostics", false)),
		actions(signature("checkpoint", "checkpoint_manage", "Create, list, restore, or delete lightweight workspace file checkpoints for safe rollback.", false,
			d("action", "list"), s("project_id"), s("checkpoint_id"), s("label"), csvArray("paths", 0)),
			"list", "create restore delete"),
		signature("codemode", "codemode", "Execute a Pi-style JavaScript (node) or Python script that orchestrates multiple harness tools via `tools.<name>(args)`, `agent()`, `parallel()`, `pipeline()`, `searchTools()`, `describeTool()`, and `text()` in one turn.", false,
			r("code"), d("language", "js"), d("timeout_sec", 60), d("max_tool_calls", 64), d("max_output_chars", 16000)),
		actions(signature("piext", "pi_extensions", "Inspect, install/update/remove packages (npm, git, local), or invoke isolated Pi extension tools and commands.", false,
			d("action", "status"), s("name"), s("source"), optional("args", "object").withAlias("args_json", true)),
			"status pkg_list", "reload call_tool call_command pkg_install pkg_remove pkg_update"),
	}
}

func isWorkflowV2Operation(name string) bool {
	switch name {
	case "v2_stream_plan", "v2_verify_stream", "v2_verify_integration", "v2_record_verdict", "recovery_ledger", "worktree_manage":
		return true
	default:
		return false
	}
}

func pruneDisabledOperations(ops []operation, cfg config) []operation {
	filtered := make([]operation, 0, len(ops))
	for _, op := range ops {
		if cfg.DisableDesktop && op.backend == "desktop" {
			continue
		}
		if !cfg.EnablePiExtensions && op.backend == "piext" {
			continue
		}
		if !cfg.workflowV2Enabled() && isWorkflowV2Operation(op.Name) {
			continue
		}
		filtered = append(filtered, op)
	}
	return filtered
}

func toolSignatures(mode string, catalog map[string]operation, executionMode ...string) []operation {
	compact := []operation{
		signature("gateway", "inspect", "Call a read-only operation. Use describe to find the name and arguments.", true, required("name", "string"), optional("args", "object").withAlias("args_json", true)),
		signature("gateway", "act", "Call a mutating operation. Use describe to find the name and arguments. Pass idempotency_key to safely deduplicate retries. To register a public GitHub repository, call project_manage with action upsert and repo_url.", false, required("name", "string"), optional("args", "object").withAlias("args_json", true), optional("idempotency_key", "string")),
		signature("gateway", "describe", "List operations or give one operation's argument schema and read-only classification. Use query to filter or compact=true for minimal name+description entries.", true, optional("name", "string"), optional("query", "string"), defaulted("compact", false), defaulted("include_schemas", false)),
		signature("gateway", "batch_read", "Run up to 16 independent reads in parallel. Results retain input order.", true, array("calls", "object", 1, maxBatchCalls).withAlias("calls_json", true)),
		signature("gateway", "batch", "Run up to 16 calls in order, stopping on error by default. With parallel=true, every call must be an independent read.", false,
			array("calls", "object", 1, maxBatchCalls).withAlias("calls_json", true), defaulted("parallel", false), optional("stop_on_error", "boolean")),
		codeSignature(executionMode...),
	}
	switch mode {
	case "legacy":
		return append(append([]operation{compact[2]}, sortedOperations(catalog)...), compact[5])
	case "antigravity":
		return append(compact, catalog["read_file"])
	default:
		return compact
	}
}

func readFileSignature() operation {
	return signature("read_file", "read_file", "Read workspace lines with 1-based inclusive StartLine and EndLine, up to 10,000 lines. ByteOffset is unsupported.", true,
		required("Path", "string"), optional("StartLine", "integer"), optional("EndLine", "integer"))
}

func codeSignature(executionMode ...string) operation {
	desc := "Run code in Bubblewrap without GPU or scoped credentials. Supports Python, shell, Bash, JavaScript, Ruby, Perl and Lua when installed."
	if len(executionMode) > 0 && executionMode[0] == "host" {
		desc = "Run code directly on the host without GPU or scoped credentials. Supports Python, shell, Bash, JavaScript, Ruby, Perl and Lua when installed."
	}
	return signature("code", "code_run", desc, false,
		required("code", "string"), defaulted("language", "python"), defaulted("cwd", "."), optional("timeout_sec", "integer"))
}

func sortedOperations(catalog map[string]operation) []operation {
	ops := make([]operation, 0, len(catalog))
	for _, op := range catalog {
		ops = append(ops, op)
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].Name < ops[j].Name })
	return ops
}

func (op operation) validArguments() []string {
	valid := make([]string, 0, len(op.Arguments))
	for k, spec := range op.Arguments {
		if spec.hidden {
			continue
		}
		valid = append(valid, k)
	}
	sort.Strings(valid)
	return valid
}

func (op operation) bind(raw map[string]any) (map[string]any, bool, error) {
	args := make(map[string]any, len(raw))
	for name, value := range raw {
		key, spec, legacy := op.argument(name)
		if key == "" {
			valid := op.validArguments()
			if len(valid) == 0 {
				return nil, false, fmt.Errorf("%s: unknown argument %q (takes no arguments)", op.Name, name)
			}
			return nil, false, fmt.Errorf("%s: unknown argument %q (valid: %s)", op.Name, name, strings.Join(valid, ", "))
		}
		if _, present := raw[key]; legacy && present {
			return nil, false, fmt.Errorf("%s: supply only one of %s and %s", op.Name, key, name)
		}
		if value == nil && !spec.Required && spec.Default == nil && (!spec.packed || legacy) && !spec.csv {
			if key == "target" && op.nestedDesktopTarget() {
				return nil, false, fmt.Errorf("%s: target must be object", op.Name)
			}
			continue
		}
		if legacy && spec.csv {
			input, ok := value.(string)
			if !ok {
				return nil, false, fmt.Errorf("%s: %s must be string", op.Name, name)
			}
			if input == "" && !spec.Required {
				continue
			}
			items := []any{}
			if input != "" {
				for part := range strings.SplitSeq(input, ",") {
					items = append(items, part)
				}
			}
			value = items
		}
		if legacy && spec.packed {
			input, ok := value.(string)
			if !ok {
				return nil, false, fmt.Errorf("%s: %s must be string", op.Name, name)
			}
			if key == "state" {
				// The task handler interprets legacy state only on actions that use it.
				args[name] = input
				continue
			}
			var err error
			value, err = decodeArgumentJSON(input)
			if err != nil {
				return nil, false, fmt.Errorf("%s: %s: %w", op.Name, name, err)
			}
		}
		checked, valid := checkedArgument(spec.Type, value)
		if !valid {
			return nil, false, fmt.Errorf("%s: %s must be %s", op.Name, name, spec.Type)
		}
		if spec.desktop != nil {
			if err := spec.desktop.check(name, checked); err != nil {
				return nil, false, fmt.Errorf("%s: %w", op.Name, err)
			}
		}
		if !legacy && spec.packed {
			if err := checkNativeArgument(checked); err != nil {
				return nil, false, fmt.Errorf("%s: %s: %w", op.Name, name, err)
			}
		}
		if items, ok := checked.([]any); ok {
			if len(items) < spec.minItems || (spec.maxItems > 0 && len(items) > spec.maxItems) {
				return nil, false, fmt.Errorf("%s: %s must contain %d to %d items", op.Name, name, spec.minItems, spec.maxItems)
			}
			if spec.items != "" {
				for i, item := range items {
					if _, ok := checkedArgument(spec.items, item); !ok {
						return nil, false, fmt.Errorf("%s: %s item %d must be %s", op.Name, name, i+1, spec.items)
					}
				}
			}
		}
		if spec.blankDefault && checked == "" {
			checked = spec.Default
		}
		args[key] = checked
	}
	for name, arg := range op.Arguments {
		if _, present := args[name]; present {
			continue
		}
		if arg.Required {
			return nil, false, fmt.Errorf("%s: missing argument %q", op.Name, name)
		}
		if arg.Default != nil {
			args[name] = arg.Default
		}
	}
	if op.runStepsSchema != nil {
		if err := checkRunSteps(op.runStepsSchema, args); err != nil {
			return nil, false, fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	if op.backend == "desktop" && op.Arguments["session_id"].alias == "session" {
		if session, ok := args["session_id"]; ok {
			args["session"] = session
			delete(args, "session_id")
		}
	}
	if op.nestedDesktopTarget() {
		if err := op.validateDesktopTarget(args); err != nil {
			return nil, false, fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	action := ""
	readOnly := op.ReadOnly
	if op.Actions != nil {
		var known bool
		action = strings.ToLower(strings.TrimSpace(args["action"].(string)))
		readOnly, known = op.Actions[action]
		if !known {
			return nil, false, fmt.Errorf("%s: unknown action %q", op.Name, action)
		}
		args["action"] = action
	}
	for name, spec := range op.Arguments {
		if name == "action" || len(spec.Enum) == 0 {
			continue
		}
		if spec.enumAction != "" && spec.enumAction != action {
			path, _ := args["path"].(string)
			if !(op.Name == "worktree_manage" && name == "kind" && path == "" && slices.Contains(worktreeDerivedPathActions, action)) {
				continue
			}
		}
		if value, present := args[name].(string); present && !slices.Contains(spec.Enum, value) {
			return nil, false, fmt.Errorf("%s: %s must be one of %s", op.Name, name, strings.Join(spec.Enum, ", "))
		}
	}
	if op.Name == "task_manage" {
		if action == "complete_handoff" && args["result"] == "reported_complete" {
			if ref, _ := args["expected_ref"].(string); ref == "" {
				return nil, false, fmt.Errorf("%s: expected_ref required for reported_complete", op.Name)
			}
		}
		if err := workflow.ValidateTaskState(action, args); err != nil {
			return nil, false, fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	if op.Name == "project_manage" && action == "delete" {
		if id, _ := args["project_id"].(string); strings.TrimSpace(id) == "" {
			return nil, false, fmt.Errorf("%s: project_id required for delete", op.Name)
		}
	}
	return args, readOnly, nil
}

func (op operation) argument(name string) (string, argument, bool) {
	if spec, ok := op.Arguments[name]; ok {
		return name, spec, false
	}
	for canonical, spec := range op.Arguments {
		if spec.alias != "" && spec.alias == name {
			return canonical, spec, true
		}
	}
	return "", argument{}, false
}

func checkedArgument(kind string, value any) (any, bool) {
	if kinds := strings.Split(kind, "|"); len(kinds) > 1 {
		for _, option := range kinds {
			if checked, ok := checkedArgument(option, value); ok {
				return checked, true
			}
		}
		return nil, false
	}
	switch kind {
	case "string":
		_, ok := value.(string)
		return value, ok
	case "boolean":
		_, ok := value.(bool)
		return value, ok
	case "integer":
		switch n := value.(type) {
		case int:
			return n, true
		case json.Number:
			i, err := n.Int64()
			return int(i), err == nil && int64(int(i)) == i
		case float64:
			if n >= -math.Exp2(63) && n < math.Exp2(63) && math.Trunc(n) == n {
				i := int64(n)
				return int(i), int64(int(i)) == i
			}
		}
	case "number":
		switch n := value.(type) {
		case json.Number:
			f, err := n.Float64()
			return f, err == nil
		case float64:
			return n, !math.IsInf(n, 0) && !math.IsNaN(n)
		case int:
			return float64(n), true
		}
	case "array":
		_, ok := value.([]any)
		return value, ok
	case "object":
		_, ok := value.(map[string]any)
		return value, ok
	}
	return nil, false
}
