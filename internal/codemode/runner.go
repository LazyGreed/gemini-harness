package codemode

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultTimeoutSec    = 60
	maxTimeoutSec        = 300
	defaultMaxCalls      = 64
	maxAllowedCalls      = 256
	defaultMaxOutput     = 16000
	maxAllowedOutput     = 64000
	defaultSpillCapBytes = 4 << 20
	spillFilePrefix      = "gemini-harness-spill-"

	rpcTokenHeader     = "X-Codemode-Token"
	rpcURLEnv          = "CODEMODE_RPC_URL"
	rpcTokenEnv        = "CODEMODE_RPC_TOKEN"
	swarmToolName      = "swarm_manage"
	swarmActionSpawn   = "spawn"
	pipelinePrevHeader = `\n\nPrevious step output:\n`
)

// ToolSpec describes a callable harness operation exposed inside Codemode scripts.
type ToolSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	ReadOnly    bool   `json:"read_only"`
}

// InvokeFunc dispatches a single harness operation through the main dispatcher
// (preserving audit logging, emergency stop latch, and workspace confinement).
type InvokeFunc func(ctx context.Context, name string, args map[string]any) (any, error)

// Runner executes Pi-style Codemode scripts (JavaScript via Bun/Node or Python via python3)
// with a loopback RPC bridge exposing all harness tools on `tools.<name>(args)`.
type Runner struct {
	root     string
	invoke   InvokeFunc
	list     func() []ToolSpec
	desc     func(name string) (any, error)
	mu       sync.RWMutex
	hostMode func() bool
}

type callOptions struct {
	code       string
	lang       string
	runtime    string
	evalFlag   string
	harness    string
	timeoutSec int
	maxCalls   int
	maxOut     int
	vars       map[string]any
	selectCols []string
	projectID  string
}

type rpcRequest struct {
	Action         string         `json:"action"`
	Name           string         `json:"name"`
	Query          string         `json:"query"`
	Args           map[string]any `json:"args"`
	Paths          []string       `json:"paths"`
	MaxConcurrency int            `json:"max_concurrency"`
	Key            string         `json:"key"`
	Value          any            `json:"value"`
	Fields         []string       `json:"fields"`
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (r *Runner) SetHostMode(fn func() bool) {
	r.mu.Lock()
	r.hostMode = fn
	r.mu.Unlock()
}

// New creates a Codemode runner bound to workspaceRoot and the harness dispatcher.
func New(workspaceRoot string, invoke InvokeFunc, list func() []ToolSpec, desc func(string) (any, error)) *Runner {
	return &Runner{root: workspaceRoot, invoke: invoke, list: list, desc: desc}
}

// Call executes the `codemode` tool.
func (r *Runner) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "codemode" {
		return nil, fmt.Errorf("unknown codemode tool %q", name)
	}
	if rawPlan, hasPlan := args["plan"]; hasPlan && rawPlan != nil {
		return r.callPlan(ctx, rawPlan, args)
	}
	if strings.TrimSpace(argutil.Str(args, "code", "")) == "" {
		return nil, errors.New("code or plan is required for codemode")
	}
	if err := r.requireHostMode(); err != nil {
		return nil, err
	}
	opts, err := parseCallOptions(args, r.hasTool(swarmToolName))
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(opts.timeoutSec)*time.Second)
	defer cancel()

	token, err := newRPCToken()
	if err != nil {
		return nil, err
	}
	var callsUsed atomic.Int32
	vars := NewVarStore(opts.vars)
	rpcURL, shutdownBridge, err := r.startRPCBridge(runCtx, token, opts.maxCalls, &callsUsed, vars, opts.projectID)
	if err != nil {
		return nil, err
	}
	defer shutdownBridge()

	started := time.Now()
	cmd := r.buildCommand(runCtx, opts, rpcURL, token)
	spillCap := max(opts.maxOut, defaultSpillCapBytes)
	stdout := safefs.NewLimitedBuffer(spillCap)
	stderr := safefs.NewLimitedBuffer(spillCap)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	exitCode := exitCodeFromErr(runErr)
	timedOut := runErr != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded)
	canceled := runErr != nil && !timedOut && errors.Is(runCtx.Err(), context.Canceled)
	outRaw := stdout.StringUTF8()
	errRaw := stderr.StringUTF8()
	outStr, outTrunc := formatOutput(outRaw, stdout.Truncated(), opts.maxOut)
	errStr, errTrunc := formatOutput(errRaw, stderr.Truncated(), opts.maxOut)
	if len(opts.selectCols) > 0 && exitCode == 0 && runErr == nil && !outTrunc {
		outStr = projectJSONText(outStr, opts.selectCols)
	}

	res := map[string]any{
		"ok":           exitCode == 0 && runErr == nil,
		"timed_out":    timedOut,
		"canceled":     canceled,
		"language":     opts.lang,
		"exit_code":    exitCode,
		"tool_calls":   int(callsUsed.Load()),
		"duration_sec": time.Since(started).Seconds(),
		"output":       outStr,
		"stderr":       errStr,
		"truncated":    outTrunc || errTrunc,
	}
	if timedOut {
		res["error"] = fmt.Sprintf("codemode timed out after %ds", opts.timeoutSec)
	} else if canceled {
		res["error"] = "codemode canceled"
	} else if runErr != nil && strings.TrimSpace(errStr) == "" {
		res["error"] = runErr.Error()
	}
	if outTrunc || errTrunc {
		if spillPath, spillErr := writeSpillFile(outRaw, errRaw, stdout.Truncated(), stderr.Truncated()); spillErr == nil {
			res["spill_path"] = spillPath
		}
	}
	return res, nil
}

