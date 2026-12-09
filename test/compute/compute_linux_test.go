package compute_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/compute"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func engine(t *testing.T, options func(*compute.Config)) *compute.Engine {
	t.Helper()
	cfg := compute.Config{Root: t.TempDir(), MaxOutputChars: 256, DefaultTimeoutSec: 5}
	if options != nil {
		options(&cfg)
	}
	e, err := compute.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func call(t *testing.T, e *compute.Engine, name string, args map[string]any) map[string]any {
	t.Helper()
	result, err := e.Call(context.Background(), name, args)
	if err != nil {
		t.Fatal(err)
	}
	return result.(map[string]any)
}

func failCall(t *testing.T, e *compute.Engine, name string, args map[string]any) {
	t.Helper()
	if result, err := e.Call(context.Background(), name, args); err == nil {
		t.Fatalf("%s accepted invalid request: %v", name, result)
	}
}

func writeFixture(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceRootBelowHome(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	writeFixture(t, filepath.Join(home, ".harness/private/auth.json"), "auth-only state")
	root := filepath.Join(home, "workspace")
	nested := filepath.Join(root, ".wt", "task", "stream")
	writeFixture(t, filepath.Join(root, ".harness/state/db"), "compute state")
	writeFixture(t, filepath.Join(nested, "README"), "scoped checkout")
	alias := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	if err := compute.ValidateRoot(nested, false, alias); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", root)) || !strings.Contains(err.Error(), ".wt directory with task_manage/schedule") {
		t.Fatalf("missing nested workspace refusal with location and scoped checkout hint: %v", err)
	}
	if e, err := compute.New(compute.Config{Root: nested}); err == nil {
		e.Close()
		t.Fatal("compute engine accepted a nested workspace after overriding HOME")
	} else if !strings.Contains(err.Error(), fmt.Sprintf("%q", root)) {
		t.Fatalf("missing containing workspace in refusal: %v", err)
	}
	if err := compute.ValidateRoot(root, false, alias); err == nil || !strings.Contains(err.Error(), "would expose the host home directory") {
		t.Fatalf("environment home was accepted as a workspace: %v", err)
	}
	t.Setenv("HOME", "")
	if err := compute.ValidateRoot(root, false, alias); err != nil {
		t.Fatalf("workspace below home with auth state was rejected: %v", err)
	}
	if err := compute.ValidateRoot(nested, true, alias); err != nil {
		t.Fatalf("scoped checkout was rejected: %v", err)
	}
	for _, path := range []string{home, parent} {
		if err := compute.ValidateRoot(path, false, alias); err == nil || !strings.Contains(err.Error(), "would expose the host home directory") {
			t.Fatalf("workspace exposing account home %q was accepted: %v", path, err)
		}
	}
	writeFixture(t, filepath.Join(parent, ".harness/state/db"), "outer compute state")
	if err := compute.ValidateRoot(root, false, alias); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", parent)) {
		t.Fatalf("compute workspace above home was missed: %v", err)
	}
}

func TestFileTools(t *testing.T) {
	e := engine(t, nil)
	w := call(t, e, "file_write", map[string]any{"path": "src/app.py", "content": "alpha\r\nbeta\n\nbeta\n"})
	if w["created"] != true {
		t.Fatal(w)
	}
	r := call(t, e, "file_read", map[string]any{"path": filepath.Join(e.Root(), "src/app.py"), "max_lines": json.Number("2")})
	if r["content"] != "1: alpha\n2: beta" || r["total_lines"] != 4 || r["next_start_line"] != 3 || r["sha256"] != w["sha256"] {
		t.Fatal(r)
	}
	failCall(t, e, "file_write", map[string]any{"path": "src/app.py", "content": "changed", "expected_sha256": "bad"})
	failCall(t, e, "file_edit", map[string]any{"path": "src/app.py", "old_text": "beta", "new_text": "BETA"})
	ed := call(t, e, "file_edit", map[string]any{"path": "src/app.py", "old_text": "beta", "new_text": "BETA", "replace_all": true, "expected_sha256": w["sha256"]})
	if ed["replacements"] != 2 || !strings.Contains(ed["diff"].(string), "-beta") || !strings.Contains(ed["diff"].(string), "+BETA") {
		t.Fatal(ed)
	}
	writeFixture(t, filepath.Join(e.Root(), "file:with:colons.txt"), "BETA\n")
	writeFixture(t, filepath.Join(e.Root(), ".harness/private/secret.txt"), "BETA\n")
	writeFixture(t, filepath.Join(e.Root(), ".git/config"), "BETA\n")
	writeFixture(t, filepath.Join(e.Root(), "src/skip.bin"), "BETA\x00")
	s := call(t, e, "file_search", map[string]any{"pattern": "B.TA", "regex": true})
	if s["count"] != 3 {
		t.Fatal(s)
	}
	s = call(t, e, "file_search", map[string]any{"pattern": "BETA", "glob": "**/*.py", "max_results": float64(1)})
	if s["count"] != 1 || s["truncated"] != true || s["matches"].([]map[string]any)[0]["path"] != "src/app.py" {
		t.Fatal(s)
	}
	tree := call(t, e, "file_tree", nil)
	if text := tree["tree"].(string); !strings.Contains(text, "app.py") || strings.Contains(text, ".harness") || strings.Contains(text, ".git") {
		t.Fatal(tree)
	}
	bin := call(t, e, "file_read", map[string]any{"path": "src/skip.bin"})
	if bin["is_binary"] != true || bin["size_bytes"] != 5 {
		t.Fatal(bin)
	}
}

