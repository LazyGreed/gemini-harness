//go:build linux

package ops_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/ops"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestMain(m *testing.M) {
	if os.Getenv("HARNESS_OPS_TEST_PROCESS") == "1" {
		self, _ := os.Executable()
		code, err := ops.Run(ops.Options{WorkspaceRoot: os.Getenv("GEMINI_HARNESS_WORKSPACE_ROOT"), Self: self}, os.Args[1:], nil, os.Stdout, os.Stderr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

const fakeApp = `#!/bin/sh
set -eu
cmd=
skip=
for arg in "$@"; do
  if [ -n "$skip" ]; then skip=; continue; fi
  case "$arg" in
    --workspace-root|--config) skip=1 ;;
    --*) ;;
    *) cmd=$arg; break ;;
  esac
done
ready=no
for arg in "$@"; do
  if [ "$arg" = '--ready-fd=3' ]; then ready=yes; fi
done
case "$cmd" in
  init)
    echo init-secret
    echo init-error-secret >&2
    printf '%s\n' "$@" > "$OPS_TEST_ROOT/init"
    exit "${OPS_TEST_EXIT:-0}"
    ;;
  doctor)
    printf '%s\n' "$@"
    ;;
  serve)
    trap 'if [ -n "${sleeper:-}" ]; then kill "$sleeper" 2>/dev/null || :; wait "$sleeper" 2>/dev/null || :; fi; printf stopped > "$OPS_TEST_ROOT/app-stop"; exit 0' TERM
    if [ "$OPS_TEST_MODE" = stubborn ]; then trap '' TERM; fi
    printf '%s\n' "$@" > "$OPS_TEST_ROOT/serve"
    case "$OPS_TEST_MODE" in
      exit) exit "${OPS_TEST_EXIT:-0}" ;;
      stubborn) exec /bin/sleep 20 ;;
    esac
    if [ "$ready" = yes ]; then
      case "$OPS_TEST_MODE" in
        bad-ready) printf 'wrong\n' >&3; exec 3>&- ;;
        close-ready) exec 3>&- ;;
        no-ready) ;;
        *)
          while [ ! -f "$OPS_TEST_ROOT/release-ready" ]; do /bin/sleep 0.01 || :; done
          printf 'ready\n' >&3
          exec 3>&-
          ;;
      esac
    fi
    if [ "$OPS_TEST_MODE" = stdout-after-tunnel ]; then
      while [ ! -f "$OPS_TEST_ROOT/release-app-output" ]; do /bin/sleep 0.01 || :; done
      printf 'normal application output\n'
    fi
    set +e
    while :; do
      /bin/sleep 20 &
      sleeper=$!
      wait "$sleeper"
      if [ $? -eq 0 ]; then exit 2; fi
    done
    ;;
  *) exit 3 ;;
esac
`

const fakeTunnel = `#!/bin/sh
set -eu
trap 'printf stopped > "$OPS_TEST_ROOT/tunnel-stop"; exit 0' TERM
if [ -n "${TUNNEL_TOKEN:-}" ]; then exit 11; fi
echo cloudflare-credential-secret
echo cloudflare-error-secret >&2
printf '%s\n' "$@" > "$OPS_TEST_ROOT/tunnel"
if [ ! -f "$OPS_TEST_ROOT/release-ready" ]; then
  printf early > "$OPS_TEST_ROOT/tunnel-early"
  exit 12
fi
if [ -n "$OPS_TEST_TUNNEL_EVENT" ]; then
  stamp=2026-12-05T22:12:09Z
  connection=12345678-1234-4234-9234-123456789abc
  fields="connIndex=0 connection=$connection event=0 ip=192.0.2.3 location=iad10 protocol=quic"
  registration="$stamp INF Registered tunnel connection $fields"
  diagnostic="$stamp ERR Register tunnel error from server side error=\"Unauthorized: Invalid tunnel secret\" connIndex=0"
  printf '%s\n' "$registration" "$diagnostic"
  printf '%s padding=%17000s\n' "$registration" '' >&2
  printf '%s\000\n' "$registration" >&2
  printf '%s\n' "$stamp INF Starting tunnel token=private-token" >&2
  printf '%s\n' "$stamp WRN Registered tunnel connection $fields" >&2
  printf '%s\n' "invalid-timestamp INF Registered tunnel connection $fields" >&2
  printf '%s\n' "$stamp INF Registered tunnel connection" >&2
  printf '%s\n' "$stamp ERR Request failed error=\"Unauthorized: Invalid tunnel secret\" headers=private-authorization" >&2
  printf '%s\n' "$stamp ERR Register tunnel error from server side error=\"Unauthorized: Invalid tunnel secret suffix\"" >&2
  printf '%s\n' "$stamp ERR Register tunnel error from server side headers=\"$diagnostic\"" >&2
  case "$OPS_TEST_TUNNEL_EVENT" in
    registered) printf '%s\n' "$registration" "$registration" >&2 ;;
    registered-json)
      json='{"level":"info","time":"2026-12-05T22:12:09Z","message":"Registered tunnel connection","connIndex":0,"connection":"12345678-1234-4234-9234-123456789abc"}'
      printf '%s\n' "$json" "$json" >&2
      ;;
    invalid-secret|invalid-secret-exit) printf '%s\n' "$diagnostic" "$diagnostic" >&2 ;;
  esac
  printf sent > "$OPS_TEST_ROOT/tunnel-events"
  if [ "$OPS_TEST_TUNNEL_EVENT" = invalid-secret-exit ]; then exit 7; fi
fi
for n in 1 2 3 4 5 6 7 8 9 10; do
  if [ -f "$OPS_TEST_ROOT/fail-tunnel" ]; then exit 7; fi
  /bin/sleep 1 || :
done
exit 2
`

type fixture struct {
	root, app, path, config string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "bin")
	private := filepath.Join(root, ".harness", "private")
	for _, dir := range []string{path, private} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f := fixture{root, filepath.Join(root, "app"), path, filepath.Join(private, "cloudflared-config.yml")}
	put(t, f.app, fakeApp, 0o700)
	put(t, filepath.Join(path, "cloudflared"), fakeTunnel, 0o700)
	for _, binary := range []string{"git"} {
		put(t, filepath.Join(path, binary), "#!/bin/sh\nexit 0\n", 0o700)
	}
	return f
}

func put(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	testutil.WriteFileMode(t, path, []byte(contents), mode)
}

func (f fixture) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(), "HARNESS_OPS_TEST_PROCESS=1", "PATH="+f.path,
		"GEMINI_HARNESS_WORKSPACE_ROOT="+f.root, "OPS_TEST_ROOT="+f.root, "OPS_TEST_MODE=exit", "OPS_TEST_EXIT=0", "OPS_TEST_TUNNEL_EVENT=")
	return cmd
}

