// Package dispatch defines the operation catalog, schema generation, argument binding,
// and compact/legacy MCP dispatch engine.
package dispatch

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/cua"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

// Argument describes one parameter on an Operation.
type Argument struct {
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
	Hidden       bool `json:"-"`
	items        string
	minItems     int
	maxItems     int
	desktop      cua.ArgumentShape
}

// EnumAction returns the action name that scopes this argument's enum, if any.
func (a Argument) EnumAction() string {
	return a.enumAction
}

func (a Argument) aliasType() string {
	if a.packed || a.csv {
		return "string"
	}
	return a.Type
}

// Operation describes a harness tool or action-multiplexed capability.
type Operation struct {
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	ReadOnly         bool                `json:"read_only"`
	Arguments        map[string]Argument `json:"arguments,omitempty"`
	Actions          map[string]bool     `json:"actions_read_only,omitempty"`
	ReadActions      []string            `json:"read_actions,omitempty"`
	WriteActions     []string            `json:"write_actions,omitempty"`
	ArgsHint         string              `json:"args_hint,omitempty"`
	InputSchema      json.RawMessage     `json:"input_schema,omitempty"`
	runStepsSchema   cua.SchemaFields
	piSchema         cua.SchemaFields
	backend          string
	hideFromDescribe bool
	hideFromTools    bool
	aliasIndex       map[string]string
}

// withIndexes returns a copy of op with pre-built O(1) alias lookup maps.
func (op Operation) withIndexes() Operation {
	if len(op.Arguments) == 0 {
		return op
	}
	var idx map[string]string
	for canonical, spec := range op.Arguments {
		if spec.alias != "" {
			if idx == nil {
				idx = make(map[string]string, 4)
			}
			idx[spec.alias] = canonical
		}
	}
	op.aliasIndex = idx
	return op
}

// Backend returns the routing backend identifier for op.
func (op Operation) Backend() string { return op.backend }

// HideFromDescribe reports whether op is omitted from describe listings.
func (op Operation) HideFromDescribe() bool { return op.hideFromDescribe }

// HideFromTools reports whether op is hidden from MCP tools/list.
func (op Operation) HideFromTools() bool { return op.hideFromTools }

// MaxPiSummaryChars is the maximum rune length for Pi tool and command
// descriptions surfaced in catalog listings (describe() and describe(compact=true)).
const MaxPiSummaryChars = 160

// TruncatePiDescription normalizes whitespace and caps a Pi tool/command
// description at <= MaxPiSummaryChars runes for catalog listings.
func TruncatePiDescription(desc string) string {
	normalized := strings.Join(strings.Fields(strings.TrimSpace(desc)), " ")
	if utf8.RuneCountInString(normalized) <= MaxPiSummaryChars {
		return normalized
	}
	runes := []rune(normalized)
	cut := strings.TrimRight(string(runes[:MaxPiSummaryChars-3]), " ,;:-")
	return cut + "..."
}

// PiSummaryEntry describes a Pi tool or command for catalog listing summaries.
type PiSummaryEntry struct {
	Name        string
	Description string
}

// BuildPiDescribeExtra builds the truncated pi_extensions payload merged into
// describe() and describe(compact=true) catalog listings, capping every summary
// at <= MaxPiSummaryChars runes.
func BuildPiDescribeExtra(tools, commands []PiSummaryEntry) map[string]any {
	toolItems := make([]map[string]string, 0, len(tools))
	for _, t := range tools {
		name := t.Name
		if !strings.HasPrefix(name, "pi:") {
			name = "pi:" + name
		}
		toolItems = append(toolItems, map[string]string{
			"name":        name,
			"description": TruncatePiDescription(t.Description),
		})
	}
	cmdItems := make([]map[string]string, 0, len(commands))
	for _, c := range commands {
		cmdItems = append(cmdItems, map[string]string{
			"name":        c.Name,
			"description": TruncatePiDescription(c.Description),
		})
	}
	if len(toolItems) == 0 && len(cmdItems) == 0 {
		return nil
	}
	return map[string]any{
		"pi_extensions": map[string]any{
			"tools":    toolItems,
			"commands": cmdItems,
		},
	}
}

// NewPiToolSummaryOperation constructs a catalog-listing Operation for a Pi tool
// whose Description is capped at <= MaxPiSummaryChars runes. Full untruncated
// descriptions are served via NewPiToolOperation on describe(name="pi:<tool>").
func NewPiToolSummaryOperation(name, description string, inputSchema map[string]any) Operation {
	return NewPiToolOperation(name, TruncatePiDescription(description), inputSchema)
}

// NewPiToolOperation constructs an Operation descriptor for a dynamically registered Pi extension tool.
func NewPiToolOperation(name, description string, inputSchema map[string]any) Operation {
	op := Operation{
		Name:        "pi:" + name,
		Description: description,
		ReadOnly:    false,
		backend:     "piext_direct",
		piSchema:    inputSchema,
	}
	if len(inputSchema) > 0 {
		if encoded, err := json.Marshal(inputSchema); err == nil {
			op.InputSchema = encoded
		}
		if props, ok := inputSchema["properties"].(map[string]any); ok && len(props) > 0 {
			args := make(map[string]Argument, len(props))
			reqSet := make(map[string]bool)
			if reqs, ok := inputSchema["required"].([]any); ok {
				for _, r := range reqs {
					if s, ok := r.(string); ok {
						reqSet[s] = true
					}
				}
			}
			for k, raw := range props {
				m, _ := raw.(map[string]any)
				kind, _ := m["type"].(string)
				if kind == "" {
					kind = "string"
				}
				desc, _ := m["description"].(string)
				args[k] = Argument{Type: kind, Description: desc, Required: reqSet[k]}
			}
			op.Arguments = args
		}
	}
	return op
}

type arg struct {
	name string
	Argument
}

func required(name, kind string) arg {
	return arg{name, Argument{Type: kind, Required: true}}
}

func optional(name, kind string) arg {
	return arg{name, Argument{Type: kind}}
}

func array(name, items string, minItems, maxItems int) arg {
	return arg{name, Argument{Type: "array", Required: minItems > 0, items: items, minItems: minItems, maxItems: maxItems}}
}