func TestFileBoundaries(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		writeFixture(t, filepath.Join(cfg.Root, "nested/.harness/state/auth.db"), "nested state")
	})
	outside := filepath.Join(t.TempDir(), "outside")
	writeFixture(t, outside, "outside")
	writeFixture(t, filepath.Join(e.Root(), ".harness/private/auth.json"), "private")
	nested := filepath.Join(e.Root(), "nested")
	if child, err := compute.New(compute.Config{Root: nested}); err == nil {
		child.Close()
		t.Fatal("nested compute engine could provision control-plane files in the parent workspace")
	}
	for name, target := range map[string]string{"escape": outside, "inroot": ".harness/private/auth.json", "alias": "nested/.harness/state", "local": "nested"} {
		if err := os.Symlink(target, filepath.Join(e.Root(), name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(outside, filepath.Join(e.Root(), "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(e.Root(), "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, "../outside", "escape", "inroot", "alias/auth.db", "local/new", "hardlink", "fifo", ".harness/private/auth.json", "nested/.harness/state/auth.db", ".git/config", "nested/.git/config"} {
		failCall(t, e, "file_read", map[string]any{"path": path})
		failCall(t, e, "file_write", map[string]any{"path": path, "content": "changed"})
	}
	failCall(t, e, "file_read", map[string]any{"path": ".", "root": filepath.Dir(outside)})
	failCall(t, e, "shell_exec", map[string]any{"command": ":", "cwd": "local"})
	failCall(t, e, "shell_exec", map[string]any{"command": ":"})
	if err := os.Remove(filepath.Join(e.Root(), "hardlink")); err != nil {
		t.Fatal(err)
	}
	r := call(t, e, "shell_exec", map[string]any{"command": "test ! -e .harness/state/auth.db", "cwd": "nested"})
	if r["exit_code"] != 0 {
		t.Fatal(r)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" {
		t.Fatalf("external file changed: %q %v", data, err)
	}
}

func TestBubblewrapIsolationAndReadOnly(t *testing.T) {
	e := engine(t, nil)
	outside := filepath.Join(t.TempDir(), "host-marker")
	writeFixture(t, outside, "host")
	for _, rel := range []string{".harness/private/auth-credentials.json", ".harness/state/harness.sqlite3", ".harness/desktop/profile", ".harness/config.toml"} {
		writeFixture(t, filepath.Join(e.Root(), rel), "protected")
	}
	if err := os.Symlink(".harness/private/auth-credentials.json", filepath.Join(e.Root(), "alias")); err != nil {
		t.Fatal(err)
	}
	hostNetwork, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	hostHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_ONLY_SECRET", "host-secret")
	r := call(t, e, "shell_exec", map[string]any{"command": fmt.Sprintf(`set -eu
[ ! -e %q ] && [ ! -e %q ] && [ ! -e /etc/shadow ] && [ ! -e /run/user/%d/bus ]
[ ! -e alias ] && [ -z "$(ls -A .harness)" ]
! mkdir .harness/try 2>/dev/null
! mv .harness renamed 2>/dev/null
[ "${HOST_ONLY_SECRET-}" = '' ] && [ "$HOME" = /tmp/compute-home ]
[ "$(readlink /proc/self/ns/net)" != %q ]
[ ! -e /dev/nvidia0 ] && [ ! -e /dev/dri ]
printf sandbox > normal.txt
printf 'isolated\n'`, outside, hostHome, os.Getuid(), hostNetwork)})
	if r["exit_code"] != 0 || r["stdout"] != "isolated\n" || r["allow_gpu"] != false {
		t.Fatal(r)
	}
	r = call(t, e, "shell_exec", map[string]any{"command": "printf blocked > normal.txt", "read_only": true})
	if r["exit_code"] == 0 || r["ok"] != false {
		t.Fatal(r)
	}
	if data, err := os.ReadFile(filepath.Join(e.Root(), "normal.txt")); err != nil || string(data) != "sandbox" {
		t.Fatalf("workspace file = %q, %v", data, err)
	}
	online, err := compute.New(compute.Config{Root: e.Root(), AllowNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { online.Close() })
	r = call(t, online, "shell_exec", map[string]any{"read_only": true, "command": fmt.Sprintf(`set -eu
[ "$(readlink /proc/self/ns/net)" = %q ]
[ "${HOST_ONLY_SECRET-}" = "" ] && [ ! -e alias ] && [ ! -e %q ]
! touch normal.txt 2>/dev/null
`, hostNetwork, outside)})
	if r["exit_code"] != 0 || r["allow_network"] != true {
		t.Fatal(r)
	}
}

func TestCodeAndScopedEnvironment(t *testing.T) {
	e := engine(t, nil)
	work := filepath.Join(e.Root(), "child")
	if err := os.Mkdir(work, 0755); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(e.Root(), ".harness/private/scoped_env.json"), `{"test":{"SCOPED_TOKEN":"example"},"forbidden":{"MCP_BROKER_TOKEN":"protected"}}`)
	r := call(t, e, "shell_exec", map[string]any{"command": `printf '%s' "$SCOPED_TOKEN"`, "credential_profile": "test"})
	if r["stdout"] != "example" {
		t.Fatal(r)
	}
	failCall(t, e, "shell_exec", map[string]any{"command": ":", "env_profile": "forbidden"})
	failCall(t, e, "code_run", map[string]any{"code": ":", "env_profile": "test"})
	r = call(t, e, "code_run", map[string]any{"language": "shell", "code": `read -r line; printf '%s:%s:%s' "$line" "${PWD##*/}" "${SCOPED_TOKEN-}"; exit 7`, "stdin": "from stdin\n", "cwd": "child"})
	if r["exit_code"] != 7 || r["stdout"] != "from stdin:child:" || r["cwd"] != "child" {
		t.Fatal(r)
	}
	r = call(t, e, "code_run", map[string]any{"language": "python3", "code": `import sys; print(sys.stdin.read().strip().upper())`, "stdin": "real code\n"})
	if r["exit_code"] != 0 || r["stdout"] != "REAL CODE\n" {
		t.Fatal(r)
	}
	failCall(t, e, "code_run", map[string]any{"code": ":", "stdin": strings.Repeat("x", compute.MaxInputSize+1)})
	marker := filepath.Join(e.Root(), "should-not-exist")
	for _, unavailable := range []string{"", "/dev/null"} {
		e.SetBwrapPath(unavailable)
		result, err := e.Call(context.Background(), "code_run", map[string]any{"code": "touch should-not-exist"})
		if err == nil && result.(map[string]any)["ok"] == true {
			t.Fatal("executed without Bubblewrap")
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("code ran outside Bubblewrap: %v", err)
		}
	}
}

func TestBoundedOutputTimeoutAndStop(t *testing.T) {
	e := engine(t, nil)
	r := call(t, e, "shell_exec", map[string]any{"command": `printf '\033[31mred\033[0m\n'; printf 'tick\ntick\ntick\n'; head -c 5000000 /dev/zero | tr '\000' x; head -c 5000000 /dev/zero | tr '\000' y >&2`})
	if r["exit_code"] != 0 || r["truncated"] != true || r["output"] != nil || len(r["stdout"].(string)) > 256 || len(r["stderr"].(string)) > 256 || !strings.HasPrefix(r["stdout"].(string), "red\ntick\n[repeated x2]\n") {
		t.Fatal(r)
	}
	r = call(t, e, "code_run", map[string]any{"code": "sleep 30", "timeout_sec": 1})
	if r["timed_out"] != true || r["exit_code"] != 124 || r["duration_sec"].(float64) > 3 {
		t.Fatal(r)
	}
	result := make(chan any, 1)
	go func() {
		r, err := e.Call(context.Background(), "shell_exec", map[string]any{"command": "touch ready; (sleep 0.35; touch survived) & wait", "timeout_sec": 15})
		if err != nil {
			result <- err
			return
		}
		result <- r
	}()
	waitForFile(t, filepath.Join(e.Root(), "ready"))
	e.Stop()
	select {
	case got := <-result:
		r, ok := got.(map[string]any)
		if !ok || r["canceled"] != true || r["exit_code"] != 130 {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not terminate the sandbox")
	}
	testutil.AssertNever(t, 500*time.Millisecond, "sandbox descendant survived Stop", func() bool {
		_, err := os.Stat(filepath.Join(e.Root(), "survived"))
		return !errors.Is(err, os.ErrNotExist)
	})
}

func waitForFile(t *testing.T, name string) {
	t.Helper()
	testutil.WaitForFile(t, name, 3*time.Second)
}

func sandboxTestStderr(t *testing.T) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sandbox-stderr")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		file.Close()
		if t.Failed() {
			if data, err := os.ReadFile(path); err != nil {
				t.Logf("read sandbox stderr: %v", err)
			} else if len(data) != 0 {
				t.Logf("sandbox stderr: %s", data)
			}
		}
	})
	return file
}

func TestCommandRenameAndGPU(t *testing.T) {
	e := engine(t, func(c *compute.Config) { c.AllowGPU = true })
	writeFixture(t, filepath.Join(e.Root(), "cwd/marker"), "original")
	cmd, err := e.Command(context.Background(), compute.Request{Command: "cat marker", CWD: "cwd"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(e.Root(), "cwd"), filepath.Join(e.Root(), "other")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(e.Root(), "cwd")); err != nil {
		t.Fatal(err)
	}
	var status *exec.ExitError
	defer compute.ReleaseCommandFiles(cmd)
	if data, err := cmd.CombinedOutput(); !errors.As(err, &status) || status.ExitCode() != 125 || len(data) != 0 {
		t.Fatalf("renamed working directory result %q: %v", data, err)
	}
	t.Run("NVIDIA", func(t *testing.T) {
		if _, err := exec.LookPath("nvidia-smi"); err != nil {
			t.Skip("NVIDIA tooling unavailable")
		}
		if _, err := os.Stat("/dev/nvidia0"); err != nil {
			t.Skip("NVIDIA device unavailable")
		}
		r := call(t, e, "shell_exec", map[string]any{"command": "nvidia-smi -L", "allow_gpu": true})
		if r["exit_code"] != 0 || !strings.Contains(r["stdout"].(string), "GPU 0:") {
			t.Fatal(r)
		}
	})
}

func TestCommandAndResourceLimits(t *testing.T) {
	e := engine(t, func(c *compute.Config) {
		c.MemoryMax, c.CPUQuota, c.TasksMax = "256M", "50%", 32
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd, err := e.Command(ctx, compute.Request{Command: "touch ready; sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Start()
	compute.ReleaseCommandFiles(cmd)
	if err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			cmd.Wait()
		}
	})
	waitForFile(t, filepath.Join(e.Root(), "ready"))
	if e.UsesSystemdScope() {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", cmd.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		path, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::")
		if !ok {
			t.Fatalf("expected a cgroup v2 scope, got %q", data)
		}
		for file, want := range map[string]string{"memory.max": "268435456", "pids.max": "32", "cpu.max": "50000 100000"} {
			data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", path, file))
			if err != nil || strings.TrimSpace(string(data)) != want {
				t.Fatalf("%s = %q, %v", file, data, err)
			}
		}
	} else {
		t.Log("systemd user scopes unavailable")
	}
	cancel()
	var status *exec.ExitError
	err = cmd.Wait()
	waited = true
	if !errors.As(err, &status) {
		t.Fatalf("expected canceled command exit, got %v", err)
	}

	// The fallback still runs Bubblewrap and enforces a hard address-space limit.
	e.DisableSystemdScope()
	r := call(t, e, "shell_exec", map[string]any{"command": "ulimit -v; exit 23"})
	if r["exit_code"] != 23 || r["used_systemd_scope"] != false || r["stdout"] != "262144\n" {
		t.Fatal(r)
	}
}

func TestTmpConfigurationAndCompactPayloads(t *testing.T) {
	root := t.TempDir()
	if _, err := compute.New(compute.Config{Root: root, TmpSize: "invalid"}); err == nil {
		t.Fatal("expected invalid tmp_size to fail")
	}
	if _, err := compute.New(compute.Config{Root: root, TmpHostPath: "relative/tmp"}); err == nil {
		t.Fatal("expected relative tmp_host_path to fail")
	}
	if _, err := compute.New(compute.Config{Root: root, TmpHostPath: "/etc"}); err == nil {
		t.Fatal("expected system tmp_host_path to fail")
	}
	if _, err := compute.New(compute.Config{Root: root, TmpHostPath: filepath.Join(root, "sub")}); err == nil {
		t.Fatal("expected workspace-overlapping tmp_host_path to fail")
	}

	hostTmp := t.TempDir()
	e, err := compute.New(compute.Config{Root: root, TmpSize: "512M", TmpHostPath: hostTmp})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.TmpSizeBytes() != 512<<20 || !e.HasTmpHost() {
		t.Fatalf("unexpected tmp configuration: size=%d host=%v", e.TmpSizeBytes(), e.HasTmpHost())
	}
	writeFixture(t, filepath.Join(root, "hello.txt"), "one\ntwo\n")
	read := call(t, e, "file_read", map[string]any{"path": "hello.txt"})
	if read["lines"] != nil || read["content"] != "1: one\n2: two" {
		t.Fatalf("unexpected file_read payload: %v", read)
	}

	// AllowGit leaves .git unmasked in bwrap args while keeping .harness masked.
	gitRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(gitRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	ge, err := compute.New(compute.Config{Root: gitRoot, AllowGit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ge.Close()
	cmd, err := ge.Command(context.Background(), compute.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	compute.ReleaseCommandFiles(cmd)
	joined := strings.Join(cmd.Args, " ")
	if strings.Contains(joined, filepath.Join(gitRoot, ".git")) {
		t.Fatalf("expected .git to be unmasked when AllowGit=true: %s", joined)
	}
	if !strings.Contains(joined, filepath.Join(gitRoot, ".harness")) {
		t.Fatalf("expected .harness to remain masked when AllowGit=true: %s", joined)
	}
}

func TestHostExecutionMode(t *testing.T) {
	root := t.TempDir()
	if _, err := compute.New(compute.Config{Root: root, ExecutionMode: "invalid"}); err == nil {
		t.Fatal("expected invalid execution_mode to fail")
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".harness", "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, ".harness", "private", "scoped_env.json"), `{"demo":{"DEMO_SECRET":"ok-secret"},"bad":{"LD_PRELOAD":"/tmp/x"}}`)

	t.Setenv("HOST_MODE_TEST_VAR", "from-host")
	e, err := compute.New(compute.Config{Root: root, ExecutionMode: "host", DefaultTimeoutSec: 5, MaxTimeoutSec: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	// Host mode runs without Bubblewrap.
	e.SetBwrapPath("")

	// 1. shell_exec inherits host env, runs in workspace root, reports honest flags.
	r := call(t, e, "shell_exec", map[string]any{
		"command":   `printf '%s:%s' "$HOST_MODE_TEST_VAR" "$PWD"`,
		"read_only": true,
	})
	if r["exit_code"] != 0 || r["stdout"] != "from-host:"+e.Root() || r["used_systemd_scope"] != false ||
		r["read_only"] != false || r["allow_network"] != true || r["allow_gpu"] != true {
		t.Fatalf("unexpected host shell_exec result: %v", r)
	}

	// 2. Subdirectory cwd and outside-workspace absolute host paths work in host mode; .harness remains blocked.
	subRes := call(t, e, "shell_exec", map[string]any{"command": "pwd", "cwd": "sub"})
	if subRes["exit_code"] != 0 || strings.TrimSpace(subRes["stdout"].(string)) != filepath.Join(e.Root(), "sub") {
		t.Fatalf("unexpected host cwd result: %v", subRes)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "note.txt")
	wRes := call(t, e, "file_write", map[string]any{"path": outsideFile, "content": "hello host\n"})
	if wRes["created"] != true {
		t.Fatalf("expected outside file_write to succeed in host mode: %v", wRes)
	}
	rRes := call(t, e, "file_read", map[string]any{"path": outsideFile})
	if rRes["content"] != "1: hello host" {
		t.Fatalf("unexpected outside file_read result: %v", rRes)
	}
	eRes := call(t, e, "file_edit", map[string]any{"path": outsideFile, "old_text": "hello", "new_text": "hi"})
	if eRes["replacements"] != 1 {
		t.Fatalf("unexpected outside file_edit result: %v", eRes)
	}
	sRes := call(t, e, "file_search", map[string]any{"path": outsideDir, "pattern": "hi host"})
	if sRes["count"] != 1 {
		t.Fatalf("unexpected outside file_search result: %v", sRes)
	}
	tRes := call(t, e, "file_tree", map[string]any{"path": outsideDir})
	if tRes["count"] != 1 {
		t.Fatalf("unexpected outside file_tree result: %v", tRes)
	}
	extCWD := call(t, e, "shell_exec", map[string]any{"command": "pwd", "cwd": outsideDir})
	if extCWD["exit_code"] != 0 || strings.TrimSpace(extCWD["stdout"].(string)) != outsideDir {
		t.Fatalf("unexpected outside shell_exec cwd result: %v", extCWD)
	}
	if extCWD["cwd"] != outsideDir {
		t.Fatalf("expected outside shell_exec cwd field %q, got %q", outsideDir, extCWD["cwd"])
	}
	// Absolute path inside workspace is resolved cleanly as an in-workspace directory.
	inWS := call(t, e, "file_read", map[string]any{"path": filepath.Join(e.Root(), "sub")})
	if inWS["type"] != "directory" {
		t.Fatalf("expected absolute path inside workspace to read as in-workspace dir, got %v", inWS)
	}
	// Symlink pointing to .harness must be blocked even for non-existent new files.
	harnessLink := filepath.Join(outsideDir, "harness_link")
	if err := os.Symlink(filepath.Join(e.Root(), ".harness"), harnessLink); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Call(context.Background(), "file_write", map[string]any{
		"path":    filepath.Join(harnessLink, "new_evil.txt"),
		"content": "nope",
	}); err == nil {
		t.Fatal("expected file_write through symlink to .harness for new file to be rejected")
	}
	if _, err := os.Stat(filepath.Join(e.Root(), ".harness", "new_evil.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .harness/new_evil.txt not to be created, err=%v", err)
	}
	// Non-regular host file (FIFO) is rejected before os.Open so it never hangs.
	hostFIFO := filepath.Join(outsideDir, "host_fifo")
	if err := syscall.Mkfifo(hostFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": hostFIFO}); err == nil {
		t.Fatal("expected host file_read on FIFO to fail")
	}
	// .harness remains strictly protected even in host mode.
	for _, bad := range []string{".harness", filepath.Join(e.Root(), ".harness")} {
		if _, err := e.Call(context.Background(), "shell_exec", map[string]any{"command": "pwd", "cwd": bad}); err == nil {
			t.Fatalf("expected %q to be rejected in host mode", bad)
		}
		if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": bad}); err == nil {
			t.Fatalf("expected file_read %q to be rejected in host mode", bad)
		}
	}
	// Flipping live back to sandbox immediately re-jails outside paths.
	if err := e.SetPolicy("sandbox", false, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": outsideFile}); err == nil {
		t.Fatal("expected outside file_read to be rejected after live flip to sandbox")
	}
	if err := e.SetPolicy("host", true, true, true); err != nil {
		t.Fatal(err)
	}

	// 3. code_run works without bwrap and still enforces clean-env/login_shell guards.
	cr := call(t, e, "code_run", map[string]any{"language": "python3", "code": `import os; print(os.environ.get("HOST_MODE_TEST_VAR", ""))`})
	if cr["exit_code"] != 0 || cr["stdout"] != "from-host\n" {
		t.Fatalf("unexpected host code_run result: %v", cr)
	}
	if _, err := e.Call(context.Background(), "code_run", map[string]any{"language": "sh", "code": "true", "env_profile": "demo"}); err == nil {
		t.Fatal("expected code_run env_profile to fail in host mode")
	}
	if _, err := e.Call(context.Background(), "code_run", map[string]any{"language": "sh", "code": "true", "login_shell": true}); err == nil {
		t.Fatal("expected code_run login_shell to fail in host mode")
	}

	// 4. Scoped credential profile injection & forbidden variable rejection.
	profRes := call(t, e, "shell_exec", map[string]any{"command": `printf '%s' "$DEMO_SECRET"`, "credential_profile": "demo"})
	if profRes["exit_code"] != 0 || profRes["stdout"] != "ok-secret" {
		t.Fatalf("unexpected host credential_profile result: %v", profRes)
	}
	if _, err := e.Call(context.Background(), "shell_exec", map[string]any{"command": "true", "credential_profile": "bad"}); err == nil {
		t.Fatal("expected forbidden credential_profile variable to fail in host mode")
	}

	// 5. Timeout kills entire process group including background descendants.
	pidFile := filepath.Join(root, "timeout_child.pid")
	toRes := call(t, e, "shell_exec", map[string]any{
		"command":     fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile),
		"timeout_sec": 1,
	})
	if toRes["timed_out"] != true || toRes["exit_code"] != 124 {
		t.Fatalf("expected timeout result, got: %v", toRes)
	}
	if raw, err := os.ReadFile(pidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			time.Sleep(50 * time.Millisecond)
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("timeout left descendant pid %d alive (kill err=%v)", pid, err)
			}
		}
	}

	// 6. Emergency Stop cancels active host execution and kills its process group.
	stopPidFile := filepath.Join(root, "stop_child.pid")
	done := make(chan map[string]any, 1)
	go func() {
		done <- call(t, e, "shell_exec", map[string]any{
			"command":     fmt.Sprintf("sleep 30 & echo $! > %q; wait", stopPidFile),
			"timeout_sec": 10,
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stopPidFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.Stop()
	stopRes := <-done
	if stopRes["canceled"] != true || stopRes["exit_code"] != 130 {
		t.Fatalf("expected canceled stop result, got: %v", stopRes)
	}
	if raw, err := os.ReadFile(stopPidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			time.Sleep(50 * time.Millisecond)
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("Stop() left descendant pid %d alive (kill err=%v)", pid, err)
			}
		}
	}

	// 7. NewScoped ALWAYS forces sandbox mode even when ExecutionMode="host" is passed.
	scopedRoot := filepath.Join(t.TempDir(), ".wt", "scoped-task")
	if err := os.MkdirAll(scopedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(scopedRoot, ".git"), "gitdir: /nonexistent\n")
	se, err := compute.NewScoped(compute.Config{Root: scopedRoot, ExecutionMode: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()
	if mode, _, _, _ := se.Policy(); mode != "sandbox" {
		t.Fatalf("expected NewScoped to force sandbox mode, got %q", mode)
	}
	se.SetBwrapPath("")
	if _, err := se.Command(context.Background(), compute.Request{Command: "true"}); err == nil {
		t.Fatal("expected scoped engine without bwrap to refuse execution")
	}
}

func TestSandboxExecutionMode(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	hostTmp := t.TempDir()

	// 1. Default empty execution_mode resolves to "sandbox".
	e, err := compute.New(compute.Config{Root: root, AllowNetwork: true, TmpSize: "256M"})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if mode, _, _, _ := e.Policy(); mode != "sandbox" {
		t.Fatalf("expected default execution_mode=sandbox, got %q", mode)
	}

	// 2. Sandbox mode with missing bwrap refuses execution (never falls back to host).
	savedBwrap := e.BwrapPath()
	e.SetBwrapPath("")
	if _, err := e.Command(context.Background(), compute.Request{Command: "true"}); err == nil {
		t.Fatal("expected sandbox mode without bwrap to fail")
	}
	e.SetBwrapPath(savedBwrap)
	if e.BwrapPath() == "" {
		t.Skip("bwrap binary not installed on host")
	}

	// 3. Verify core isolation, read-only, network, detached, tmpfs size, and .git/.harness masking args.
	cmd, err := e.Command(context.Background(), compute.Request{Command: "true", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	compute.ReleaseCommandFiles(cmd)
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--cap-drop ALL",
		"--new-session", "--clearenv", "--die-with-parent", "--share-net",
		"--ro-bind-fd 3", "--seccomp 4",
		fmt.Sprintf("--size %d --tmpfs /tmp", 256<<20),
		filepath.Join(e.Root(), ".harness"),
		filepath.Join(e.Root(), ".git"),
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sandbox args missing %q:\n%s", want, joined)
		}
	}

	// 4. Detached sandbox omits --die-with-parent; writable uses --bind-fd 3.
	detCmd, err := e.Command(context.Background(), compute.Request{Command: "true", Detached: true})
	if err != nil {
		t.Fatal(err)
	}
	compute.ReleaseCommandFiles(detCmd)
	detJoined := strings.Join(detCmd.Args, " ")
	if strings.Contains(detJoined, "--die-with-parent") {
		t.Fatalf("detached sandbox command must omit --die-with-parent: %s", detJoined)
	}
	if !strings.Contains(detJoined, "--bind-fd 3") {
		t.Fatalf("writable sandbox command missing --bind-fd 3: %s", detJoined)
	}

	// 5. TmpHostPath + AllowGit=true binds host tmp via --bind-fd and unmasks .git while keeping .harness masked.
	he, err := compute.New(compute.Config{Root: root, TmpHostPath: hostTmp, AllowGit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer he.Close()
	hCmd, err := he.Command(context.Background(), compute.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	compute.ReleaseCommandFiles(hCmd)
	hJoined := strings.Join(hCmd.Args, " ")
	if !strings.Contains(hJoined, "--bind-fd 5 /tmp") {
		t.Fatalf("expected host tmp bind-fd mount: %s", hJoined)
	}
	if strings.Contains(hJoined, filepath.Join(he.Root(), ".git")) {
		t.Fatalf("expected .git unmasked when AllowGit=true: %s", hJoined)
	}
	if !strings.Contains(hJoined, filepath.Join(he.Root(), ".harness")) {
		t.Fatalf("expected .harness masked when AllowGit=true: %s", hJoined)
	}
}

func TestFileReadEndLine(t *testing.T) {
	var tenLines strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&tenLines, "line%d\n", i)
	}
	var manyLines strings.Builder
	for i := 1; i <= 260; i++ {
		fmt.Fprintf(&manyLines, "row%d\n", i)
	}

	t.Run("SandboxMode", func(t *testing.T) {
		e := engine(t, nil)
		writeFixture(t, filepath.Join(e.Root(), "ten.txt"), tenLines.String())
		writeFixture(t, filepath.Join(e.Root(), "many.txt"), manyLines.String())

		// start_line + end_line range
		r := call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "end_line": 4})
		if r["content"] != "2: line2\n3: line3\n4: line4" || r["start_line"] != 2 || r["end_line"] != 4 || r["total_lines"] != 10 || r["next_start_line"] != 5 {
			t.Fatalf("unexpected start_line+end_line result: %v", r)
		}

		// end_line only (start_line defaults to 1)
		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "end_line": 3})
		if r["content"] != "1: line1\n2: line2\n3: line3" || r["start_line"] != 1 || r["end_line"] != 3 || r["next_start_line"] != 4 {
			t.Fatalf("unexpected end_line-only result: %v", r)
		}

		// single-line range (start_line == end_line)
		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 5, "end_line": 5})
		if r["content"] != "5: line5" || r["start_line"] != 5 || r["end_line"] != 5 || r["next_start_line"] != 6 {
			t.Fatalf("unexpected single-line result: %v", r)
		}

		// both end_line and max_lines provided -> takes smaller window
		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "end_line": 8, "max_lines": 3})
		if r["content"] != "2: line2\n3: line3\n4: line4" || r["end_line"] != 4 || r["next_start_line"] != 5 {
			t.Fatalf("unexpected max_lines-smaller result: %v", r)
		}
		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "end_line": 4, "max_lines": 10})
		if r["content"] != "2: line2\n3: line3\n4: line4" || r["end_line"] != 4 || r["next_start_line"] != 5 {
			t.Fatalf("unexpected end_line-smaller result: %v", r)
		}

		// end_line > default 200 without max_lines honors end_line up to maxListEntries
		r = call(t, e, "file_read", map[string]any{"path": "many.txt", "start_line": 1, "end_line": 250})
		if r["start_line"] != 1 || r["end_line"] != 250 || r["total_lines"] != 260 || r["next_start_line"] != 251 {
			t.Fatalf("unexpected >200 end_line result: start=%v end=%v total=%v next=%v", r["start_line"], r["end_line"], r["total_lines"], r["next_start_line"])
		}

		// end_line omitted preserves existing max_lines behavior
		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "max_lines": 2})
		if r["content"] != "2: line2\n3: line3" || r["end_line"] != 3 || r["next_start_line"] != 4 {
			t.Fatalf("unexpected max_lines-only result: %v", r)
		}

		// end_line < start_line returns clear error
		if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": "ten.txt", "start_line": 5, "end_line": 3}); err == nil || !strings.Contains(err.Error(), "end_line must be >= start_line") {
			t.Fatalf("expected end_line < start_line error, got: %v", err)
		}
		failCall(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 1, "end_line": 0})
		failCall(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 1, "end_line": "bad"})
	})

	t.Run("HostMode", func(t *testing.T) {
		e := engine(t, func(cfg *compute.Config) {
			cfg.ExecutionMode = "host"
		})
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "ten.txt")
		writeFixture(t, outsideFile, tenLines.String())

		// start_line + end_line range on outside-workspace host file
		r := call(t, e, "file_read", map[string]any{"path": outsideFile, "start_line": 3, "end_line": 6})
		if r["content"] != "3: line3\n4: line4\n5: line5\n6: line6" || r["start_line"] != 3 || r["end_line"] != 6 || r["total_lines"] != 10 || r["next_start_line"] != 7 {
			t.Fatalf("unexpected host start_line+end_line result: %v", r)
		}

		// both end_line and max_lines provided -> takes smaller window
		r = call(t, e, "file_read", map[string]any{"path": outsideFile, "start_line": 2, "end_line": 8, "max_lines": 2})
		if r["content"] != "2: line2\n3: line3" || r["end_line"] != 3 || r["next_start_line"] != 4 {
			t.Fatalf("unexpected host combined window result: %v", r)
		}

		// end_line omitted preserves existing max_lines behavior
		r = call(t, e, "file_read", map[string]any{"path": outsideFile, "start_line": 8, "max_lines": 2})
		if r["content"] != "8: line8\n9: line9" || r["end_line"] != 9 || r["next_start_line"] != 10 {
			t.Fatalf("unexpected host max_lines-only result: %v", r)
		}

		// end_line < start_line returns clear error in host mode
		if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": outsideFile, "start_line": 5, "end_line": 4}); err == nil || !strings.Contains(err.Error(), "end_line must be >= start_line") {
			t.Fatalf("expected host end_line < start_line error, got: %v", err)
		}
	})
}