func requireExit(t *testing.T, err error, code int, logs string) {
	t.Helper()
	if err == nil && code == 0 {
		return
	}
	var failure *exec.ExitError
	if code == 0 || !errors.As(err, &failure) || failure.ExitCode() != code {
		t.Fatalf("want exit %d, got %v\n%s", code, err, logs)
	}
}

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	testutil.WaitForFile(t, path, 5*time.Second)
}

func TestLocalStart(t *testing.T) {
	f := newFixture(t)
	put(t, f.config, "tunnel: use-existing\n", 0o600)
	for _, args := range [][]string{{"start"}, {"start", "--local-only"}} {
		cmd := f.command(t, append(args, "--harness-binary", f.app)...)
		logs, err := cmd.CombinedOutput()
		requireExit(t, err, 0, string(logs))
		requireFile(t, filepath.Join(f.root, "serve"), "--workspace-root\n"+f.root+"\nserve\n")
		if _, err := os.Stat(filepath.Join(f.root, "tunnel")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("local start launched cloudflared")
		}
	}
	cmd := f.command(t, "--harness-binary", f.app, "start")
	cmd.Env = append(cmd.Env, "OPS_TEST_EXIT=9")
	logs, err := cmd.CombinedOutput()
	requireExit(t, err, 9, string(logs))
}

func TestStartUsesSelfByDefault(t *testing.T) {
	f := newFixture(t)
	t.Setenv("OPS_TEST_ROOT", f.root)
	t.Setenv("OPS_TEST_MODE", "exit")
	code, err := ops.Run(ops.Options{WorkspaceRoot: f.root, Self: f.app}, []string{"start", "--local-only"}, nil, io.Discard, io.Discard)
	if code != 0 || err != nil {
		t.Fatalf("start with the running executable returned %d, %v", code, err)
	}
	requireFile(t, filepath.Join(f.root, "serve"), "--workspace-root\n"+f.root+"\nserve\n")
}

