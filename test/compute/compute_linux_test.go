package compute_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	if r["lines"] != nil || r["content"] != "1: alpha\n2: beta" || r["total_lines"] != 4 || r["next_start_line"] != 3 || r["sha256"] != w["sha256"] {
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
	for _, path := range []string{"escape", "inroot", "alias/auth.db", "local/new", "hardlink", "fifo", ".harness/private/auth.json", "nested/.harness/state/auth.db", ".git/config", "nested/.git/config"} {
		failCall(t, e, "file_read", map[string]any{"path": path})
		failCall(t, e, "file_write", map[string]any{"path": path, "content": "changed"})
	}
	failCall(t, e, "file_read", map[string]any{"path": ".", "root": filepath.Dir(outside)})
	failCall(t, e, "shell_exec", map[string]any{"command": ":", "cwd": "local"})
	if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" {
		t.Fatalf("external file changed: %q %v", data, err)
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
}

func TestBoundedOutputTimeoutAndStop(t *testing.T) {
	e := engine(t, nil)
	r := call(t, e, "shell_exec", map[string]any{"command": `printf '\033[31mred\033[0m\n'; printf 'tick\ntick\ntick\n'; head -c 5000000 /dev/zero | tr '\000' x; head -c 5000000 /dev/zero | tr '\000' y >&2`})
	if sp, ok := r["spill_path"].(string); ok && sp != "" {
		t.Cleanup(func() { _ = os.Remove(sp) })
	} else {
		t.Fatalf("expected spill_path to be populated for >limit output, got %v", r["spill_path"])
	}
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
		t.Fatal("Stop did not terminate the command")
	}
	testutil.AssertNever(t, 500*time.Millisecond, "descendant survived Stop", func() bool {
		_, err := os.Stat(filepath.Join(e.Root(), "survived"))
		return !errors.Is(err, os.ErrNotExist)
	})
}

func waitForFile(t *testing.T, name string) {
	t.Helper()
	testutil.WaitForFile(t, name, 3*time.Second)
}