func optionalArray(name, items string, minItems, maxItems int) arg {
	a := array(name, items, minItems, maxItems)
	a.Required = false
	return a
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

func defaulted(name string, value any) arg {
	var kind string
	switch value.(type) {
	case string:
		kind = "string"
	case int:
		kind = "integer"
	case float64:
		kind = "number"
	case bool:
		kind = "boolean"
	default:
		panic("invalid argument default")
	}
	return arg{name, Argument{Type: kind, Default: value}}
}

func signature(backend, name, description string, readOnly bool, args ...arg) Operation {
	properties := make(map[string]Argument, len(args))
	for _, a := range args {
		properties[a.name] = a.Argument
	}
	return Operation{Name: name, Description: description, ReadOnly: readOnly, Arguments: properties, backend: backend}
}

func deprecatedAlias(op Operation, replacement string) Operation {
	op.hideFromDescribe = true
	op.hideFromTools = true
	if replacement != "" && !strings.Contains(op.Description, "Deprecated") {
		op.Description = fmt.Sprintf("Deprecated alias for %s. %s", replacement, op.Description)
	}
	return op
}

func actions(op Operation, reads, writes string) Operation {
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

// DesktopCatalog converts CUA desktop tool specs into dispatch Operations.
func DesktopCatalog(names map[string]bool) ([]Operation, error) {
	specs, err := cua.Catalog(names)
	if err != nil {
		return nil, err
	}
	const intentDesc = "Optional human-readable explanation of why this action is being performed (recorded in audit metadata)."
	ops := make([]Operation, 0, len(specs))
	for _, spec := range specs {
		args := make(map[string]Argument, len(spec.Arguments)+1)
		for k, def := range spec.Arguments {
			args[k] = Argument{
				Type:     def.Type,
				Required: def.Required,
				alias:    def.Alias,
				Hidden:   def.Hidden,
				desktop:  def.Shape,
			}
		}
		if _, hasIntent := args["intent"]; !hasIntent {
			args["intent"] = Argument{Type: "string", Description: intentDesc}
		}
		inputSchema := injectOptionalStringProperty(spec.InputSchema, "intent", intentDesc)
		ops = append(ops, Operation{
			Name:             spec.Name,
			Description:      spec.Description,
			ReadOnly:         spec.ReadOnly,
			Arguments:        args,
			InputSchema:      inputSchema,
			runStepsSchema:   spec.RunStepsSchema,
			backend:          "desktop",
			hideFromDescribe: spec.HideFromDescribe,
			hideFromTools:    spec.HideFromTools,
		})
	}
	return ops, nil
}

func injectOptionalStringProperty(raw json.RawMessage, name, description string) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	props, ok := doc["properties"].(map[string]any)
	if !ok {
		return raw
	}
	if _, exists := props[name]; exists {
		return raw
	}
	props[name] = map[string]any{
		"type":        "string",
		"description": description,
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return encoded
}

// HarnessCatalog returns the core harness operation definitions for the active execution mode.
func HarnessCatalog(defaultTimeout int, executionMode ...config.ExecutionMode) []Operation {
	mode := config.ModeSandbox
	if len(executionMode) > 0 {
		mode = executionMode[0].Normalize()
	}
	hostMode := mode.IsHost()
	shellExecDesc := "Run a foreground shell command in the Bubblewrap sandbox."
	jobStartDesc := "Start a sandboxed background job and capture its logs. Scope is the authenticated connection. Pass dedupe_key to reuse an active matching job instead of spawning a duplicate."
	testRunDesc := "Run project tests in the Bubblewrap sandbox (auto-detect go/pytest/unittest/cargo/npm/vitest/jest/bun or pass custom command) with structured pass/fail counts, execution receipt, and failure tail."
	verifyStreamDesc := "Verify Git stream ownership and run bounded Bubblewrap checks (supports Quintet v2 single-stream fast-path landing gate)."
	verifyIntegrationDesc := "Verify a bound integration checkout using read-only Bubblewrap checks."
	fileReadDesc := "Read numbered lines from a workspace file or list a directory."
	fileWriteDesc := "Write a workspace file atomically with an optional expected SHA-256, execution receipt, and optional inline LSP diagnostics."
	fileEditDesc := "Apply single or multi-file exact-text workspace edits atomically with optional expected SHA-256, dry_run preview, rollback reporting, execution receipt, and inline LSP diagnostics."
	multiEditDesc := "Apply multiple exact-text workspace file edits with unpredictable temp files, rollback error reporting, and optional inline LSP diagnostics."
	fileSearchDesc := "Search workspace files and symbols (literal, regex, glob, extensions, case sensitivity, and Go AST symbol kinds)."
	fileTreeDesc := "List files and directories in a bounded workspace tree."
	applyPatchDesc := "Apply a multi-file, multi-hunk unified diff patch atomically inside the workspace with execution receipt and optional inline LSP diagnostics."
	if hostMode {
		shellExecDesc = "Run a foreground shell command directly on the native Linux host."
		jobStartDesc = "Start a native Linux background job and capture its logs. Scope is the authenticated connection. Pass dedupe_key to reuse an active matching job instead of spawning a duplicate."
		testRunDesc = "Run project tests on the native Linux runtime (auto-detect go/pytest/unittest/cargo/npm/vitest/jest/bun or pass custom command) with structured pass/fail counts, execution receipt, and failure tail."
		verifyStreamDesc = "Verify Git stream ownership and run bounded native checks (supports Quintet v2 single-stream fast-path landing gate)."
		verifyIntegrationDesc = "Verify a bound integration checkout using bounded native checks."
		fileReadDesc = "Read numbered lines from a file or list a directory (host mode allows paths outside workspace root)."
		fileWriteDesc = "Write a file atomically with an optional expected SHA-256, execution receipt, and optional inline LSP diagnostics (host mode allows paths outside workspace root)."
		fileEditDesc = "Apply single or multi-file exact-text edits atomically with optional expected SHA-256, dry_run preview, rollback reporting, execution receipt, and inline LSP diagnostics (host mode allows paths outside workspace root)."
		multiEditDesc = "Apply multiple exact-text file edits with unpredictable temp files, rollback error reporting, and optional inline LSP diagnostics (host mode allows paths outside workspace root)."
		fileSearchDesc = "Search files and symbols relative to workspace (literal, regex, glob, extensions, case sensitivity, and Go AST symbol kinds; host mode allows paths outside workspace root)."
		fileTreeDesc = "List files and directories in a bounded tree relative to the workspace (host mode allows paths outside workspace root)."
		applyPatchDesc = "Apply a multi-file, multi-hunk unified diff patch atomically with execution receipt and optional inline LSP diagnostics (host mode allows paths outside workspace root; use standard diff -u headers `--- /abs/path` and `+++ /abs/path` for absolute paths)."
	}
	s := func(name string) arg { return optional(name, "string") }
	i := func(name string) arg { return optional(name, "integer") }
	r := func(name string) arg { return required(name, "string") }
	d := defaulted
	return []Operation{
		signature("workflow", "workspace_bootstrap", "Read lean workspace/project bootstrap state (effective context including AGENTS.md/GEMINI.md/CLAUDE.md, nested and optional path-scoped guidance, active tasks, Pi skills/tools/commands, runtime counts). Pass path for ancestor guidance along a relative path, or full=true for verbose runtime telemetry (GPU, desktop, LSP, PTY, CDP) and full Pi descriptions.", true, s("project_id").withAlias("project", false), s("path"), d("full", false)),
		signature("handoff", "session_handoff", "Build a compact one-shot session handoff snapshot (projects, tasks, recovery ledgers, git status/diff stat, running jobs, active PTYs, checkpoints, Pi extensions, LSP, CDP) for fresh-chat continuity.", true, s("repo_path").withAlias("path", false), s("project_id").withAlias("project", false), d("full", false)),
		signature("config_reload", "config_reload", fmt.Sprintf("Hot-reload workspace .harness/config.toml policy flags (%s) without restarting.", config.LiveReloadableSummary()), false),
		signature("devtools", "repo_map", "Generate a compressed Aider-style repository map (file tree + top-level signatures across common languages or custom regex) in one bounded call.", true, d("path", "."), s("project_id").withAlias("project", false), d("max_depth", 5), d("max_files", 200), d("max_chars", 12000), s("pattern")),
		deprecatedAlias(signature("devtools", "multi_edit", multiEditDesc, false, array("edits", "object", 1, 64), s("project_id"), d("dry_run", false), d("diagnostics", false)), "file_edit(edits=...)"),
		signature("devtools", "test_run", testRunDesc, false, d("repo_path", ".").withAlias("path", false), s("project_id").withAlias("project", false), d("runner", "auto").choices("", "auto", "go", "pytest", "unittest", "cargo", "npm", "vitest", "jest", "bun", "custom"), s("command"), s("target"), s("package"), s("filter"), d("verbose", false), d("timeout_sec", 120)),
		signature("devtools", "web_fetch", "Fetch an HTTP(S) URL (including local loopback dev servers) and return readable stripped text or pretty JSON.", true, r("url"), d("max_chars", 12000), d("timeout_sec", 15)),
		signature("devtools", "monitor", "Wait until a condition is met (http, tcp, file, log regex, or pid exit) with bounded polling and early return on match.", true, r("kind").choices("", "http", "tcp", "file", "log", "pid"), s("target"), s("job_id"), s("session_id"), s("project_id"), s("pattern"), d("status_code", 0), d("invert", false), d("from_start", false), d("on_change", false), d("ephemeral", false), d("timeout_sec", 20), d("interval_ms", 250)),
		signature("compute", "file_read", fileReadDesc, true, r("path"), s("project_id").withAlias("project", false), d("start_line", 1), i("end_line"), d("max_lines", 400), i("max_entries")),
		signature("compute", "file_search", fileSearchDesc, true, s("pattern"), s("query"), d("path", "."), s("project_id").withAlias("project", false), d("mode", "text").choices("", "text", "auto", "go"), d("regex", false), optional("case_sensitive", "boolean"), s("glob"), csvArray("kinds", 0), csvArray("extensions", 0), d("context_lines", 0), d("output_mode", "matches").choices("", "matches", "files", "count"), d("max_results", 50)),
		signature("compute", "file_tree", fileTreeDesc, true, d("path", "."), s("project_id").withAlias("project", false), d("max_depth", 3), d("max_entries", 200), d("include_ignored", false), d("format", "tree").choices("", "both", "tree", "json")),
		signature("jobs", "gpu_status", "Read GPU, CPU, memory and disk telemetry.", true),
		signature("jobs", "job_inspect", "List recent jobs or inspect one job (status, cursor logs, metrics; use mode=progress for compact RSS/GPU/tail polling; set wait_for_exit=true with wait_sec to block until exit or timeout).", true, s("job_id"), d("mode", "full").choices("", "full", "progress"), i("tail_lines"), i("tail_chars"), i("cursor"), i("limit"), d("strip_ansi", true), s("pattern"), optional("wait_sec", "number"), d("wait_for_exit", false), optional("include_command", "boolean"), d("include_gpu", true), s("project_id").withAlias("project", false)),
		deprecatedAlias(signature("jobs", "job_progress", "Read a compact, low-token progress snapshot for one job (status, elapsed_sec, process-group RSS, cached GPU VRAM/util, latest metrics, and last N log lines).", true, r("job_id"), d("tail_lines", 15), d("include_gpu", true), s("project_id")), "job_inspect(mode=progress)"),
		actions(signature("locks", "resource_lock", "Acquire, renew, release, or inspect lightweight advisory resource leases (e.g. gpu, git, build, port:8091) to coordinate concurrent subagents and jobs.", false,
			d("action", "status"), s("resource"), s("holder"), s("owner_job_id"), d("ttl_sec", 600), s("note"), d("force", false), s("project_id")),
			"status list", "acquire renew release"),
		actions(signature("teamboard", "team_board", "Collaborate across autonomous Gemini conversations via a persistent peer-to-peer Team Board (join, leave, status, read, post, claim, release).", false,
			d("action", "status"), d("board", "default"), s("participant_id"), s("handle").withAlias("name", false),
			s("url").withAlias("board_url", false), s("credential_profile"), s("body").withAlias("message", false), s("to"),
			i("reply_to"), d("kind", "message").choices("", "message", "blocker", "decision"),
			optional("refs", "object"), s("scope"), array("scopes", "string", 0, 32), i("ttl_sec"), s("note"),
			i("cursor"), d("limit", 50), d("wait_sec", 0),
			s("project_id").withAlias("project", false), s("machine_id"), s("mcp_instance")),
			"status read", "join leave post claim release"),
		deprecatedAlias(signature("workflow", "skill_list", "List workspace skills and project overrides.", true, s("project_id")), "skill_manage(action=list)"),
		actions(signature("workflow", "skill_manage", "List workspace skills and project overrides, inspect contract quarantine status/diffs, read a skill or reference file, install a local skill, or remove a workspace skill. Remote installation is unavailable.", false,
			d("action", "read"), s("name"), s("source"), s("project_id"), s("path"), s("query"), s("scope"), d("compact", false), d("only_quarantined", false)), "list read read_file quarantine_status quarantine_diff", "install_local remove"),
		signature("compute", "file_write", fileWriteDesc, false,
			r("path"), r("content"), s("project_id"), s("expected_sha256"), d("create_parents", true), d("diagnostics", false)),
		signature("compute", "file_edit", fileEditDesc, false,
			s("path"), s("old_text"), s("new_text"), array("edits", "object", 0, 64), s("project_id").withAlias("project", false), d("replace_all", false), s("expected_sha256"), d("dry_run", false), d("diagnostics", false)),
		signature("compute", "shell_exec", shellExecDesc, false,
			r("command"), d("cwd", ".").withAlias("path", false), s("project_id").withAlias("project", false), d("timeout_sec", defaultTimeout), d("read_only", false), d("allow_gpu", true), d("login_shell", false), s("stdin"), i("max_output_chars"), d("merge_stderr", false), s("credential_profile").described(profileDescription)),
		signature("jobs", "job_start", jobStartDesc, false,
			r("command"), d("cwd", ".").withAlias("path", false), s("name"), s("dedupe_key"), d("allow_gpu", false), i("timeout_sec"), s("metric_regex"), s("task_id"), s("credential_profile").described(profileDescription+" Alias for env_profile."), s("env_profile").described(profileDescription), array("artifact_paths", "string", 0, 0), array("checkpoint_paths", "string", 0, 0), s("checkpoint_path"), optional("cancel_active", "boolean"), i("priority"), s("project_id").withAlias("project", false)),
		actions(signature("jobs", "job_control", "Stop, kill, wait for a background job, or resume job admission.", false,
			s("job_id"), d("action", "stop"), d("wait_sec", 5.0)), "wait", "stop kill resume_admission"),
		deprecatedAlias(signature("jobs", "job_stop", "Cancel a running or queued background job by job_id.", false, r("job_id")), "job_control(action=stop)"),
		actions(signature("workflow", "project_manage", "List, get, add, refresh, or delete workspace project registrations. To register a public GitHub HTTPS URL without shell access or an existing folder, call upsert with repo_url and omit root_path. The checkout goes under the workspace using the repository slug, which also supplies the default name. For an existing local directory, call upsert with root_path and name. Refresh requires project_id on a GitHub-imported project and fast-forwards a clean checkout from origin. Delete requires project_id and preserves checkout files and task history.", false,
			d("action", "list"), s("project_id"), s("name"), s("root_path").withAlias("path", false), s("repo_url"), s("description")), "list get", "upsert delete refresh"),
		actions(signature("workflow", "task_manage", "Manage workspace tasks, checkpoints, and worker sessions.", false,
			d("action", "list"), s("task_id"), s("project_id"), s("title"), s("status"), s("goal"), s("label"), s("git_ref"), optional("state", "object").withAlias("state_json", true), s("root_path"),
			s("stream_id"), s("session_id"), s("expected_ref"), s("command"), s("handoff"), csvArray("scope", 0), csvArray("forbidden", 0), array("acceptance_commands", "string", 0, 12).withAlias("acceptance_commands_json", true), i("timeout_sec"), i("cursor"), i("limit"), s("result").choices("complete_handoff", "reported_complete", "reported_failed"), s("summary")),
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
			d("action", "list"), s("session_id"), s("name"), s("command"), s("data"), d("cwd", ".").withAlias("path", false), s("project_id").withAlias("project", false), optional("env", "object"), s("input"), d("append_newline", false), s("signal"),
			i("cursor"), d("max_bytes", 16384), d("strip_ansi", true), d("wait_ms", 200), d("settle_ms", 0), s("expect_regex"), d("cols", 120), d("rows", 36)),
			"list read attach", "open write exec resize close"),
		actions(signature("lsp", "lsp_query", "Query or refactor via any local language server (auto-detects gopls, ruff, rust-analyzer, tsserver, clangd, or pass server_cmd for any installed LSP).", false,
			d("action", "servers"), s("path"), s("project_id"), s("language"), s("server_cmd"), s("root"), s("query"), s("new_name"), d("line", 1), d("character", 1), i("limit")),
			"servers definition references hover symbols diagnostics", "rename format stop"),
		deprecatedAlias(signature("search", "symbol_search", "Search workspace symbols and text with Go AST indexing, ripgrep, or a bounded native walker.", true,
			r("query"), d("regex", false), d("case_sensitive", false), d("mode", "auto").choices("", "auto", "go", "text"), csvArray("kinds", 0), csvArray("extensions", 0), d("path", "."), s("project_id"), d("max_results", 100)), "file_search(mode=auto|go)"),
		actions(signature("gitops", "git_ops", "Inspect or update a workspace Git checkout with bounded, workspace-confined commands.", false,
			d("action", "status"), d("repo_path", ".").withAlias("path", false), s("project_id").withAlias("project", false), csvArray("paths", 0), d("staged", false), s("ref"), d("context", 3), d("stat", false), i("max_count"),
			s("grep"), s("author"), s("since"), s("until"), d("include_remote", false), i("start_line"), i("end_line"),
			d("branch_action", "list").choices("", "list", "create", "delete"), s("name"), s("start"), s("message"), d("amend", false), d("allow_empty", false), d("no_verify", false),
			s("remote"), csvArray("refspecs", 0), d("set_upstream", false), d("prune", false), d("tags", false), d("rebase", false),
			d("tag_action", "list").choices("", "list", "create", "delete"),
			d("stash_action", "list").choices("", "list", "push", "pop", "apply", "drop"), d("include_untracked", false).described("Include untracked files for commit or stash."), s("stash_ref")),
			"status diff log show blame", "branch commit fetch pull push tag stash"),
		actions(signature("cdp", "browser_cdp", "Inspect and control local Chromium (CDP), LibreWolf/Firefox (WebDriver BiDi), or live open tabs via the browser-bridge WebExtension, with per-project isolation, accessibility snapshots, DOM diffing, console/network capture, screenshots, and responsive verification.", false,
			d("action", "targets"), s("project_id"), s("target_id"), d("backend", "auto"), s("browser"), d("headless", true), d("new_tab", false), s("url"), s("expression"), s("selector"), s("text"), s("path"), d("inline_image", false), d("width", 1280), d("height", 720), optional("device_scale_factor", "number"), d("mobile", false), d("max_chars", 8000), d("limit", 50), d("clear", false), d("errors_only", false), s("request_id"), i("max_bytes"), i("max_depth"), i("max_nodes"), d("interactive_only", false), d("include_warnings", true), optional("before", "object"), optional("after", "object"), array("viewports", "", 0, 16),
			optional("x", "number"), optional("y", "number"), optional("end_x", "number"), optional("end_y", "number"), s("coord_space").choices("normalized", "pixel").withBlankDefault(), optional("delta_x", "number"), optional("delta_y", "number"), s("key"), array("keys", "string", 0, 16), array("steps", "object", 0, 64), d("observe", false), d("include_screenshot", false), i("wait_ms"), s("intent").described("Optional human-readable explanation of why this action is being performed (recorded in audit metadata).")),
			"targets dom_snapshot capture_dom_snapshot dom_diff accessibility_snapshot console console_errors network network_body bridge_status wait",
			"launch close close_project close_tab resize navigate eval click double_click right_click hover drag_and_drop type scroll press_key hotkey go_back go_forward run_steps screenshot responsive_verify"),
		signature("compute", "apply_patch", applyPatchDesc, false,
			r("patch"), s("project_id").withAlias("project", false), d("dry_run", false), d("diagnostics", false)),
		actions(signature("checkpoint", "checkpoint_manage", "Create, list, restore, or delete lightweight checkpoints of workspace-confined regular files for safe rollback (directories are not supported; auto-checkpoints are skipped for out-of-workspace host edits).", false,
			d("action", "list"), s("project_id"), s("checkpoint_id"), s("label"), csvArray("paths", 0)),
			"list", "create restore delete"),
		signature("codemode", "codemode", "Execute a Pi-style JavaScript (Bun/Node), Python, or declarative JSON plan orchestrating harness tools via `tools.<name>(args)`, `vars`, `parallelRead()`/`parallel_read()`, `selectFields()`/`select_fields()` (alias `select()`), `when()`, and `parallel()` in one turn.", false,
			s("project_id"), s("code"), optional("plan", "object"), optional("vars", "object"), csvArray("select", 0), d("language", "js"), d("timeout_sec", 60), d("max_tool_calls", 64), d("max_output_chars", 16000)),
		actions(signature("piext", "pi_extensions", "Inspect Pi extensions and contract quarantine status/diffs, verify package compatibility, install/update/remove packages (npm, git, local), or invoke native Pi extension tools and commands.", false,
			d("action", "status"), s("name"), s("kind").choices("", "pi_tool", "pi_command"), s("key"), s("source"), s("path"), optional("args", "object").withAlias("args_json", true)),
			"status pkg_list compat quarantine_status quarantine_diff", "reload call_tool call_command pkg_install pkg_remove pkg_update"),
		deprecatedAlias(signature("pi_compat", "pi_compat", "Verify Pi extension package compatibility against the native Linux runtime without launching sidecars.", true,
			r("path")), "pi_extensions(action=compat)"),
		actions(signature("contextmode", "context_mode", "Index, query (deterministic BM25 + exact-match), recall temporal windows, compact sequences, read line ranges, list, get, or delete large local tool outputs without model calls.", false,
			d("action", "list"), s("entry_id"), s("source"), s("content"), optional("metadata", "object"), s("query"), csvArray("entry_ids", 0), s("source_prefix"), s("since"), s("until"), s("since_expr"), i("max_hits"), i("max_bytes"), i("max_output_chars"), i("context_lines"), i("max_samples"), i("max_excerpt_bytes"), i("keep_recent"), i("max_summary_bytes"), s("digest_source"), d("regex", false), d("line_numbers", true), i("start_line"), i("end_line")),
			"query recall read_range list get", "index compact delete"),
		actions(signature("artifacts", "artifact_manage", "Store, inspect, read, list, or delete typed binary/text artifacts (reports, screenshots, logs, diffs) under confined workspace state.", false,
			d("action", "list"), s("artifact_id"), s("name"), s("kind").choices("", "report", "screenshot", "binary", "log", "diff", "other"), s("mime_type"), s("content"), s("content_base64"), optional("labels", "object"), s("session_id"), s("name_prefix"), i("max_bytes"), i("limit")),
			"get read list", "put delete"),
		actions(signature("semantic", "semantic_nav", "Navigate repository symbols, references, dependency graphs, and affected files using a deterministic local semantic index.", false,
			d("action", "symbols"), s("project_id").withAlias("project", false), s("query"), s("kind").choices("", "func", "method", "type", "struct", "interface", "class", "const", "var", "import", "package"), s("symbol"), s("path"), csvArray("changed_paths", 0), d("limit", 50)),
			"symbols references dependencies affected_files", "refresh"),
		actions(signature("machine_route", "machine_route", "Register, unregister, list, or execute commands on local or remote SSH machines.", false,
			d("action", "list"), s("machine_id"), s("label"), s("transport").choices("", "local", "ssh"), s("host"), s("user"), i("port"), s("workspace_root"), csvArray("tags", 0), d("enabled", true), s("tag"), s("command"), array("args", "string", 0, 64), s("work_dir"), array("env", "string", 0, 64), s("stdin"), i("timeout_sec")),
			"list", "register unregister exec"),
		signature("adaptive", "adaptive_plan", "Deterministically choose an execution strategy (sync, background, batch, codemode) and timeout from an operation profile.", true,
			r("tool_name"), s("command"), i("estimated_ms"), i("item_count"), s("caller_preference").choices("", "sync", "background", "batch", "codemode"), d("background_allowed", true), d("batchable", false), csvArray("hints", 0)),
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

func shouldHideForProfile(name, profile string) bool {
	switch profile {
	case "full":
		return false
	case "lean":
		switch name {
		case "adaptive_plan", "artifact_manage", "resource_lock", "semantic_nav",
			"pty_session", "codemode", "monitor", "task_manage", "config_reload",
			"pi_extensions", "team_board", "machine_route", "browser_cdp":
			return true
		}
		return false
	default: // "standard"
		return name == "adaptive_plan"
	}
}

// PruneDisabledOperations filters out operations disabled by cfg.
func PruneDisabledOperations(ops []Operation, cfg config.Config) []Operation {
	profile := cfg.EffectiveToolProfile()
	filtered := make([]Operation, 0, len(ops))
	for _, op := range ops {
		if (cfg.DisableDesktop || !cfg.IsHostMode()) && op.backend == "desktop" {
			continue
		}
		if !cfg.IsHostMode() && op.backend == "pty" {
			continue
		}
		if !cfg.EnablePiExtensions && op.backend == "piext" {
			if op.Name == "pi_extensions" {
				// Keep status and compat available even when the Pi extension runtime is disabled.
				pruned := op
				pruned.Description = "Inspect Pi extension status or verify package compatibility (runtime disabled; enable_pi_extensions=true enables package install and tool invocation)."
				pruned.Actions = map[string]bool{"status": true, "compat": true}
				pruned.Arguments = maps.Clone(op.Arguments)
				if actArg, ok := pruned.Arguments["action"]; ok {
					actArg.Enum = []string{"compat", "status"}
					pruned.Arguments["action"] = actArg
				}
				if shouldHideForProfile(pruned.Name, profile) {
					pruned.hideFromDescribe = true
				}
				filtered = append(filtered, pruned)
			}
			continue
		}
		if !cfg.WorkflowV2Enabled() && isWorkflowV2Operation(op.Name) {
			continue
		}
		pruned := op
		if !cfg.EnableTeamBoard && pruned.Name == "team_board" {
			pruned.Description = "Collaborate via a remote Team Board (pass url and credential_profile; local embedded board disabled unless enable_team_board=true)."
			pruned.hideFromDescribe = true
		}
		if !cfg.AllowMachineRoute && pruned.Name == "machine_route" {
			pruned.hideFromDescribe = true
		}
		if !cfg.AllowBrowserCDP && pruned.Name == "browser_cdp" {
			pruned.hideFromDescribe = true
		}
		if shouldHideForProfile(pruned.Name, profile) {
			pruned.hideFromDescribe = true
		}
		filtered = append(filtered, pruned)
	}
	return filtered
}

// ToolSignatures builds the published MCP tool surface for toolMode.
func ToolSignatures(mode string, catalog map[string]Operation) []Operation {
	compact := []Operation{
		signature("gateway", "inspect", "Call a read-only operation. Use describe to find the name and arguments.", true, required("name", "string"), optional("args", "object").withAlias("args_json", true)),
		signature("gateway", "act", "Call a mutating operation. Use describe to find the name and arguments. Pass idempotency_key to safely deduplicate retries. To register a public GitHub repository, call project_manage with action upsert and repo_url.", false, required("name", "string"), optional("args", "object").withAlias("args_json", true), optional("idempotency_key", "string")),
		signature("gateway", "describe", "List operations or give one operation's argument schema and read-only classification. Use query for ranked intent discovery, name (and optional action) for focused schemas, names for batch schemas, or include_schemas=true for all schemas.", true, optional("name", "string"), optionalArray("names", "string", 1, MaxBatchCalls), optional("action", "string"), optional("query", "string"), defaulted("compact", false), defaulted("include_schemas", false)),
		signature("gateway", "batch_read", "Run up to 16 independent reads in parallel. Results retain input order.", true, array("calls", "object", 1, MaxBatchCalls).withAlias("calls_json", true)),
		signature("gateway", "batch", "Run up to 16 calls in order, stopping on error by default. With parallel=true, every call must be an independent read.", false,
			array("calls", "object", 1, MaxBatchCalls).withAlias("calls_json", true), defaulted("parallel", false), optional("stop_on_error", "boolean")),
		CodeSignature(),
	}
	switch mode {
	case "legacy":
		return append(append([]Operation{compact[2]}, SortedOperations(catalog)...), compact[5])
	case "antigravity":
		return append(compact, catalog["read_file"])
	default:
		return compact
	}
}

// ReadFileSignature returns the Antigravity compatibility read_file signature.
func ReadFileSignature() Operation {
	return signature("read_file", "read_file", "Read workspace lines with 1-based inclusive StartLine and EndLine, up to 10,000 lines. ByteOffset is unsupported.", true,
		required("Path", "string"), optional("StartLine", "integer"), optional("EndLine", "integer"))
}

// CodeSignature returns the code_run published tool signature.
func CodeSignature() Operation {
	return signature("code", "code_run", "Run code directly on the native Linux host. Supports Python, shell, Bash, JavaScript, Ruby, Perl and Lua when installed. Set background=true for long-running commands (>45s) to launch a managed background job and return job_id immediately; explicit timeout_sec > 45 without stdin auto-promotes to a background job unless background=false is explicitly passed.", false,
		required("code", "string"), defaulted("language", "python"), defaulted("cwd", ".").withAlias("path", false), optional("project_id", "string").withAlias("project", false), optional("stdin", "string"), optional("max_output_chars", "integer"), optional("timeout_sec", "integer"), defaulted("background", false))
}

// SortedOperations returns all operations in catalog sorted by Name.
func SortedOperations(catalog map[string]Operation) []Operation {
	ops := make([]Operation, 0, len(catalog))
	for _, op := range catalog {
		ops = append(ops, op)
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].Name < ops[j].Name })
	return ops
}

// GatewayTools converts Operation definitions into MCP gateway.Tool descriptors.
func GatewayTools(ops []Operation, structuredOutput ...bool) []gateway.Tool {
	includeOutputSchema := len(structuredOutput) > 0 && structuredOutput[0]
	tools := make([]gateway.Tool, 0, len(ops))
	for _, op := range ops {
		var outSchema json.RawMessage
		if includeOutputSchema {
			outSchema = op.OutputSchema()
		}
		tool := gateway.Tool{
			Name: op.Name, Description: op.Description, ReadOnly: op.ReadOnly, Hidden: op.hideFromTools,
			InputSchema: op.Schema(), OutputSchema: outSchema, Properties: map[string]string{}, RequiredAliases: map[string]string{},
		}
		for name, a := range op.Arguments {
			tool.Properties[name] = a.Type
			if a.alias != "" {
				tool.Properties[a.alias] = a.aliasType()
			}
			if a.Required {
				tool.Required = append(tool.Required, name)
				if a.alias != "" {
					tool.RequiredAliases[name] = a.alias
				}
			}
		}
		tools = append(tools, tool)
	}
	return tools
}

// BuildArgsHint formats non-hidden arguments into a compact, deterministic hint string
// (required args with '*', defaulted args as 'k=v', optional args with '?'), capped cleanly at ~120 chars.
func (op Operation) BuildArgsHint() string {
	return op.buildArgsHint(120)
}

func (op Operation) buildArgsHint(maxArgsHintLen int) string {
	if len(op.Arguments) == 0 || maxArgsHintLen <= 0 {
		return ""
	}
	var reqArgs, defArgs, optArgs []string
	skipAction := len(op.Actions) > 0
	for name, spec := range op.Arguments {
		if spec.Hidden {
			continue
		}
		if skipAction && name == "action" {
			continue
		}
		switch {
		case spec.Required:
			reqArgs = append(reqArgs, name)
		case spec.Default != nil:
			defArgs = append(defArgs, name)
		default:
			optArgs = append(optArgs, name)
		}
	}
	sort.Strings(reqArgs)
	sort.Strings(defArgs)
	sort.Strings(optArgs)

	parts := make([]string, 0, len(reqArgs)+len(defArgs)+len(optArgs))
	for _, name := range reqArgs {
		parts = append(parts, name+"*")
	}
	for _, name := range defArgs {
		def := op.Arguments[name].Default
		if s, ok := def.(string); ok && s == "" {
			parts = append(parts, name+`=""`)
		} else {
			parts = append(parts, fmt.Sprintf("%s=%v", name, def))
		}
	}
	for _, name := range optArgs {
		parts = append(parts, name+"?")
	}
	if len(parts) == 0 {
		return ""
	}

	var b strings.Builder
	for i, part := range parts {
		sep := ""
		if i > 0 {
			sep = ", "
		}
		reserve := 0
		if i < len(parts)-1 {
			reserve = 5 // ", ..."
		}
		if b.Len()+len(sep)+len(part)+reserve > maxArgsHintLen {
			if b.Len() == 0 {
				if maxArgsHintLen <= 3 {
					return part[:min(len(part), maxArgsHintLen)]
				}
				if len(part) <= maxArgsHintLen {
					return part
				}
				return part[:maxArgsHintLen-3] + "..."
			}
			b.WriteString(", ...")
			break
		}
		b.WriteString(sep)
		b.WriteString(part)
	}
	return b.String()
}

func (op Operation) validArguments() []string {
	valid := make([]string, 0, len(op.Arguments))
	for k, spec := range op.Arguments {
		if spec.Hidden {
			continue
		}
		valid = append(valid, k)
	}
	sort.Strings(valid)
	return valid
}

type precomputedActionSpec struct {
	allowed map[string]struct{}
	fields  []string
}

var precomputedActionSchemas map[string]map[string]precomputedActionSpec

func init() {
	precomputedActionSchemas = make(map[string]map[string]precomputedActionSpec, len(actionSchemasByOp))
	for opName, table := range actionSchemasByOp {
		actionsMap := make(map[string]precomputedActionSpec, len(table))
		for act, spec := range table {
			reqFields := strings.Fields(spec.required)
			optFields := strings.Fields(spec.optional)
			allowed := make(map[string]struct{}, 2+len(reqFields)+len(optFields))
			allowed["action"] = struct{}{}
			allowed["project_id"] = struct{}{}
			for _, k := range reqFields {
				allowed[k] = struct{}{}
			}
			for _, k := range optFields {
				allowed[k] = struct{}{}
			}
			fields := make([]string, 0, len(allowed))
			for k := range allowed {
				fields = append(fields, k)
			}
			sort.Strings(fields)
			actionsMap[act] = precomputedActionSpec{
				allowed: allowed,
				fields:  fields,
			}
		}
		precomputedActionSchemas[opName] = actionsMap
	}
}

func (op Operation) lookupActionSchema(action string) (precomputedActionSpec, bool) {
	table, ok := precomputedActionSchemas[op.Name]
	if !ok {
		return precomputedActionSpec{}, false
	}
	spec, ok := table[action]
	return spec, ok
}

func (op Operation) isActionArgAllowed(pre precomputedActionSpec, key string) bool {
	if key == "action" {
		return true
	}
	if _, ok := pre.allowed[key]; !ok {
		return false
	}
	a, exists := op.Arguments[key]
	return exists && !a.Hidden
}

func (op Operation) formatActionAllowedArgs(pre precomputedActionSpec) []string {
	valid := make([]string, 0, len(pre.fields))
	for _, k := range pre.fields {
		if k == "action" {
			valid = append(valid, k)
			continue
		}
		if a, exists := op.Arguments[k]; exists && !a.Hidden {
			valid = append(valid, k)
		}
	}
	return valid
}

// Bind validates and normalizes raw arguments against op's schema, returning bound args and read-only classification.
func (op Operation) Bind(raw map[string]any) (map[string]any, bool, error) {
	args := make(map[string]any, len(raw))
	var action string
	var actionSpec precomputedActionSpec
	var hasActionSpec bool
	if len(op.Actions) > 0 {
		if rawAction, present := raw["action"]; present {
			if err := op.bindSingleArgument(args, raw, "action", rawAction, "", precomputedActionSpec{}, false); err != nil {
				return nil, false, err
			}
		} else if spec, ok := op.Arguments["action"]; ok {
			if spec.Required {
				return nil, false, fmt.Errorf("%s: missing argument %q (valid actions: %s)", op.Name, "action", strings.Join(slices.Sorted(maps.Keys(op.Actions)), ", "))
			}
			if spec.Default != nil {
				args["action"] = spec.Default
			}
		}
		var err error
		action, _, err = op.resolveAction(args)
		if err != nil {
			return nil, false, err
		}
		actionSpec, hasActionSpec = op.lookupActionSchema(action)
	}
	for name, value := range raw {
		if len(op.Actions) > 0 && name == "action" {
			continue
		}
		if err := op.bindSingleArgument(args, raw, name, value, action, actionSpec, hasActionSpec); err != nil {
			return nil, false, err
		}
	}
	for name, spec := range op.Arguments {
		if _, present := args[name]; present {
			continue
		}
		if spec.Required {
			if name == "action" && len(op.Actions) > 0 {
				return nil, false, fmt.Errorf("%s: missing argument %q (valid actions: %s)", op.Name, "action", strings.Join(slices.Sorted(maps.Keys(op.Actions)), ", "))
			}
			var valid []string
			if hasActionSpec {
				valid = op.formatActionAllowedArgs(actionSpec)
			}
			if len(valid) == 0 {
				valid = op.validArguments()
			}
			if len(valid) > 0 {
				return nil, false, fmt.Errorf("%s: missing argument %q (valid: %s)", op.Name, name, strings.Join(valid, ", "))
			}
			return nil, false, fmt.Errorf("%s: missing argument %q", op.Name, name)
		}
		if spec.Default != nil {
			if op.Name == "file_read" && name == "max_lines" {
				if _, hasEndLine := args["end_line"]; hasEndLine {
					continue
				}
			}
			if op.Name == "code_run" && name == "background" {
				continue
			}
			args[name] = spec.Default
		}
	}
	if err := op.validateDesktopAndSteps(args); err != nil {
		return nil, false, err
	}
	action, readOnly, err := op.resolveAction(args)
	if err != nil {
		return nil, false, err
	}
	if err := op.validateEnumsAndDomain(args, action); err != nil {
		return nil, false, err
	}
	return args, readOnly, nil
}

func (op Operation) bindSingleArgument(args, raw map[string]any, name string, value any, action string, actionSpec precomputedActionSpec, hasActionSpec bool) error {
	key, spec, legacy := op.argument(name)
	if key == "" {
		if hasActionSpec {
			return fmt.Errorf("%s: unknown argument %q for action %q (valid: %s)", op.Name, name, action, strings.Join(op.formatActionAllowedArgs(actionSpec), ", "))
		}
		valid := op.validArguments()
		if len(valid) == 0 {
			return fmt.Errorf("%s: unknown argument %q (takes no arguments)", op.Name, name)
		}
		return fmt.Errorf("%s: unknown argument %q (valid: %s)", op.Name, name, strings.Join(valid, ", "))
	}
	if hasActionSpec && !op.isActionArgAllowed(actionSpec, key) {
		return fmt.Errorf("%s: unknown argument %q for action %q (valid: %s)", op.Name, name, action, strings.Join(op.formatActionAllowedArgs(actionSpec), ", "))
	}
	if _, present := raw[key]; legacy && present {
		return fmt.Errorf("%s: supply only one of %s and %s", op.Name, key, name)
	}
	if value == nil && !spec.Required && spec.Default == nil && (!spec.packed || legacy) && !spec.csv {
		if key == "target" && op.backend == "desktop" && cua.NestedTarget(op.Name) {
			return fmt.Errorf("%s: target must be object", op.Name)
		}
		return nil
	}
	if legacy && spec.csv {
		input, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s: %s must be string", op.Name, name)
		}
		if input == "" && !spec.Required {
			return nil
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
			return fmt.Errorf("%s: %s must be string", op.Name, name)
		}
		if key == "state" {
			args[name] = input
			return nil
		}
		var err error
		value, err = decodeArgumentJSON(input)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", op.Name, name, err)
		}
	}
	if op.Name == "pi_extensions" && name == "args" && spec.Type == "object" {
		if rawStr, ok := value.(string); ok {
			trimmed := strings.TrimSpace(rawStr)
			if decoded, err := decodeArgumentJSON(trimmed); err == nil {
				if m, ok := decoded.(map[string]any); ok {
					value = m
				} else {
					value = map[string]any{"args": rawStr}
				}
			} else {
				value = map[string]any{"args": rawStr}
			}
		}
	}
	checked, valid := cua.CheckedArgument(spec.Type, value)
	if !valid {
		return fmt.Errorf("%s: %s must be %s", op.Name, name, spec.Type)
	}
	if spec.desktop != nil {
		if err := spec.desktop.Check(name, checked); err != nil {
			return fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	if !legacy && spec.packed {
		if err := checkNativeArgument(checked); err != nil {
			return fmt.Errorf("%s: %s: %w", op.Name, name, err)
		}
	}
	if items, ok := checked.([]any); ok {
		if len(items) < spec.minItems || (spec.maxItems > 0 && len(items) > spec.maxItems) {
			return fmt.Errorf("%s: %s must contain %d to %d items", op.Name, name, spec.minItems, spec.maxItems)
		}
		if spec.items != "" {
			for i, item := range items {
				if _, ok := cua.CheckedArgument(spec.items, item); !ok {
					return fmt.Errorf("%s: %s item %d must be %s", op.Name, name, i+1, spec.items)
				}
			}
		}
	}
	if spec.blankDefault && checked == "" {
		checked = spec.Default
	}
	args[key] = checked
	return nil
}

func (op Operation) validateDesktopAndSteps(args map[string]any) error {
	if op.runStepsSchema != nil {
		if err := cua.CheckRunSteps(op.runStepsSchema, args); err != nil {
			return fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	if op.backend == "desktop" && op.Arguments["session_id"].alias == "session" {
		if session, ok := args["session_id"]; ok {
			args["session"] = session
			delete(args, "session_id")
		}
	}
	if op.backend == "desktop" && cua.NestedTarget(op.Name) {
		clickShapes := make(map[string]cua.ArgumentShape)
		for k, v := range op.Arguments {
			if v.desktop != nil {
				clickShapes[k] = v.desktop
			}
		}
		if err := cua.ValidateTarget(op.Name, args, clickShapes); err != nil {
			return fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	return nil
}

func closestActionSuggestion(action string, valid []string) string {
	if action == "" || len(valid) == 0 {
		return ""
	}
	maxDist := min(3, max(1, len([]rune(action))/2))
	best := ""
	bestDist := maxDist + 1
	for _, candidate := range valid {
		d := editDistance(action, candidate)
		if d < bestDist {
			bestDist = d
			best = candidate
		}
	}
	if bestDist <= maxDist {
		return best
	}
	return ""
}

func (op Operation) resolveAction(args map[string]any) (string, bool, error) {
	if op.Actions == nil {
		return "", op.ReadOnly, nil
	}
	rawAction, ok := args["action"].(string)
	if !ok {
		return "", false, fmt.Errorf("%s: action must be string", op.Name)
	}
	action := strings.ToLower(strings.TrimSpace(rawAction))
	if op.Name == "team_board" && action == "poll" {
		action = "read"
	}
	readOnly, known := op.Actions[action]
	if !known {
		valid := slices.Sorted(maps.Keys(op.Actions))
		if suggestion := closestActionSuggestion(action, valid); suggestion != "" {
			return "", false, fmt.Errorf("%s: unknown action %q; did you mean %q? (valid: %s)", op.Name, action, suggestion, strings.Join(valid, ", "))
		}
		return "", false, fmt.Errorf("%s: unknown action %q (valid: %s)", op.Name, action, strings.Join(valid, ", "))
	}
	if op.Name == "git_ops" {
		switch action {
		case "branch":
			sub := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["branch_action"])))
			if args["branch_action"] == nil || sub == "" || sub == "list" {
				readOnly = true
			}
		case "tag":
			sub := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["tag_action"])))
			if args["tag_action"] == nil || sub == "" || sub == "list" {
				readOnly = true
			}
		case "stash":
			sub := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["stash_action"])))
			if args["stash_action"] == nil || sub == "" || sub == "list" {
				readOnly = true
			}
		}
	}
	if op.Name == "lsp_query" {
		if rawCmd, exists := args["server_cmd"]; exists && rawCmd != nil {
			if strings.TrimSpace(fmt.Sprint(rawCmd)) != "" {
				readOnly = false
			}
		}
	}
	args["action"] = action
	return action, readOnly, nil
}