func TestRelativeConfigIsForwardedAbsolute(t *testing.T) {
	f := newFixture(t)
	config := filepath.Join(f.root, "custom.toml")
	put(t, config, "tunnel: use-existing\n", 0o600)
	cmd := f.command(t, "start", "--local-only", "--config", "custom.toml", "--harness-binary", f.app)
	logs, err := cmd.CombinedOutput()
	requireExit(t, err, 0, string(logs))
	requireFile(t, filepath.Join(f.root, "serve"), "--workspace-root\n"+f.root+"\n--config\n"+config+"\nserve\n")
}

func TestTunnelOptInAndShutdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		code int
	}{
		{"interrupt", syscall.SIGINT, 130},
		{"terminate", syscall.SIGTERM, 143},
		{"hangup", syscall.SIGHUP, 129},
		{"tunnel-failure", 0, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			const config = "tunnel: use-existing\ncredentials-file: .harness/private/cloudflared-credentials.json\nloglevel: warn\nlogfile: .harness/private/custom.log\n"
			credentials := filepath.Join(filepath.Dir(f.config), "cloudflared-credentials.json")
			put(t, f.config, config, 0o600)
			put(t, credentials, `{"TunnelSecret":"fake"}`, 0o600)
			cmd := f.command(t, "start", "--tunnel", "--harness-binary", f.app)
			cmd.Env = append(cmd.Env, "OPS_TEST_MODE=wait", "TUNNEL_TOKEN=ignored-environment-token")
			var logs bytes.Buffer
			cmd.Stdout, cmd.Stderr = &logs, &logs
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Process.Kill()
			waitForFile(t, filepath.Join(f.root, "serve"))
			requireFile(t, filepath.Join(f.root, "serve"), "--workspace-root\n"+f.root+"\nserve\n--ready-fd=3\n")
			put(t, filepath.Join(f.root, "release-ready"), "", 0o600)
			waitForFile(t, filepath.Join(f.root, "tunnel"))
			if tc.sig == 0 {
				put(t, filepath.Join(f.root, "fail-tunnel"), "", 0o600)
			} else if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			requireExit(t, err, tc.code, logs.String())
			if strings.Contains(logs.String(), "secret") {
				t.Fatalf("cloudflared output leaked: %s", logs.String())
			}
			requireFile(t, f.config, config)
			requireAbsent(t, filepath.Join(f.root, "tunnel-early"))
			requireFile(t, credentials, `{"TunnelSecret":"fake"}`)
			requireFile(t, filepath.Join(f.root, "tunnel"), "tunnel\n--config\n"+f.config+"\n--no-autoupdate\nrun\n")
			requireFile(t, filepath.Join(f.root, "app-stop"), "stopped")
			if tc.sig != 0 {
				requireFile(t, filepath.Join(f.root, "tunnel-stop"), "stopped")
			}
		})
	}
}

func TestTunnelReportsSanitizedStatus(t *testing.T) {
	const connecting = "Cloudflare tunnel connecting"
	const connected = "Cloudflare tunnel connected"
	const rejected = "Cloudflare rejected the tunnel secret"
	for _, tc := range []struct {
		event, diagnostic, unexpected string
		earlyExit                     bool
	}{
		{"registered", connected, rejected, false},
		{"registered-json", connected, rejected, false},
		{"invalid-secret", rejected, connected, false},
		{"invalid-secret-exit", rejected, connected, true},
	} {
		t.Run(tc.event, func(t *testing.T) {
			f := newFixture(t)
			put(t, f.config, "tunnel: use-existing\n", 0o600)
			logFile, err := os.Create(filepath.Join(f.root, "console"))
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			cmd := f.command(t, "start", "--tunnel", "--harness-binary", f.app)
			cmd.Env = append(cmd.Env, "OPS_TEST_MODE=wait", "OPS_TEST_TUNNEL_EVENT="+tc.event)
			cmd.Stdout, cmd.Stderr = logFile, logFile
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
					_ = cmd.Wait()
				}
			}()
			waitForFile(t, filepath.Join(f.root, "serve"))
			requireFile(t, logFile.Name(), "")
			put(t, filepath.Join(f.root, "release-ready"), "", 0o600)
			wantExit := 7
			if !tc.earlyExit {
				waitForFile(t, filepath.Join(f.root, "tunnel-events"))
				waitForLog(t, logFile.Name(), tc.diagnostic)
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				wantExit = 143
			}
			err = cmd.Wait()
			contents, readErr := os.ReadFile(logFile.Name())
			if readErr != nil {
				t.Fatal(readErr)
			}
			logs := string(contents)
			requireExit(t, err, wantExit, logs)
			if !strings.HasPrefix(logs, connecting) || strings.Count(logs, connecting) != 1 || strings.Count(logs, tc.diagnostic) != 1 || strings.Contains(logs, tc.unexpected) {
				t.Fatalf("unexpected tunnel status output: %q", logs)
			}
			if tc.diagnostic == rejected && !strings.Contains(logs, "credentials for the configured tunnel") {
				t.Fatalf("missing credential repair instructions: %q", logs)
			}
			for _, raw := range []string{"cloudflare-credential-secret", "cloudflare-error-secret", "private-", "Unauthorized:", "Registered tunnel connection", "12345678-1234-4234-9234-123456789abc", "192.0.2.3", "\x00"} {
				if strings.Contains(logs, raw) {
					t.Fatalf("cloudflared output leaked: %q", logs)
				}
			}
			if !tc.earlyExit {
				requireFile(t, filepath.Join(f.root, "tunnel-stop"), "stopped")
			}
			requireFile(t, filepath.Join(f.root, "app-stop"), "stopped")
		})
	}
}