func TestNativeExecutionMode(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".harness", "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, ".harness", "private", "scoped_env.json"), `{"demo":{"DEMO_SECRET":"ok-secret"},"bad":{"LD_PRELOAD":"/tmp/x"}}`)

	t.Setenv("NATIVE_MODE_TEST_VAR", "from-host")
	e, err := compute.New(compute.Config{Root: root, ExecutionMode: "host", DefaultTimeoutSec: 5, MaxTimeoutSec: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	if mode, _, _, _ := e.Policy(); mode != "host" {
		t.Fatalf("expected Policy() mode=host, got %q", mode)
	}

	// 1. shell_exec inherits host env, runs in workspace root, reports honest flags (read_only=false in host mode).
	r := call(t, e, "shell_exec", map[string]any{
		"command":   `printf '%s:%s' "$NATIVE_MODE_TEST_VAR" "$PWD"`,
		"read_only": true,
	})
	if r["exit_code"] != 0 || r["stdout"] != "from-host:"+e.Root() ||
		r["read_only"] != false || r["allow_network"] != true || r["allow_gpu"] != true {
		t.Fatalf("unexpected native shell_exec result: %v", r)
	}

	// 2. Subdirectory cwd and outside-workspace absolute host paths work; .harness remains blocked.
	subRes := call(t, e, "shell_exec", map[string]any{"command": "pwd", "cwd": "sub"})
	if subRes["exit_code"] != 0 || strings.TrimSpace(subRes["stdout"].(string)) != filepath.Join(e.Root(), "sub") {
		t.Fatalf("unexpected cwd result: %v", subRes)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "note.txt")
	wRes := call(t, e, "file_write", map[string]any{"path": outsideFile, "content": "hello native\n"})
	if wRes["created"] != true {
		t.Fatalf("expected outside file_write to succeed: %v", wRes)
	}
	rRes := call(t, e, "file_read", map[string]any{"path": outsideFile})
	if rRes["content"] != "1: hello native" {
		t.Fatalf("unexpected outside file_read result: %v", rRes)
	}
	eRes := call(t, e, "file_edit", map[string]any{"path": outsideFile, "old_text": "hello", "new_text": "hi"})
	if eRes["replacements"] != 1 {
		t.Fatalf("unexpected outside file_edit result: %v", eRes)
	}
	sRes := call(t, e, "file_search", map[string]any{"path": outsideDir, "pattern": "hi native"})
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
		t.Fatal("expected file_read on FIFO to fail")
	}
	// .harness remains strictly protected.
	for _, bad := range []string{".harness", filepath.Join(e.Root(), ".harness")} {
		if _, err := e.Call(context.Background(), "shell_exec", map[string]any{"command": "pwd", "cwd": bad}); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
		if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": bad}); err == nil {
			t.Fatalf("expected file_read %q to be rejected", bad)
		}
	}

	// 3. code_run enforces clean-env/login_shell guards.
	cr := call(t, e, "code_run", map[string]any{"language": "python3", "code": `import os; print(os.environ.get("NATIVE_MODE_TEST_VAR", ""))`})
	if cr["exit_code"] != 0 || cr["stdout"] != "from-host\n" {
		t.Fatalf("unexpected code_run result: %v", cr)
	}
	if _, err := e.Call(context.Background(), "code_run", map[string]any{"language": "sh", "code": "true", "env_profile": "demo"}); err == nil {
		t.Fatal("expected code_run env_profile to fail")
	}
	if _, err := e.Call(context.Background(), "code_run", map[string]any{"language": "sh", "code": "true", "login_shell": true}); err == nil {
		t.Fatal("expected code_run login_shell to fail")
	}

	// 4. Scoped credential profile injection & forbidden variable rejection.
	profRes := call(t, e, "shell_exec", map[string]any{"command": `printf '%s' "$DEMO_SECRET"`, "credential_profile": "demo"})
	if profRes["exit_code"] != 0 || profRes["stdout"] != "ok-secret" {
		t.Fatalf("unexpected credential_profile result: %v", profRes)
	}
	if _, err := e.Call(context.Background(), "shell_exec", map[string]any{"command": "true", "credential_profile": "bad"}); err == nil {
		t.Fatal("expected forbidden credential_profile variable to fail")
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
			testutil.WaitUntil(t, time.Second, fmt.Sprintf("timeout descendant %d exit", pid), func() bool {
				return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			})
		}
	}

	// 6. Emergency Stop cancels active execution and kills its process group.
	stopPidFile := filepath.Join(root, "stop_child.pid")
	done := make(chan map[string]any, 1)
	go func() {
		done <- call(t, e, "shell_exec", map[string]any{
			"command":     fmt.Sprintf("sleep 30 & echo $! > %q; wait", stopPidFile),
			"timeout_sec": 10,
		})
	}()
	testutil.WaitForFile(t, stopPidFile, 2*time.Second)
	e.Stop()
	stopRes := <-done
	if stopRes["canceled"] != true || stopRes["exit_code"] != 130 {
		t.Fatalf("expected canceled stop result, got: %v", stopRes)
	}
	if raw, err := os.ReadFile(stopPidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			testutil.WaitUntil(t, time.Second, fmt.Sprintf("stopped descendant %d exit", pid), func() bool {
				return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			})
		}
	}

	// 7. SetPolicy updates live flags while preserving host execution mode.
	if err := e.SetPolicy("host", true, true, true); err != nil {
		t.Fatal(err)
	}
	mode, allowNet, allowGPU, allowGit := e.Policy()
	if mode != "host" || !allowNet || !allowGPU || !allowGit {
		t.Fatalf("unexpected updated policy: mode=%q net=%v gpu=%v git=%v", mode, allowNet, allowGPU, allowGit)
	}
}