func (op Operation) validateEnumsAndDomain(args map[string]any, action string) error {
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
			return fmt.Errorf("%s: %s must be one of %s", op.Name, name, strings.Join(spec.Enum, ", "))
		}
	}
	if op.Name == "task_manage" {
		if action == "complete_handoff" && args["result"] == "reported_complete" {
			if ref, _ := args["expected_ref"].(string); ref == "" {
				return fmt.Errorf("%s: expected_ref required for reported_complete", op.Name)
			}
		}
		if err := workflow.ValidateTaskState(action, args); err != nil {
			return fmt.Errorf("%s: %w", op.Name, err)
		}
	}
	if op.Name == "project_manage" && action == "delete" {
		if id, _ := args["project_id"].(string); strings.TrimSpace(id) == "" {
			return fmt.Errorf("%s: project_id required for delete", op.Name)
		}
	}
	return nil
}

func (op Operation) argument(name string) (string, Argument, bool) {
	if spec, ok := op.Arguments[name]; ok {
		return name, spec, false
	}
	if op.aliasIndex != nil {
		if canonical, ok := op.aliasIndex[name]; ok {
			return canonical, op.Arguments[canonical], true
		}
		return "", Argument{}, false
	}
	for canonical, spec := range op.Arguments {
		if spec.alias != "" && spec.alias == name {
			return canonical, spec, true
		}
	}
	return "", Argument{}, false
}