type blockedTunnelStatus struct {
	message string
	started chan struct{}
	release chan struct{}
}

func (w blockedTunnelStatus) Write(p []byte) (int, error) {
	if string(p) == w.message+"\n" {
		close(w.started)
		<-w.release
	}
	return len(p), nil
}

func TestTunnelBlockedStatusPreservesOutputAndInterrupt(t *testing.T) {
	for _, status := range []string{"connecting", "connected"} {
		t.Run(status, func(t *testing.T) {
			f := newFixture(t)
			put(t, f.config, "tunnel: use-existing\n", 0o600)
			t.Setenv("PATH", f.path)
			t.Setenv("OPS_TEST_ROOT", f.root)
			t.Setenv("OPS_TEST_MODE", "stdout-after-tunnel")
			t.Setenv("OPS_TEST_TUNNEL_EVENT", "registered")
			appOutput, err := os.Create(filepath.Join(f.root, "app-output"))
			if err != nil {
				t.Fatal(err)
			}
			defer appOutput.Close()
			blocked := blockedTunnelStatus{"Cloudflare tunnel " + status, make(chan struct{}), make(chan struct{})}
			signals := make(chan os.Signal, 1)
			done := make(chan struct{})
			var code int
			var runErr error
			go func() {
				defer close(done)
				code, runErr = ops.Run(ops.Options{WorkspaceRoot: f.root, Self: f.app}, []string{"start", "--tunnel"}, signals, struct{ io.Writer }{appOutput}, blocked)
			}()
			defer func() {
				close(blocked.release)
				select {
				case signals <- os.Interrupt:
				default:
				}
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("supervisor did not return during cleanup")
				}
			}()
			waitForFile(t, filepath.Join(f.root, "serve"))
			put(t, filepath.Join(f.root, "release-ready"), "", 0o600)
			select {
			case <-blocked.started:
			case <-time.After(5 * time.Second):
				t.Fatal("tunnel status writer never started")
			}
			waitForFile(t, filepath.Join(f.root, "tunnel-events"))
			put(t, filepath.Join(f.root, "release-app-output"), "", 0o600)
			waitForLog(t, appOutput.Name(), "normal application output")
			signals <- os.Interrupt
			select {
			case <-done:
				if code != 130 || runErr != nil {
					t.Fatalf("interrupt returned %d, %v", code, runErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("interrupt waited for blocked tunnel status output")
			}
			requireFile(t, filepath.Join(f.root, "tunnel-stop"), "stopped")
			requireFile(t, filepath.Join(f.root, "app-stop"), "stopped")
		})
	}
}

func waitForLog(t *testing.T, path, want string) {
	t.Helper()
	testutil.WaitUntil(t, 5*time.Second, fmt.Sprintf("log %q", want), func() bool {
		logs, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(logs), want)
	})
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent, stat returned %v", path, err)
	}
}

func TestTunnelRejectsUnreadyApplication(t *testing.T) {
	for _, tc := range []struct{ name, mode, diagnostic string }{
		{"exit", "exit", "readiness"},
		{"closed-pipe", "close-ready", "closed its readiness pipe"},
		{"invalid-message", "bad-ready", "invalid readiness message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			put(t, f.config, "tunnel: use-existing\n", 0o600)
			cmd := f.command(t, "start", "--tunnel", "--harness-binary", f.app)
			cmd.Env = append(cmd.Env, "OPS_TEST_MODE="+tc.mode)
			logs, err := cmd.CombinedOutput()
			requireExit(t, err, 1, string(logs))
			if !strings.Contains(string(logs), tc.diagnostic) {
				t.Fatalf("want readiness diagnostic %q, got %s", tc.diagnostic, logs)
			}
			requireAbsent(t, filepath.Join(f.root, "tunnel"))
		})
	}
}