func TestFileReadEndLine(t *testing.T) {
	var tenLines strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&tenLines, "line%d\n", i)
	}
	var manyLines strings.Builder
	for i := 1; i <= 460; i++ {
		fmt.Fprintf(&manyLines, "row%d\n", i)
	}

	t.Run("Workspace", func(t *testing.T) {
		e := engine(t, nil)
		writeFixture(t, filepath.Join(e.Root(), "ten.txt"), tenLines.String())
		writeFixture(t, filepath.Join(e.Root(), "many.txt"), manyLines.String())

		r := call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "end_line": 4})
		if r["content"] != "2: line2\n3: line3\n4: line4" || r["start_line"] != 2 || r["end_line"] != 4 || r["total_lines"] != 10 || r["next_start_line"] != 5 {
			t.Fatalf("unexpected start_line+end_line result: %v", r)
		}

		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "end_line": 3})
		if r["content"] != "1: line1\n2: line2\n3: line3" || r["start_line"] != 1 || r["end_line"] != 3 || r["next_start_line"] != 4 {
			t.Fatalf("unexpected end_line-only result: %v", r)
		}

		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 5, "end_line": 5})
		if r["content"] != "5: line5" || r["start_line"] != 5 || r["end_line"] != 5 || r["next_start_line"] != 6 {
			t.Fatalf("unexpected single-line result: %v", r)
		}

		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "end_line": 8, "max_lines": 3})
		if r["content"] != "2: line2\n3: line3\n4: line4" || r["end_line"] != 4 || r["next_start_line"] != 5 {
			t.Fatalf("unexpected max_lines-smaller result: %v", r)
		}
		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "end_line": 4, "max_lines": 10})
		if r["content"] != "2: line2\n3: line3\n4: line4" || r["end_line"] != 4 || r["next_start_line"] != 5 {
			t.Fatalf("unexpected end_line-smaller result: %v", r)
		}

		r = call(t, e, "file_read", map[string]any{"path": "many.txt"})
		if r["start_line"] != 1 || r["end_line"] != 400 || r["total_lines"] != 460 || r["next_start_line"] != 401 {
			t.Fatalf("unexpected default 400-line result: start=%v end=%v total=%v next=%v", r["start_line"], r["end_line"], r["total_lines"], r["next_start_line"])
		}

		r = call(t, e, "file_read", map[string]any{"path": "many.txt", "start_line": 1, "end_line": 450})
		if r["start_line"] != 1 || r["end_line"] != 450 || r["total_lines"] != 460 || r["next_start_line"] != 451 {
			t.Fatalf("unexpected >400 end_line result: start=%v end=%v total=%v next=%v", r["start_line"], r["end_line"], r["total_lines"], r["next_start_line"])
		}

		r = call(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 2, "max_lines": 2})
		if r["content"] != "2: line2\n3: line3" || r["end_line"] != 3 || r["next_start_line"] != 4 {
			t.Fatalf("unexpected max_lines-only result: %v", r)
		}

		if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": "ten.txt", "start_line": 5, "end_line": 3}); err == nil || !strings.Contains(err.Error(), "end_line must be >= start_line") {
			t.Fatalf("expected end_line < start_line error, got: %v", err)
		}
		failCall(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 1, "end_line": 0})
		failCall(t, e, "file_read", map[string]any{"path": "ten.txt", "start_line": 1, "end_line": "bad"})
	})

	t.Run("ExternalPath", func(t *testing.T) {
		e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "ten.txt")
		outsideMany := filepath.Join(outsideDir, "many.txt")
		writeFixture(t, outsideFile, tenLines.String())
		writeFixture(t, outsideMany, manyLines.String())

		r := call(t, e, "file_read", map[string]any{"path": outsideMany})
		if r["start_line"] != 1 || r["end_line"] != 400 || r["total_lines"] != 460 || r["next_start_line"] != 401 {
			t.Fatalf("unexpected external default 400-line result: start=%v end=%v total=%v next=%v", r["start_line"], r["end_line"], r["total_lines"], r["next_start_line"])
		}

		r = call(t, e, "file_read", map[string]any{"path": outsideFile, "start_line": 3, "end_line": 6})
		if r["content"] != "3: line3\n4: line4\n5: line5\n6: line6" || r["start_line"] != 3 || r["end_line"] != 6 || r["total_lines"] != 10 || r["next_start_line"] != 7 {
			t.Fatalf("unexpected external start_line+end_line result: %v", r)
		}

		r = call(t, e, "file_read", map[string]any{"path": outsideFile, "start_line": 2, "end_line": 8, "max_lines": 2})
		if r["content"] != "2: line2\n3: line3" || r["end_line"] != 3 || r["next_start_line"] != 4 {
			t.Fatalf("unexpected external combined window result: %v", r)
		}

		r = call(t, e, "file_read", map[string]any{"path": outsideFile, "start_line": 8, "max_lines": 2})
		if r["content"] != "8: line8\n9: line9" || r["end_line"] != 9 || r["next_start_line"] != 10 {
			t.Fatalf("unexpected external max_lines-only result: %v", r)
		}

		if _, err := e.Call(context.Background(), "file_read", map[string]any{"path": outsideFile, "start_line": 5, "end_line": 4}); err == nil || !strings.Contains(err.Error(), "end_line must be >= start_line") {
			t.Fatalf("expected external end_line < start_line error, got: %v", err)
		}
	})
}