func (r *Runner) callPlan(ctx context.Context, rawPlan any, args map[string]any) (any, error) {
	plan, err := parsePlanArg(rawPlan)
	if err != nil {
		return nil, err
	}
	if plan.TimeoutSec == 0 {
		plan.TimeoutSec = argutil.Int(args, "timeout_sec", defaultTimeoutSec, 1, maxTimeoutSec)
	}
	if plan.MaxToolCalls == 0 {
		plan.MaxToolCalls = argutil.Int(args, "max_tool_calls", defaultMaxCalls, 1, maxAllowedCalls)
	}
	if len(plan.Select) == 0 {
		sel, err := argutil.ParseStrSlice(args, "select")
		if err != nil {
			return nil, fmt.Errorf("parse select fields: %w", err)
		}
		plan.Select = sel
	}
	if rawVars, ok := args["vars"].(map[string]any); ok && len(rawVars) > 0 {
		if plan.Vars == nil {
			plan.Vars = make(map[string]any, len(rawVars))
		}
		for k, v := range rawVars {
			if _, exists := plan.Vars[k]; !exists {
				plan.Vars[k] = v
			}
		}
	}
	if strings.TrimSpace(plan.ProjectID) == "" {
		plan.ProjectID = strings.TrimSpace(argutil.Str(args, "project_id", ""))
	}
	return r.RunPlan(ctx, plan)
}

func (r *Runner) requireHostMode() error {
	r.mu.RLock()
	hostMode := r.hostMode
	r.mu.RUnlock()
	if hostMode == nil || !hostMode() {
		return errors.New(`codemode executes host node/python3 directly and requires execution_mode = "host"`)
	}
	return nil
}

func (r *Runner) hasTool(name string) bool {
	if r.list == nil {
		return false
	}
	for _, spec := range r.list() {
		if spec.Name == name {
			return true
		}
	}
	return false
}

