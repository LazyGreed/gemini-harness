// harness-ops manages a local Gemini Harness installation on Linux.
package main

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
	"syscall"
)

const usage = `Usage: harness-ops [--workspace-root DIR] [--harness-binary FILE] COMMAND [OPTIONS]

Commands:
  install [--source-root DIR]             Build ./cmd/gemini-harness with Go
  install --package FILE --sha256 DIGEST  Install a verified local executable
  start [--local-only | --tunnel]         Run in the foreground (local by default)
  doctor                                Check bwrap, git, and the local harness

--workspace-root defaults to GEMINI_HARNESS_WORKSPACE_ROOT or the working
 directory. --harness-binary overrides .harness/private/bin/gemini-harness for
 start and doctor. Both flags also work after the command.

Install runs the application's init and publishes the binary under
 .harness/private/bin in the workspace. --source-root defaults to the working
 directory. Supply --sha256 from a trusted release channel when using --package.
 Use a trusted workspace, source checkout, and executable override.

--tunnel waits up to 20 seconds for readiness from the supervised app before
 running cloudflared with .harness/private/cloudflared-config.yml and its
 existing credentials. The app must support serve --ready-fd.
 Ctrl+C, SIGTERM, or SIGHUP stops the supervised commands.
`

func main() {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code, err := run(os.Args[1:], signals)
	signal.Stop(signals)
	if err != nil {
		fmt.Fprintln(os.Stderr, "harness-ops:", err)
	}
	os.Exit(code)
}

type options struct {
	root   string
	binary string
}

func (o *options) flags(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() { fmt.Fprint(os.Stdout, usage) }
	flags.StringVar(&o.root, "workspace-root", o.root, "workspace directory")
	flags.StringVar(&o.binary, "harness-binary", o.binary, "application executable for start and doctor")
	return flags
}

func run(args []string, signals <-chan os.Signal) (int, error) {
	opts := options{root: os.Getenv("GEMINI_HARNESS_WORKSPACE_ROOT")}
	global := opts.flags("harness-ops")
	if err := global.Parse(args); err != nil {
		return flagResult(err)
	}
	if global.NArg() == 0 {
		return 2, errors.New("specify install, start, or doctor (use --help)")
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
	case "doctor":
	default:
		return 2, fmt.Errorf("unknown command %q (use --help)", name)
	}
	if err := flags.Parse(global.Args()[1:]); err != nil {
		return flagResult(err)
	}
	if flags.NArg() != 0 {
		return 2, errors.New("unexpected positional argument (use --help)")
	}
	if name == "install" && opts.binary != "" {
		return 2, errors.New("use --package and --sha256 to install a prebuilt executable")
	}
	if localOnly && tunnel {
		return 2, errors.New("--local-only and --tunnel are mutually exclusive")
	}
	if err := install.validate(); err != nil {
		return 2, err
	}

	ws, err := openWorkspace(opts.root)
	if err != nil {
		return 1, err
	}
	if name == "install" || name == "doctor" {
		if err := checkDependencies(); err != nil {
			return 1, err
		}
	}
	if name == "install" {
		return install.run(ws, signals)
	}
	binary, err := ws.application(opts.binary)
	if err != nil {
		return 1, err
	}
	if name == "doctor" {
		return supervise(signals, service{name: "harness doctor", cmd: ws.command(binary, "doctor")})
	}

	app := service{
		name: "harness serve",
		cmd:  ws.command(binary, "serve"),
		hint: "check the workspace configuration and run harness-ops doctor",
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
	// The config selects the named tunnel and contains the credential file path.
	// Keep cloudflared output off the operator console, including startup errors.
	cmd := exec.Command(binary, "tunnel", "--config", cfg, "--no-autoupdate", "run")
	cmd.Dir = ws.root
	env := cmd.Environ()
	cmd.Env = make([]string, 0, len(env))
	for _, variable := range env {
		if !strings.HasPrefix(variable, "TUNNEL_") {
			cmd.Env = append(cmd.Env, variable)
		}
	}
	return service{
		name: "cloudflared",
		cmd:  cmd,
		hint: "check the existing cloudflared config and its credentials-file path and permissions",
	}, nil
}