func TestOutputSpillBeyondLimitPreservesFullOutput(t *testing.T) {
	e := engine(t, func(cfg *compute.Config) {
		cfg.MaxOutputChars = 12000
	})
	r := call(t, e, "shell_exec", map[string]any{
		"command": `python3 -c '
import sys
for i in range(1, 501):
    print(f"out-{i:04d} padding-alpha-beta-gamma-tail-{i:04d}")
    print(f"err-{i:04d} padding-delta-epsilon-zeta-tail-{i:04d}", file=sys.stderr)
'`,
	})
	if r["exit_code"] != 0 || r["truncated"] != false {
		t.Fatalf("expected exit_code=0 and truncated=false within 4MiB spill cap, got exit=%v truncated=%v", r["exit_code"], r["truncated"])
	}
	if len(r["stdout"].(string)) > 12000 || len(r["stderr"].(string)) > 12000 {
		t.Fatalf("expected inline stdout/stderr clipped to 12000 bytes, got stdout=%d stderr=%d", len(r["stdout"].(string)), len(r["stderr"].(string)))
	}
	spillPath, _ := r["spill_path"].(string)
	if spillPath == "" {
		t.Fatalf("expected non-empty spill_path for >12KB output, got %v", r["spill_path"])
	}
	t.Cleanup(func() { _ = os.Remove(spillPath) })

	raw, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("read spill file %q: %v", spillPath, err)
	}
	var payload struct {
		Stdout          string `json:"stdout"`
		Stderr          string `json:"stderr"`
		StdoutTruncated bool   `json:"stdout_truncated"`
		StderrTruncated bool   `json:"stderr_truncated"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal spill file: %v", err)
	}
	if payload.StdoutTruncated || payload.StderrTruncated {
		t.Fatalf("expected no hard truncation flags, got stdout=%v stderr=%v", payload.StdoutTruncated, payload.StderrTruncated)
	}
	if len(payload.Stdout) <= 12000 || !strings.Contains(payload.Stdout, "tail-0500") {
		t.Fatalf("expected full stdout >12KB with tail-0500 in spill file, got len=%d", len(payload.Stdout))
	}
	if len(payload.Stderr) <= 12000 || !strings.Contains(payload.Stderr, "err-0500") {
		t.Fatalf("expected full stderr >12KB with err-0500 in spill file, got len=%d", len(payload.Stderr))
	}
}

func TestFileTreeDefaultIgnoreAndIncludeIgnored(t *testing.T) {
	ignoredDirs := []string{"node_modules", ".git", "dist", "target", ".venv", "__pycache__"}

	seedTree := func(t *testing.T, base string) {
		t.Helper()
		writeFixture(t, filepath.Join(base, "src/main.go"), "package main\n")
		writeFixture(t, filepath.Join(base, "node_modules/pkg/index.js"), "module.exports = 1\n")
		writeFixture(t, filepath.Join(base, ".git/config"), "[core]\n")
		writeFixture(t, filepath.Join(base, "dist/bundle.js"), "console.log(1)\n")
		writeFixture(t, filepath.Join(base, "target/release.bin"), "ok\n")
		writeFixture(t, filepath.Join(base, ".venv/pyvenv.cfg"), "home=/usr\n")
		writeFixture(t, filepath.Join(base, "__pycache__/mod.pyc"), "pyc\n")
	}

	t.Run("Workspace", func(t *testing.T) {
		e := engine(t, nil)
		seedTree(t, e.Root())

		tree := call(t, e, "file_tree", nil)
		text := tree["tree"].(string)
		if !strings.Contains(text, "main.go") {
			t.Fatalf("expected src/main.go in default workspace tree: %s", text)
		}
		for _, dir := range ignoredDirs {
			if strings.Contains(text, dir) {
				t.Fatalf("expected %q omitted from default workspace tree: %s", dir, text)
			}
		}

		included := call(t, e, "file_tree", map[string]any{"include_ignored": true})
		incText := included["tree"].(string)
		for _, dir := range []string{"node_modules", "dist", "target", ".venv", "__pycache__"} {
			if !strings.Contains(incText, dir) {
				t.Fatalf("expected %q in workspace tree with include_ignored=true: %s", dir, incText)
			}
		}
		if strings.Contains(incText, ".harness") {
			t.Fatalf("expected .harness to remain hidden even with include_ignored=true: %s", incText)
		}

		// Explicitly targeting or descending inside an ignored dir lists its contents by default.
		nmTree := call(t, e, "file_tree", map[string]any{"path": "node_modules"})
		if !strings.Contains(nmTree["tree"].(string), "index.js") {
			t.Fatalf("expected explicit node_modules root to list contents: %s", nmTree["tree"])
		}
		pkgTree := call(t, e, "file_tree", map[string]any{"path": "node_modules/pkg"})
		if !strings.Contains(pkgTree["tree"].(string), "index.js") {
			t.Fatalf("expected root inside node_modules to list contents: %s", pkgTree["tree"])
		}

		failCall(t, e, "file_tree", map[string]any{"include_ignored": "yes"})
	})

	t.Run("ExternalPath", func(t *testing.T) {
		e := engine(t, func(cfg *compute.Config) { cfg.ExecutionMode = "host" })
		outsideDir := t.TempDir()
		seedTree(t, outsideDir)

		tree := call(t, e, "file_tree", map[string]any{"path": outsideDir})
		text := tree["tree"].(string)
		if !strings.Contains(text, "main.go") {
			t.Fatalf("expected src/main.go in default external tree: %s", text)
		}
		for _, dir := range ignoredDirs {
			if strings.Contains(text, dir) {
				t.Fatalf("expected %q omitted from default external tree: %s", dir, text)
			}
		}

		included := call(t, e, "file_tree", map[string]any{"path": outsideDir, "include_ignored": true})
		incText := included["tree"].(string)
		for _, dir := range ignoredDirs {
			if !strings.Contains(incText, dir) {
				t.Fatalf("expected %q in external tree with include_ignored=true: %s", dir, incText)
			}
		}

		distTree := call(t, e, "file_tree", map[string]any{"path": filepath.Join(outsideDir, "dist")})
		if !strings.Contains(distTree["tree"].(string), "bundle.js") {
			t.Fatalf("expected explicit external dist root to list contents: %s", distTree["tree"])
		}
		pkgTree := call(t, e, "file_tree", map[string]any{"path": filepath.Join(outsideDir, "node_modules/pkg")})
		if !strings.Contains(pkgTree["tree"].(string), "index.js") {
			t.Fatalf("expected external root inside node_modules to list contents: %s", pkgTree["tree"])
		}

		failCall(t, e, "file_tree", map[string]any{"path": outsideDir, "include_ignored": 123})
	})
}