func parseCallOptions(args map[string]any, hasSwarm bool) (callOptions, error) {
	code := argutil.Str(args, "code", "")
	if strings.TrimSpace(code) == "" {
		return callOptions{}, errors.New("code or plan is required for codemode")
	}
	selectCols, err := argutil.ParseStrSlice(args, "select")
	if err != nil {
		return callOptions{}, fmt.Errorf("parse select fields: %w", err)
	}
	var initialVars map[string]any
	if rawVars, ok := args["vars"]; ok && rawVars != nil {
		m, isMap := rawVars.(map[string]any)
		if !isMap {
			return callOptions{}, errors.New("vars must be an object")
		}
		initialVars = m
	}
	rawLang := strings.ToLower(strings.TrimSpace(argutil.Str(args, "language", "js")))
	opts := callOptions{
		code:       code,
		timeoutSec: argutil.Int(args, "timeout_sec", defaultTimeoutSec, 1, maxTimeoutSec),
		maxCalls:   argutil.Int(args, "max_tool_calls", defaultMaxCalls, 1, maxAllowedCalls),
		maxOut:     argutil.Int(args, "max_output_chars", defaultMaxOutput, 1, maxAllowedOutput),
		vars:       initialVars,
		selectCols: selectCols,
		projectID:  strings.TrimSpace(argutil.Str(args, "project_id", "")),
	}
	switch rawLang {
	case "js", "javascript", "node", "bun":
		rt, err := ResolveJSRuntime(exec.LookPath)
		if err != nil {
			return callOptions{}, err
		}
		opts.lang = "js"
		opts.runtime = rt
		opts.evalFlag = "-e"
		opts.harness = renderHarness(jsHarnessTemplate, hasSwarm, len(initialVars) > 0)
	case "py", "python", "python3":
		if _, err := exec.LookPath("python3"); err != nil {
			return callOptions{}, errors.New("python3 is required for Python codemode")
		}
		opts.lang = "python"
		opts.runtime = "python3"
		opts.evalFlag = "-c"
		opts.harness = renderHarness(pyHarnessTemplate, hasSwarm, len(initialVars) > 0)
	default:
		return callOptions{}, fmt.Errorf("unsupported codemode language %q (use js or python)", rawLang)
	}
	return opts, nil
}

func newRPCToken() (string, error) {
	var tokBytes [24]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return "", fmt.Errorf("generate codemode rpc token: %w", err)
	}
	return hex.EncodeToString(tokBytes[:]), nil
}

func (r *Runner) startRPCBridge(runCtx context.Context, token string, maxCalls int, callsUsed *atomic.Int32, vars *VarStore, defaultProjectID string) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("start codemode rpc bridge: %w", err)
	}
	var port uint16
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 && tcpAddr.Port <= 65535 {
		port = uint16(tcpAddr.Port)
		netguard.RegisterBlockedLoopbackPort(port)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, req *http.Request) {
		r.handleRPC(runCtx, w, req, token, maxCalls, callsUsed, vars, defaultProjectID)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	var closeOnce sync.Once
	shutdown := func() {
		closeOnce.Do(func() {
			_ = srv.Close()
			_ = ln.Close()
			if port != 0 {
				netguard.UnregisterBlockedLoopbackPort(port)
			}
		})
	}
	return "http://" + ln.Addr().String() + "/rpc", shutdown, nil
}

func (r *Runner) handleRPC(runCtx context.Context, w http.ResponseWriter, req *http.Request, token string, maxCalls int, callsUsed *atomic.Int32, vars *VarStore, defaultProjectID string) {
	if req.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(req.Header.Get(rpcTokenHeader)), []byte(token)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var body rpcRequest
	dec := json.NewDecoder(io.LimitReader(req.Body, 4<<20))
	if err := dec.Decode(&body); err != nil {
		writeRPC(w, false, nil, err.Error())
		return
	}
	switch body.Action {
	case "list":
		writeRPC(w, true, r.list(), "")
	case "search":
		writeRPC(w, true, r.searchTools(body.Query), "")
	case "describe":
		res, err := r.desc(body.Name)
		if err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		writeRPC(w, true, res, "")
	case "call":
		if body.Name == "codemode" {
			writeRPC(w, false, nil, "nested codemode calls are forbidden")
			return
		}
		if !reserveCallBudget(callsUsed, 1, maxCalls) {
			writeRPC(w, false, nil, fmt.Sprintf("codemode max_tool_calls (%d) exceeded", maxCalls))
			return
		}
		callArgs := body.Args
		if defaultProjectID != "" {
			if callArgs == nil {
				callArgs = map[string]any{}
			}
			if rawPID, hasPID := callArgs["project_id"]; hasPID {
				if sPID, ok := rawPID.(string); !ok || strings.TrimSpace(sPID) != defaultProjectID {
					writeRPC(w, false, nil, "codemode script cannot override project_id")
					return
				}
			}
			callArgs["project_id"] = defaultProjectID
		}
		res, err := r.invoke(runCtx, body.Name, callArgs)
		if err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		writeRPC(w, true, res, "")
	case "parallel_read":
		items, err := r.executeParallelReads(runCtx, body.Paths, body.Name, body.MaxConcurrency, maxCalls, callsUsed, defaultProjectID, body.Args)
		if err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		writeRPC(w, true, items, "")
	case "var_set":
		if err := vars.Set(body.Key, body.Value); err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		writeRPC(w, true, body.Value, "")
	case "var_get":
		val, ok := vars.LookupPath(body.Key)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"result": val,
			"found":  ok,
			"error":  "",
		})
	case "var_all":
		writeRPC(w, true, vars.Snapshot(), "")
	case "select":
		writeRPC(w, true, SelectFields(body.Value, body.Fields), "")
	default:
		writeRPC(w, false, nil, "unknown rpc action")
	}
}