func TestTunnelReadinessTimeout(t *testing.T) {
	f := newFixture(t)
	app := exec.Command(f.app, "--workspace-root", f.root, "serve")
	app.Env = append(os.Environ(), "OPS_TEST_ROOT="+f.root, "OPS_TEST_MODE=no-ready")
	cf := exec.Command(filepath.Join(f.path, "cloudflared"))
	cf.Env = append(os.Environ(), "OPS_TEST_ROOT="+f.root)
	code, err := ops.Supervise(nil,
		ops.Service{Name: "harness serve", Cmd: app, ReadyWithin: 250 * time.Millisecond},
		ops.Service{Name: "cloudflared", Cmd: cf, MustStayRunning: true},
	)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "no readiness message within 250ms") {
		t.Fatalf("timeout returned %d, %v", code, err)
	}
	requireFile(t, filepath.Join(f.root, "app-stop"), "stopped")
	requireAbsent(t, filepath.Join(f.root, "tunnel"))
}

func TestSuperviseMustStayRunningUniform(t *testing.T) {
	primary := exec.Command("/bin/sleep", "20")
	aux := exec.Command("/bin/sh", "-c", "exit 0")
	code, err := ops.Supervise(nil,
		ops.Service{Name: "harness serve", Cmd: primary},
		ops.Service{Name: "tailscale serve", Cmd: aux, MustStayRunning: true},
	)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "exited while the harness was running") {
		t.Fatalf("expected uniform MustStayRunning failure, got code=%d err=%v", code, err)
	}
}

func TestTailscaleRejectsCorruptConfigTOML(t *testing.T) {
	f := newFixture(t)
	put(t, filepath.Join(f.path, "tailscale"), "#!/bin/sh\nexit 0\n", 0o700)
	put(t, filepath.Join(f.root, ".harness", "config.toml"), "port = [invalid toml\n", 0o600)
	t.Setenv("PATH", f.path)
	code, err := ops.Run(ops.Options{WorkspaceRoot: f.root, Self: f.app}, []string{"start", "--tailscale"}, nil, io.Discard, io.Discard)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "read config") {
		t.Fatalf("expected TOML parse error from --tailscale, got code=%d err=%v", code, err)
	}
}

func TestHangupBeforeTunnelReadiness(t *testing.T) {
	f := newFixture(t)
	put(t, f.config, "tunnel: use-existing\n", 0o600)
	cmd := f.command(t, "start", "--tunnel", "--harness-binary", f.app)
	cmd.Env = append(cmd.Env, "OPS_TEST_MODE=no-ready")
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitForFile(t, filepath.Join(f.root, "serve"))
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	requireExit(t, err, 129, logs.String())
	requireFile(t, filepath.Join(f.root, "app-stop"), "stopped")
	requireAbsent(t, filepath.Join(f.root, "tunnel"))
}

func TestShutdownEscalates(t *testing.T) {
	f := newFixture(t)
	cmd := f.command(t, "start", "--harness-binary", f.app)
	cmd.Env = append(cmd.Env, "OPS_TEST_MODE=stubborn")
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitForFile(t, filepath.Join(f.root, "serve"))
	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	requireExit(t, err, 143, logs.String())
	if elapsed := time.Since(start); elapsed < ops.ShutdownGrace || elapsed > 2*ops.ShutdownGrace+2*time.Second {
		t.Fatalf("shutdown took %s with a grace period of %s", elapsed, ops.ShutdownGrace)
	}
}

