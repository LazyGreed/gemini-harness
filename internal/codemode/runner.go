package codemode

import (
	"bytes"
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
)

const (
	defaultTimeoutSec = 60
	maxTimeoutSec     = 300
	defaultMaxCalls   = 64
	maxAllowedCalls   = 256
	defaultMaxOutput  = 16000
	maxAllowedOutput  = 64000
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
	r.mu.RLock()
	hostMode := r.hostMode
	r.mu.RUnlock()
	if hostMode != nil && !hostMode() {
		return nil, errors.New(`codemode executes host node/python3 directly and requires execution_mode = "host"`)
	}
	code := argutil.Str(args, "code", "")
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("code is required for codemode")
	}
	lang := strings.ToLower(strings.TrimSpace(argutil.Str(args, "language", "js")))
	timeoutSec := argutil.Int(args, "timeout_sec", defaultTimeoutSec, 1, maxTimeoutSec)
	maxCalls := argutil.Int(args, "max_tool_calls", defaultMaxCalls, 1, maxAllowedCalls)
	maxOut := argutil.Int(args, "max_output_chars", defaultMaxOutput, 512, maxAllowedOutput)

	var jsRuntime string
	if lang == "js" || lang == "javascript" || lang == "node" || lang == "bun" {
		var err error
		jsRuntime, err = resolveJSRuntime(exec.LookPath)
		if err != nil {
			return nil, err
		}
		lang = "js"
	} else if lang == "py" || lang == "python" || lang == "python3" {
		if _, err := exec.LookPath("python3"); err != nil {
			return nil, errors.New("python3 is required for Python codemode")
		}
		lang = "python"
	} else {
		return nil, fmt.Errorf("unsupported codemode language %q (use js or python)", lang)
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	// Spin up an ephemeral loopback RPC bridge with a per-invocation secret token.
	var tokBytes [24]byte
	_, _ = rand.Read(tokBytes[:])
	token := hex.EncodeToString(tokBytes[:])

	var callsUsed atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start codemode rpc bridge: %w", err)
	}
	defer ln.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(req.Header.Get("X-Codemode-Token")), []byte(token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var body struct {
			Action string         `json:"action"`
			Name   string         `json:"name"`
			Query  string         `json:"query"`
			Args   map[string]any `json:"args"`
		}
		if err := json.NewDecoder(io.LimitReader(req.Body, 4<<20)).Decode(&body); err != nil {
			writeRPC(w, false, nil, err.Error())
			return
		}
		switch body.Action {
		case "list":
			writeRPC(w, true, r.list(), "")
		case "search":
			q := strings.ToLower(strings.TrimSpace(body.Query))
			var matches []ToolSpec
			for _, t := range r.list() {
				if q == "" || strings.Contains(strings.ToLower(t.Name), q) || strings.Contains(strings.ToLower(t.Description), q) {
					matches = append(matches, t)
				}
			}
			writeRPC(w, true, matches, "")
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
			if int(callsUsed.Add(1)) > maxCalls {
				writeRPC(w, false, nil, fmt.Sprintf("codemode max_tool_calls (%d) exceeded", maxCalls))
				return
			}
			res, err := r.invoke(runCtx, body.Name, body.Args)
			if err != nil {
				writeRPC(w, false, nil, err.Error())
				return
			}
			writeRPC(w, true, res, "")
		default:
			writeRPC(w, false, nil, "unknown rpc action")
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	rpcURL := "http://" + ln.Addr().String() + "/rpc"
	started := time.Now()

	var cmd *exec.Cmd
	if lang == "js" {
		cmd = exec.CommandContext(runCtx, jsRuntime, "-e", jsHarness)
	} else {
		cmd = exec.CommandContext(runCtx, "python3", "-c", pyHarness)
	}
	cmd.Dir = r.root
	cmd.Stdin = strings.NewReader(code)
	cmd.Env = append(os.Environ(),
		"CODEMODE_RPC_URL="+rpcURL,
		"CODEMODE_RPC_TOKEN="+token,
	)
	// Put the interpreter and any user-spawned children in a dedicated process
	// group so a cancelled turn or dropped HTTP connection cannot orphan them.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	outStr := stdout.String()
	errStr := stderr.String()
	truncated := false
	if len(outStr) > maxOut {
		outStr = outStr[:maxOut] + "\n...[truncated]"
		truncated = true
	}
	if len(errStr) > maxOut {
		errStr = errStr[:maxOut] + "\n...[truncated]"
		truncated = true
	}

	return map[string]any{
		"ok":           exitCode == 0 && runErr == nil,
		"language":     lang,
		"exit_code":    exitCode,
		"tool_calls":   int(callsUsed.Load()),
		"duration_sec": time.Since(started).Seconds(),
		"output":       outStr,
		"stderr":       errStr,
		"truncated":    truncated,
	}, nil
}

// resolveJSRuntime prefers bun over node when installed on PATH, falling back
// to node when bun is absent.
func resolveJSRuntime(lookPath func(string) (string, error)) (string, error) {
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

const jsHarness = `
const fs = require("fs");
const RPC_URL = process.env.CODEMODE_RPC_URL;
const RPC_TOKEN = process.env.CODEMODE_RPC_TOKEN;
const USER_CODE = fs.readFileSync(0, "utf8");

async function rpc(payload) {
  const res = await fetch(RPC_URL, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Codemode-Token": RPC_TOKEN },
    body: JSON.stringify(payload),
  });
  const data = await res.json();
  if (!data.ok) throw new Error(data.error || "codemode rpc failed");
  return data.result;
}

const outputs = [];
function text(val) {
  if (typeof val === "string") outputs.push(val);
  else outputs.push(JSON.stringify(val, null, 2));
}

const tools = new Proxy({}, {
  get(_, prop) {
    if (typeof prop !== "string") return undefined;
    return async (args = {}) => rpc({ action: "call", name: prop, args });
  }
});

async function searchTools(query = "") { return rpc({ action: "search", query }); }
async function describeTool(name) { return rpc({ action: "describe", name }); }
async function agent(spec) {
  return tools.swarm_manage({ action: "spawn", wait: true, ...(spec || {}) });
}
async function parallel(specs, group_id = "") {
  return tools.swarm_manage({ action: "swarm", wait: true, group_id, agents: specs || [] });
}
async function pipeline(steps) {
  const results = [];
  let prev = "";
  for (const step of (steps || [])) {
    const prompt = typeof step.prompt === "function" ? step.prompt(prev, results) : (prev ? step.prompt + "\n\nPrevious step output:\n" + prev : step.prompt);
    const res = await agent({ ...step, prompt });
    results.push(res);
    prev = res && res.output ? res.output : "";
  }
  return results;
}

(async () => {
  const ALL_TOOLS = await rpc({ action: "list" });
  const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor;
  const fn = new AsyncFunction("tools", "text", "searchTools", "describeTool", "ALL_TOOLS", "agent", "parallel", "pipeline", USER_CODE);
  const ret = await fn(tools, text, searchTools, describeTool, ALL_TOOLS, agent, parallel, pipeline);
  if (ret !== undefined) text(ret);
  if (outputs.length > 0) process.stdout.write(outputs.join("\n"));
})().catch(err => {
  process.stderr.write(String(err && err.stack || err) + "\n");
  process.exit(1);
});
`

const pyHarness = `
import json, os, sys, urllib.request

RPC_URL = os.environ["CODEMODE_RPC_URL"]
RPC_TOKEN = os.environ["CODEMODE_RPC_TOKEN"]
USER_CODE = sys.stdin.read()

def _rpc(payload):
    req = urllib.request.Request(
        RPC_URL,
        data=json.dumps(payload).encode("utf-8"),
        headers={"Content-Type": "application/json", "X-Codemode-Token": RPC_TOKEN},
        method="POST",
    )
    with urllib.request.urlopen(req) as resp:
        data = json.loads(resp.read().decode("utf-8"))
    if not data.get("ok"):
        raise RuntimeError(data.get("error") or "codemode rpc failed")
    return data.get("result")

_outputs = []
def text(val):
    if isinstance(val, str):
        _outputs.append(val)
    else:
        _outputs.append(json.dumps(val, indent=2, default=str))

class _Tools:
    def __getattr__(self, name):
        def _call(args=None, **kwargs):
            merged = dict(args) if isinstance(args, dict) else {}
            merged.update(kwargs)
            return _rpc({"action": "call", "name": name, "args": merged})
        return _call

tools = _Tools()
def search_tools(query=""): return _rpc({"action": "search", "query": query})
def describe_tool(name): return _rpc({"action": "describe", "name": name})
def agent(spec=None, **kwargs):
    merged = dict(spec) if isinstance(spec, dict) else {}
    merged.update(kwargs)
    payload = {"action": "spawn", "wait": True}
    payload.update(merged)
    return tools.swarm_manage(payload)

def parallel(specs, group_id=""):
    return tools.swarm_manage({"action": "swarm", "wait": True, "group_id": group_id, "agents": list(specs or [])})

def pipeline(steps):
    results = []
    prev = ""
    for step in (steps or []):
        step_copy = dict(step)
        p = step_copy.get("prompt", "")
        if callable(p):
            prompt = p(prev, results)
        else:
            prompt = f"{p}\n\nPrevious step output:\n{prev}" if prev else p
        step_copy["prompt"] = prompt
        res = agent(step_copy)
        results.append(res)
        prev = res.get("output", "") if isinstance(res, dict) and res.get("output") else ""
    return results

ALL_TOOLS = _rpc({"action": "list"})

ns = {
    "tools": tools,
    "text": text,
    "search_tools": search_tools,
    "describe_tool": describe_tool,
    "ALL_TOOLS": ALL_TOOLS,
    "agent": agent,
    "parallel": parallel,
    "pipeline": pipeline,
}
exec(compile(USER_CODE, "<codemode>", "exec"), ns)
if _outputs:
    sys.stdout.write("\n".join(_outputs))
`
