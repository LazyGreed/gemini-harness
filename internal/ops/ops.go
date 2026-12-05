// Package ops manages a local Gemini Harness installation on Linux.
package ops

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const usage = `Usage: gemini-harness [--workspace-root DIR] [--config FILE] <install|start> [OPTIONS]

Commands:
  install [--source-root DIR]             Build ./cmd/gemini-harness with Go
  install --package FILE --sha256 DIGEST  Install a verified local executable
  start [--local-only | --tunnel]         Run in the foreground (local by default)
          [--harness-binary FILE]         Use a specific application executable

--workspace-root defaults to GEMINI_HARNESS_WORKSPACE_ROOT or the working
 directory. --config selects the application TOML configuration. --harness-binary
 overrides the executable used by start, which defaults to the running binary.

Install runs the application's init and publishes the binary under
 .harness/private/bin in the workspace. Without --source-root or --package, it
 builds the current checkout when it contains go.mod and otherwise installs the
 running executable. --source-root defaults to the working directory. Supply
 --sha256 from a trusted release channel when using --package. Use a trusted
 workspace, source checkout, and executable override.

--tunnel waits up to 20 seconds for readiness from the supervised app before
 running cloudflared with .harness/private/cloudflared-config.yml and its
 existing credentials. The app must support serve --ready-fd.
 Ctrl+C, SIGTERM, or SIGHUP stops the supervised commands.
`

// Options carries the values the consolidated CLI parses before the command.
type Options struct {
	WorkspaceRoot string
	ConfigPath    string
	// Self is the running executable. Start uses it when --harness-binary is absent.
	Self string
}

type options struct {
	root   string
	config string
	self   string
	out    io.Writer
	err    io.Writer
}

func (o *options) flags(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(o.err)
	flags.Usage = func() { fmt.Fprint(o.out, usage) }
	flags.StringVar(&o.root, "workspace-root", o.root, "workspace directory")
	flags.StringVar(&o.config, "config", o.config, "application TOML configuration path")
	flags.StringVar(&o.self, "harness-binary", o.self, "application executable for start")
	return flags
}

// Run executes an ops command and returns its exit status.
func Run(input Options, args []string, signals <-chan os.Signal, stdout, stderr io.Writer) (int, error) {
	if signals == nil {
		owned := make(chan os.Signal, 2)
		signal.Notify(owned, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(owned)
		signals = owned
	}
	root := input.WorkspaceRoot
	if root == "" {
		root = os.Getenv("GEMINI_HARNESS_WORKSPACE_ROOT")
	}
	opts := options{root: root, config: input.ConfigPath, self: input.Self, out: stdout, err: stderr}
	global := opts.flags("gemini-harness")
	if err := global.Parse(args); err != nil {
		return flagResult(err)
	}
	if global.NArg() == 0 {
		return 2, errors.New("specify install or start (use --help)")
	}
	name := global.Arg(0)
	if name == "help" {
		global.Usage()
		return 0, nil
	}
	flags := opts.flags(name)
	var install installOptions
	var localOnly, tunnel bool
	switch name {
	case "install":
		flags.StringVar(&install.source, "source-root", "", "Go application source checkout")
		flags.StringVar(&install.pkg, "package", "", "local prebuilt application executable")
		flags.StringVar(&install.sha256, "sha256", "", "expected SHA-256 of the prebuilt executable")
	case "start":
		flags.BoolVar(&localOnly, "local-only", false, "run only the application (default)")
		flags.BoolVar(&tunnel, "tunnel", false, "run cloudflared with the existing config")
	default:
		return 2, fmt.Errorf("unknown command %q (use --help)", name)
	}
	if err := flags.Parse(global.Args()[1:]); err != nil {
		return flagResult(err)
	}
	if flags.NArg() != 0 {
		return 2, errors.New("unexpected positional argument (use --help)")
	}
	explicitBinary := false
	flags.Visit(func(f *flag.Flag) { explicitBinary = explicitBinary || f.Name == "harness-binary" })
	if name == "install" && explicitBinary {
		return 2, errors.New("use --package and --sha256 to install a prebuilt executable")
	}
	if localOnly && tunnel {
		return 2, errors.New("--local-only and --tunnel are mutually exclusive")
	}
	if opts.config != "" && !filepath.IsAbs(opts.config) {
		absolute, err := filepath.Abs(opts.config)
		if err != nil {
			return 2, err
		}
		opts.config = absolute
	}
	if err := install.validate(); err != nil {
		return 2, err
	}

	ws, err := openWorkspace(opts.root, opts.config, stdout, stderr)
	if err != nil {
		return 1, err
	}
	if name == "install" {
		if err := checkDependencies(); err != nil {
			return 1, err
		}
		return install.run(ws, opts.self, signals)
	}
	binary, err := ws.application(opts.self)
	if err != nil {
		return 1, err
	}
	if tunnel {
		var consoleMu sync.Mutex
		ws.out = lockOutput(ws.out, &consoleMu)
		ws.err = lockOutput(ws.err, &consoleMu)
	}
	app := service{
		name: "harness serve",
		cmd:  ws.command(binary, "serve"),
		hint: "check the workspace configuration and run gemini-harness doctor",
	}
	if !tunnel {
		return supervise(signals, app)
	}
	cf, err := ws.tunnel()
	if err != nil {
		return 1, err
	}
	app.readyWithin = tunnelReadinessTimeout
	return supervise(signals, app, cf)
}

func flagResult(err error) (int, error) {
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	return 2, err
}

func checkDependencies() error {
	for _, name := range []string{"bwrap", "git"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("install %s and make it available on PATH: %w", name, err)
		}
	}
	return nil
}

func (ws workspace) tunnel() (service, error) {
	cfg := filepath.Join(ws.private, "cloudflared-config.yml")
	if err := checkFile(cfg, false, true); err != nil {
		return service{}, fmt.Errorf("cannot use the existing tunnel config: %w (restore the named tunnel config or use --local-only)", err)
	}
	binary, err := exec.LookPath("cloudflared")
	if err != nil {
		return service{}, fmt.Errorf("make cloudflared available on PATH or use --local-only: %w", err)
	}
	// Cloudflared writes its JSON logfile to stdout and its console logs to stderr.
	status := &tunnelLog{out: ws.err}
	cmd := exec.Command(binary, "tunnel", "--config", cfg, "--no-autoupdate", "--loglevel", "info", "--logfile", "/dev/stdout", "run")
	cmd.Dir = ws.root
	cmd.Stdout = status
	cmd.WaitDelay = shutdownGrace
	env := cmd.Environ()
	cmd.Env = make([]string, 0, len(env))
	for _, variable := range env {
		if !strings.HasPrefix(variable, "TUNNEL_") {
			cmd.Env = append(cmd.Env, variable)
		}
	}
	return service{
		name:        "cloudflared",
		cmd:         cmd,
		hint:        "check the existing cloudflared config and its credentials-file path and permissions",
		beforeStart: func() { status.print("Cloudflare tunnel connecting") },
	}, nil
}

// The harness and tunnel can write to the caller's console concurrently.
func lockOutput(out io.Writer, mu *sync.Mutex) io.Writer {
	if _, isFile := out.(*os.File); out == nil || isFile {
		return out
	}
	return lockedOutput{out, mu}
}

type lockedOutput struct {
	out io.Writer
	mu  *sync.Mutex
}

func (w lockedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}