func TestStartRejectsMissingConfigAndSymlink(t *testing.T) {
	f := newFixture(t)
	cmd := f.command(t, "start", "--tunnel", "--harness-binary", f.app)
	logs, err := cmd.CombinedOutput()
	requireExit(t, err, 1, string(logs))
	if !strings.Contains(string(logs), "cloudflared-config.yml") {
		t.Fatalf("missing tunnel config error: %s", logs)
	}
	if _, err := os.Stat(filepath.Join(f.root, "serve")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("app launched when requested tunnel config was missing")
	}
	link := filepath.Join(f.root, "app-link")
	if err := os.Symlink(f.app, link); err != nil {
		t.Fatal(err)
	}
	cmd = f.command(t, "start", "--harness-binary", link)
	logs, err = cmd.CombinedOutput()
	requireExit(t, err, 1, string(logs))
	if !strings.Contains(string(logs), "symlinks are refused") {
		t.Fatalf("missing symlink error: %s", logs)
	}
	private := filepath.Dir(f.config)
	moved := filepath.Join(f.root, "moved-private")
	if err := os.Rename(private, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, private); err != nil {
		t.Fatal(err)
	}
	cmd = f.command(t, "install")
	logs, err = cmd.CombinedOutput()
	requireExit(t, err, 1, string(logs))
	if !strings.Contains(string(logs), "symlinks are refused") {
		t.Fatalf("missing runtime symlink error: %s", logs)
	}
}

func TestInstallPrebuilt(t *testing.T) {
	f := newFixture(t)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(fakeApp)))
	installed := filepath.Join(f.root, ".harness", "private", "bin", "gemini-harness")
	cmd := f.command(t, "install", "--package", f.app, "--sha256", strings.Repeat("0", 64))
	logs, err := cmd.CombinedOutput()
	requireExit(t, err, 1, string(logs))
	if _, err := os.Stat(filepath.Join(f.root, "init")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("executed an unverified package")
	}
	cmd = f.command(t, "install", "--package", f.app, "--sha256", digest)
	logs, err = cmd.CombinedOutput()
	requireExit(t, err, 0, string(logs))
	if strings.Contains(string(logs), "secret") {
		t.Fatalf("init output leaked: %s", logs)
	}
	requireFile(t, installed, fakeApp)
	requireFile(t, filepath.Join(f.root, "init"), "--workspace-root\n"+f.root+"\ninit\n")
	cmd = f.command(t, "start", "--harness-binary", installed)
	logs, err = cmd.CombinedOutput()
	requireExit(t, err, 0, string(logs))
	bad := strings.Replace(fakeApp, "echo init-secret", "echo failed-init-secret", 1)
	put(t, f.app, bad, 0o700)
	cmd = f.command(t, "install", "--package", f.app, "--sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(bad))))
	cmd.Env = append(cmd.Env, "OPS_TEST_EXIT=8")
	logs, err = cmd.CombinedOutput()
	requireExit(t, err, 8, string(logs))
	requireFile(t, installed, fakeApp)
}

func TestInstallIgnoresUnrelatedGoProject(t *testing.T) {
	f := newFixture(t)
	t.Setenv("OPS_TEST_ROOT", f.root)
	put(t, filepath.Join(f.path, "go"), "#!/bin/sh\nprintf called > \"$OPS_TEST_ROOT/go-called\"\nexit 1\n", 0o700)
	t.Setenv("PATH", f.path)
	project := t.TempDir()
	put(t, filepath.Join(project, "go.mod"), "module example.com/unrelated\n\ngo 1.20\n", 0o600)
	t.Chdir(project)

	ws, err := ops.OpenWorkspace(f.root, "", io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	code, err := (ops.InstallOptions{}).Run(ws, f.app, nil)
	if code != 0 || err != nil {
		t.Fatalf("install = %d, %v; want success from the running executable", code, err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "go-called")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("install built from an unrelated Go project")
	}
	requireFile(t, filepath.Join(f.root, ".harness", "private", "bin", "gemini-harness"), fakeApp)
}

func TestInstallFromSource(t *testing.T) {
	f := newFixture(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	app := filepath.Join(source, "cmd", "gemini-harness")
	if err := os.MkdirAll(app, 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(source, "go.mod"), "module example.com/test-harness\n\ngo 1.20\n", 0o600)
	put(t, filepath.Join(app, "main.go"), `package main
import "os"
func main() {
	if len(os.Args) != 4 || os.Args[1] != "--workspace-root" || os.Args[3] != "init" {
		os.Exit(3)
	}
	if err := os.WriteFile(os.Args[2]+"/source-init", []byte("built from source"), 0600); err != nil {
		os.Exit(4)
	}
}
`, 0o600)
	cmd := f.command(t, "install", "--source-root", source)
	cmd.Env = append(cmd.Env, "PATH="+f.path+string(os.PathListSeparator)+filepath.Dir(goBin),
		"GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	logs, err := cmd.CombinedOutput()
	requireExit(t, err, 0, string(logs))
	requireFile(t, filepath.Join(f.root, "source-init"), "built from source")
}