func projectJSONText(raw string, fields []string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(fields) == 0 {
		return raw
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return raw
	}
	projected := SelectFields(parsed, fields)
	encoded, err := json.MarshalIndent(projected, "", "  ")
	if err != nil {
		return raw
	}
	return string(encoded)
}

func (r *Runner) searchTools(query string) []ToolSpec {
	q := strings.ToLower(strings.TrimSpace(query))
	var matches []ToolSpec
	for _, t := range r.list() {
		if q == "" || strings.Contains(strings.ToLower(t.Name), q) || strings.Contains(strings.ToLower(t.Description), q) {
			matches = append(matches, t)
		}
	}
	return matches
}

func filterBaseEnv(base []string) []string {
	out := make([]string, 0, len(base))
	hasPath := false
	for _, entry := range base {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || key == "" {
			continue
		}
		if isSensitiveCodemodeEnvKey(key) {
			continue
		}
		if key == "PATH" {
			hasPath = true
		}
		out = append(out, entry)
	}
	if !hasPath {
		out = append(out, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	return out
}

func isSensitiveCodemodeEnvKey(key string) bool {
	k := strings.ToUpper(strings.TrimSpace(key))
	switch k {
	case "", "LD_PRELOAD", "LD_AUDIT", "DYLD_INSERT_LIBRARIES", "BASH_ENV", "ENV", "PROMPT_COMMAND",
		"SSH_AUTH_SOCK", "SSH_AGENT_PID", "GPG_AGENT_INFO":
		return true
	}
	for _, prefix := range []string{
		"GEMINI_", "MCP_", "HARNESS_", "CUA_",
		"AWS_", "AZURE_", "GCP_", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_",
		"OPENAI_", "ANTHROPIC_", "HUGGING_FACE_", "HF_TOKEN",
		"GITHUB_", "GH_TOKEN", "GITLAB_", "BITBUCKET_",
		"NPM_TOKEN", "PYPI_", "CARGO_REGISTRY_TOKEN", "DOCKER_", "KUBECONFIG",
		"STRIPE_", "TWILIO_", "SLACK_", "DISCORD_", "TELEGRAM_",
	} {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	for _, sub := range []string{
		"SECRET", "TOKEN", "PASSWORD", "PASSWD",
		"API_KEY", "APIKEY", "PRIVATE_KEY", "CREDENTIAL",
		"AUTH", "COOKIE", "SESSION", "SIGNING", "ENCRYPTION",
		"BEARER", "OAUTH", "ACCESS_KEY", "DATABASE_URL", "DSN",
	} {
		if strings.Contains(k, sub) {
			return true
		}
	}
	return false
}

func (r *Runner) buildCommand(runCtx context.Context, opts callOptions, rpcURL, token string) *exec.Cmd {
	cmd := exec.CommandContext(runCtx, opts.runtime, opts.evalFlag, opts.harness)
	cmd.Dir = r.root
	cmd.Stdin = strings.NewReader(opts.code)
	cmd.Env = append(filterBaseEnv(os.Environ()),
		rpcURLEnv+"="+rpcURL,
		rpcTokenEnv+"="+token,
	)
	// Put the interpreter and any user-spawned children in a dedicated process
	// group so a cancelled turn or dropped HTTP connection cannot orphan them.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 1
}

const truncSuffix = "\n...[truncated]"

func formatOutput(raw string, capTruncated bool, maxOut int) (string, bool) {
	if !capTruncated && len(raw) <= maxOut {
		return raw, false
	}
	if maxOut <= len(truncSuffix) {
		return safefs.TruncateUTF8(raw, maxOut), true
	}
	return safefs.TruncateUTF8(raw, maxOut-len(truncSuffix)) + truncSuffix, true
}

type spillPayload struct {
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

func writeSpillFile(stdout, stderr string, stdoutTruncated, stderrTruncated bool) (string, error) {
	raw, err := json.Marshal(spillPayload{
		Stdout:          stdout,
		Stderr:          stderr,
		StdoutTruncated: stdoutTruncated,
		StderrTruncated: stderrTruncated,
	})
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", spillFilePrefix+"*.json")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// ResolveJSRuntime prefers bun over node when installed on PATH, falling back
// to node when bun is absent.
func ResolveJSRuntime(lookPath func(string) (string, error)) (string, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if _, err := lookPath("bun"); err == nil {
		return "bun", nil
	}
	if _, err := lookPath("node"); err == nil {
		return "node", nil
	}
	return "", errors.New("bun or node is required for JavaScript codemode (or set language='python')")
}

// killProcessGroup terminates the interpreter and every child it spawned in
// the dedicated process group. ESRCH means the group is already gone.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		if !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	return os.ErrProcessDone
}

func writeRPC(w http.ResponseWriter, ok bool, result any, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     ok,
		"result": result,
		"error":  errMsg,
	})
}

const jsSwarmHelpers = `
async function swarmCall(action, payload) {
  return tools.__SWARM_TOOL__({ action, wait: true, ...(payload || {}) });
}
async function agent(spec) { return swarmCall("__SWARM_SPAWN__", spec); }
async function pipeline(steps) {
  const results = [];
  let prev = "";
  for (const step of (steps || [])) {
    const prompt = typeof step.prompt === "function" ? step.prompt(prev, results) : (prev ? step.prompt + "__PIPELINE_PREV_HEADER__" + prev : step.prompt);
    const res = await agent({ ...step, prompt });
    results.push(res);
    prev = res && res.output ? res.output : "";
  }
  return results;
}
`

const pySwarmHelpers = `
def _swarm_call(action, payload=None):
    merged = {"action": action, "wait": True}
    if isinstance(payload, dict):
        merged.update(payload)
    return tools.__SWARM_TOOL__(merged)

def agent(spec=None, **kwargs):
    merged = dict(spec) if isinstance(spec, dict) else {}
    merged.update(kwargs)
    return _swarm_call("__SWARM_SPAWN__", merged)

def pipeline(steps):
    results = []
    prev = ""
    for step in (steps or []):
        step_copy = dict(step)
        p = step_copy.get("prompt", "")
        prompt = p(prev, results) if callable(p) else (f"{p}__PIPELINE_PREV_HEADER__{prev}" if prev else p)
        step_copy["prompt"] = prompt
        res = agent(step_copy)
        results.append(res)
        prev = res.get("output", "") if isinstance(res, dict) and res.get("output") else ""
    return results
`

var harnessReplacer = strings.NewReplacer(
	"__RPC_URL_ENV__", rpcURLEnv,
	"__RPC_TOKEN_ENV__", rpcTokenEnv,
	"__RPC_TOKEN_HEADER__", rpcTokenHeader,
	"__SWARM_TOOL__", swarmToolName,
	"__SWARM_SPAWN__", swarmActionSpawn,
	"__PIPELINE_PREV_HEADER__", pipelinePrevHeader,
)

func renderHarness(tmpl string, hasSwarm, hasInitialVars bool) string {
	jsSwarm, jsParamNames, jsParamArgs := "", "", ""
	pySwarm, pyNS := "", ""
	if hasSwarm {
		jsSwarm = jsSwarmHelpers
		jsParamNames = `, "agent", "pipeline"`
		jsParamArgs = `, agent, pipeline`
		pySwarm = pySwarmHelpers
		pyNS = "    \"agent\": agent,\n    \"pipeline\": pipeline,\n"
	}
	pySeedVars := "False"
	if hasInitialVars {
		pySeedVars = "True"
	}
	expanded := strings.NewReplacer(
		"__JS_SWARM_HELPERS__", jsSwarm,
		"__JS_SWARM_PARAM_NAMES__", jsParamNames,
		"__JS_SWARM_PARAM_ARGS__", jsParamArgs,
		"__PY_SWARM_HELPERS__", pySwarm,
		"__PY_SWARM_NS__", pyNS,
		"__PY_SEED_VARS__", pySeedVars,
	).Replace(tmpl)
	return harnessReplacer.Replace(expanded)
}

const jsHarnessTemplate = `
const fs = require("fs");
const RPC_URL = process.env.__RPC_URL_ENV__;
const RPC_TOKEN = process.env.__RPC_TOKEN_ENV__;
const USER_CODE = fs.readFileSync(0, "utf8");

async function rpc(payload) {
  const res = await fetch(RPC_URL, {
    method: "POST",
    headers: { "Content-Type": "application/json", "__RPC_TOKEN_HEADER__": RPC_TOKEN },
    body: JSON.stringify(payload),
  });
  const data = await res.json();
  if (!data.ok) throw new Error(data.error || "codemode rpc failed");
  return data.result;
}

const outputs = [];
function _assertSerializable(val) {
  if (val === vars) {
    throw new Error("cannot serialize vars helper directly; use await vars.all() or await vars.get(key)");
  }
  if (val !== null && (typeof val === "object" || typeof val === "function") && typeof val.then === "function") {
    throw new Error("cannot serialize an unawaited Promise/thenable; await it before passing to text() or returning");
  }
}
function text(val) {
  if (typeof val === "string") {
    outputs.push(val);
    return;
  }
  _assertSerializable(val);
  outputs.push(JSON.stringify(val, (_, v) => {
    _assertSerializable(v);
    return v;
  }, 2));
}

const tools = new Proxy({}, {
  get(_, prop) {
    if (typeof prop !== "string") return undefined;
    return async (args = {}) => rpc({ action: "call", name: prop, args });
  }
});

let _cachedTools = null;
async function listTools() {
  if (_cachedTools === null) _cachedTools = await rpc({ action: "list" });
  return _cachedTools;
}
async function searchTools(query = "") { return rpc({ action: "search", query }); }
async function describeTool(name) { return rpc({ action: "describe", name }); }
__JS_SWARM_HELPERS__
async function parallel(tasks) {
  const list = Array.isArray(tasks) ? tasks : [];
  return Promise.all(list.map((item) => {
    if (typeof item === "function") return Promise.resolve().then(() => item());
    if (item && typeof item.then === "function") return item;
    if (item && typeof item === "object" && (typeof item.tool === "string" || typeof item.name === "string")) {
      return rpc({ action: "call", name: item.tool || item.name, args: item.args || {} });
    }
    return Promise.resolve(item);
  }));
}

async function parallelRead(paths, opts = {}) {
  const name = (opts && opts.tool) ? opts.tool : "file_read";
  const max_concurrency = (opts && opts.maxConcurrency) ? opts.maxConcurrency : 0;
  const args = {};
  if (opts && opts.args && typeof opts.args === "object") Object.assign(args, opts.args);
  if (opts && opts.start_line !== undefined) args.start_line = opts.start_line;
  if (opts && opts.startLine !== undefined) args.start_line = opts.startLine;
  if (opts && opts.end_line !== undefined) args.end_line = opts.end_line;
  if (opts && opts.endLine !== undefined) args.end_line = opts.endLine;
  if (opts && opts.max_lines !== undefined) args.max_lines = opts.max_lines;
  if (opts && opts.maxLines !== undefined) args.max_lines = opts.maxLines;
  if (opts && opts.project_id !== undefined) args.project_id = opts.project_id;
  if (opts && opts.projectId !== undefined) args.project_id = opts.projectId;
  return rpc({ action: "parallel_read", name, paths: paths || [], max_concurrency, args });
}
const vars = {
  async set(key, value) { return rpc({ action: "var_set", key, value }); },
  async get(key) { return rpc({ action: "var_get", key }); },
  async all() { return rpc({ action: "var_all" }); },
};
async function when(cond, fn, fallback) {
  const ok = typeof cond === "function" ? await cond() : Boolean(cond);
  if (ok) return typeof fn === "function" ? await fn() : fn;
  return typeof fallback === "function" ? await fallback() : fallback;
}
function _normalizeFields(fields) {
  if (!Array.isArray(fields) || fields.length === 0) return [];
  const seen = new Set();
  const out = [];
  for (const f of fields) {
    if (typeof f !== "string") continue;
    const trimmed = f.trim();
    if (!trimmed || seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
  }
  out.sort();
  return out;
}
const _FORBIDDEN_PROJECT_KEYS = new Set(["__proto__", "constructor", "prototype"]);
function _projectObject(src, cleaned) {
  const out = Object.create(null);
  for (const field of cleaned) {
    const parts = field.split(".");
    if (parts.some((p) => !p || _FORBIDDEN_PROJECT_KEYS.has(p))) continue;
    let cur = src;
    let found = true;
    for (const part of parts) {
      if (cur === null || typeof cur !== "object" || Array.isArray(cur) || !Object.prototype.hasOwnProperty.call(cur, part)) {
        found = false;
        break;
      }
      cur = cur[part];
    }
    if (!found) continue;
    let dst = out;
    for (let i = 0; i < parts.length - 1; i++) {
      const key = parts[i];
      if (!Object.prototype.hasOwnProperty.call(dst, key) || !dst[key] || typeof dst[key] !== "object" || Array.isArray(dst[key])) {
        dst[key] = Object.create(null);
      }
      dst = dst[key];
    }
    dst[parts[parts.length - 1]] = cur;
  }
  return out;
}
function _projectValue(value, cleaned) {
  if (Array.isArray(value)) return value.map((item) => _projectValue(item, cleaned));
  if (value !== null && typeof value === "object") return _projectObject(value, cleaned);
  return value;
}
function selectFields(value, fields) {
  const cleaned = _normalizeFields(fields);
  if (cleaned.length === 0) return value;
  return _projectValue(value, cleaned);
}
const select = selectFields;

(async () => {
  const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor;
  const fn = new AsyncFunction(
    "tools", "text", "listTools", "searchTools", "describeTool", "parallel",
    "parallelRead", "vars", "when", "selectFields", "select"__JS_SWARM_PARAM_NAMES__,
    USER_CODE
  );
  const ret = await fn(
    tools, text, listTools, searchTools, describeTool, parallel,
    parallelRead, vars, when, selectFields, select__JS_SWARM_PARAM_ARGS__
  );
  if (ret !== undefined) text(ret);
  if (outputs.length > 0) process.stdout.write(outputs.join("\n"));
})().catch(err => {
  const raw = String(err && err.stack || err);
  const adjusted = raw.replace(/(<anonymous>|%5Beval%5D):(\d+)(:\d+)?/g, (m, src, ln, col) => {
    const n = Number(ln);
    return n > 2 ? src + ":" + (n - 2) + (col || "") : m;
  });
  process.stderr.write(adjusted + "\n");
  process.exit(1);
});
`

const pyHarnessTemplate = `
import concurrent.futures, json, os, sys, urllib.request

RPC_URL = os.environ["__RPC_URL_ENV__"]
RPC_TOKEN = os.environ["__RPC_TOKEN_ENV__"]
USER_CODE = sys.stdin.read()

def _rpc_raw(payload):
    req = urllib.request.Request(
        RPC_URL,
        data=json.dumps(payload).encode("utf-8"),
        headers={"Content-Type": "application/json", "__RPC_TOKEN_HEADER__": RPC_TOKEN},
        method="POST",
    )
    with urllib.request.urlopen(req) as resp:
        data = json.loads(resp.read().decode("utf-8"))
    if not data.get("ok"):
        raise RuntimeError(data.get("error") or "codemode rpc failed")
    return data

def _rpc(payload):
    return _rpc_raw(payload).get("result")

_outputs = []
def text(val):
    _outputs.append(val if isinstance(val, str) else json.dumps(val, indent=2, default=str))

class _Tools:
    def __getattr__(self, name):
        def _call(args=None, **kwargs):
            merged = dict(args) if isinstance(args, dict) else {}
            merged.update(kwargs)
            return _rpc({"action": "call", "name": name, "args": merged})
        return _call

tools = _Tools()
_cached_tools = None
def list_tools():
    global _cached_tools
    if _cached_tools is None:
        _cached_tools = _rpc({"action": "list"})
    return _cached_tools

def search_tools(query=""): return _rpc({"action": "search", "query": query})
def describe_tool(name): return _rpc({"action": "describe", "name": name})
__PY_SWARM_HELPERS__
def parallel(tasks, max_workers=None):
    items = list(tasks or [])
    if not items:
        return []
    def _run(item):
        if callable(item):
            return item()
        if isinstance(item, dict) and (isinstance(item.get("tool"), str) or isinstance(item.get("name"), str)):
            name = item.get("tool") or item.get("name")
            return _rpc({"action": "call", "name": name, "args": item.get("args") or {}})
        return item
    workers = max_workers if isinstance(max_workers, int) and max_workers > 0 else min(len(items), 16)
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        futs = [pool.submit(_run, item) for item in items]
        return [f.result() for f in futs]

def parallel_read(paths, max_concurrency=0, tool="file_read", start_line=None, end_line=None, max_lines=None, project_id=None, args=None):
    merged_args = dict(args) if isinstance(args, dict) else {}
    if start_line is not None: merged_args["start_line"] = start_line
    if end_line is not None: merged_args["end_line"] = end_line
    if max_lines is not None: merged_args["max_lines"] = max_lines
    if project_id is not None: merged_args["project_id"] = project_id
    return _rpc({"action": "parallel_read", "name": tool, "paths": list(paths or []), "max_concurrency": max_concurrency, "args": merged_args})

class _Vars(dict):
    def __init__(self, seed=False):
        super().__init__()
        if seed:
            initial = _rpc({"action": "var_all"})
            if isinstance(initial, dict):
                super().update(initial)

    def set(self, key, value):
        res = _rpc({"action": "var_set", "key": key, "value": value})
        super().__setitem__(str(key).strip(), value)
        return res

    def __setitem__(self, key, value):
        self.set(key, value)

    def update(self, *args, **kwargs):
        for k, v in dict(*args, **kwargs).items():
            self.set(k, v)

    def get(self, key, default=None):
        resp = _rpc_raw({"action": "var_get", "key": key})
        if resp.get("found"):
            return resp.get("result")
        return default

    def all(self):
        snap = _rpc({"action": "var_all"})
        if isinstance(snap, dict):
            super().clear()
            super().update(snap)
        return snap

vars_store = _Vars(__PY_SEED_VARS__)

def when(cond, fn, fallback=None):
    ok = cond() if callable(cond) else bool(cond)
    if ok:
        return fn() if callable(fn) else fn
    return fallback() if callable(fallback) else fallback

def select_fields(value, fields):
    return _rpc({"action": "select", "value": value, "fields": list(fields or [])})

ns = {
    "tools": tools,
    "text": text,
    "list_tools": list_tools,
    "search_tools": search_tools,
    "describe_tool": describe_tool,
    "parallel": parallel,
    "parallel_read": parallel_read,
    "vars": vars_store,
    "when": when,
    "select_fields": select_fields,
    "select": select_fields,
__PY_SWARM_NS__
}
exec(compile(USER_CODE, "<codemode>", "exec"), ns)
if _outputs:
    sys.stdout.write("\n".join(_outputs))
`
