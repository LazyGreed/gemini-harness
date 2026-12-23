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
	"syscall"
)

const usage = `Usage: gemini-harness [--workspace-root DIR] [--config FILE] <install|start> [OPTIONS]

Commands:
  install [--source-root DIR]             Build ./cmd/gemini-harness with Go
  install --package FILE --sha256 DIGEST  Install a verified local executable
  start [--local-only | --tunnel | --tailscale | --tailscale-funnel]
          Run in the foreground (local by default)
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

type startMode int

const (
	modeLocal startMode = iota
	modeCloudflare
	modeTailscaleServe
	modeTailscaleFunnel
)

type parsedCommand struct {
	name    string
	opts    options
	install InstallOptions
	mode    startMode
	help    bool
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

// Run executes an ops command and returns its exit status. For tunnel and
// Tailscale modes, stderr may receive concurrent writes from the application
// and the tunnel status writer.
func Run(input Options, args []string, signals <-chan os.Signal, stdout, stderr io.Writer) (int, error) {
	if signals == nil {
		owned := make(chan os.Signal, 2)
		signal.Notify(owned, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(owned)
		signals = owned
	}
	cmd, code, err := parseOpsCommand(input, args, stdout, stderr)
	if err != nil || cmd.help {
		return code, err
	}
	ws, err := OpenWorkspace(cmd.opts.root, cmd.opts.config, stdout, stderr)
	if err != nil {
		return 1, err
	}
	if cmd.name == "install" {
		if err := checkDependencies(); err != nil {
			return 1, err
		}
		return cmd.install.Run(ws, cmd.opts.self, signals)
	}
	return runStart(ws, cmd.opts.self, cmd.mode, signals, stderr)
}

func parseOpsCommand(input Options, args []string, stdout, stderr io.Writer) (parsedCommand, int, error) {
	root := input.WorkspaceRoot
	if root == "" {
		root = os.Getenv("GEMINI_HARNESS_WORKSPACE_ROOT")
	}
	opts := options{root: root, config: input.ConfigPath, self: input.Self, out: stdout, err: stderr}
	global := opts.flags("gemini-harness")
	if err := global.Parse(args); err != nil {
		code, err := flagResult(err)
		return parsedCommand{help: err == nil}, code, err
	}
	if global.NArg() == 0 {
		return parsedCommand{}, 2, errors.New("specify install or start (use --help)")
	}
	name := global.Arg(0)
	if name == "help" {
		global.Usage()
		return parsedCommand{help: true}, 0, nil
	}
	flags := opts.flags(name)
	var install InstallOptions
	var localOnly, tunnel, tailscaleServe, tailscaleFunnel bool
	switch name {
	case "install":
		flags.StringVar(&install.Source, "source-root", "", "Go application source checkout")
		flags.StringVar(&install.Package, "package", "", "local prebuilt application executable")
		flags.StringVar(&install.SHA256, "sha256", "", "expected SHA-256 of the prebuilt executable")
	case "start":
		flags.BoolVar(&localOnly, "local-only", false, "run only the application (default)")
		flags.BoolVar(&tunnel, "tunnel", false, "run cloudflared with the existing config")
		flags.BoolVar(&tailscaleServe, "tailscale", false, "expose over private Tailscale Serve HTTPS")
		flags.BoolVar(&tailscaleFunnel, "tailscale-funnel", false, "expose publicly over Tailscale Funnel HTTPS")
	default:
		return parsedCommand{}, 2, fmt.Errorf("unknown command %q (use --help)", name)
	}
	if err := flags.Parse(global.Args()[1:]); err != nil {
		code, err := flagResult(err)
		return parsedCommand{help: err == nil}, code, err
	}
	if flags.NArg() != 0 {
		return parsedCommand{}, 2, errors.New("unexpected positional argument (use --help)")
	}
	explicitBinary := false
	flags.Visit(func(f *flag.Flag) { explicitBinary = explicitBinary || f.Name == "harness-binary" })
	if name == "install" && explicitBinary {
		return parsedCommand{}, 2, errors.New("use --package and --sha256 to install a prebuilt executable")
	}
	mode, err := resolveStartMode(localOnly, tunnel, tailscaleServe, tailscaleFunnel)
	if err != nil {
		return parsedCommand{}, 2, err
	}
	if opts.config != "" && !filepath.IsAbs(opts.config) {
		absolute, err := filepath.Abs(opts.config)
		if err != nil {
			return parsedCommand{}, 2, err
		}
		opts.config = absolute
	}
	if err := install.Validate(); err != nil {
		return parsedCommand{}, 2, err
	}
	return parsedCommand{name: name, opts: opts, install: install, mode: mode}, 0, nil
}

func resolveStartMode(localOnly, tunnel, tailscaleServe, tailscaleFunnel bool) (startMode, error) {
	modeCount := 0
	for _, enabled := range []bool{localOnly, tunnel, tailscaleServe, tailscaleFunnel} {
		if enabled {
			modeCount++
		}
	}
	if modeCount > 1 {
		return modeLocal, errors.New("--local-only, --tunnel, --tailscale, and --tailscale-funnel are mutually exclusive")
	}
	switch {
	case tunnel:
		return modeCloudflare, nil
	case tailscaleServe:
		return modeTailscaleServe, nil
	case tailscaleFunnel:
		return modeTailscaleFunnel, nil
	default:
		return modeLocal, nil
	}
}

func runStart(ws Workspace, self string, mode startMode, signals <-chan os.Signal, stderr io.Writer) (int, error) {
	lockMode := "local"
	switch mode {
	case modeCloudflare:
		lockMode = "cloudflare"
	case modeTailscaleServe:
		lockMode = "tailscale-serve"
	case modeTailscaleFunnel:
		lockMode = "tailscale-funnel"
	}
	port, err := ws.mcpPort()
	if err != nil {
		if mode != modeLocal {
			return 1, err
		}
		port = defaultMCPPort
	}
	instLock, err := AcquireInstanceLock(ws.private, lockMode, port)
	if err != nil {
		return 1, err
	}
	defer instLock.Release()

	binary, err := ws.application(self)
	if err != nil {
		return 1, err
	}
	appCmd := ws.command(binary, "serve")
	appCmd.WaitDelay = ShutdownGrace
	app := Service{
		Name: "harness serve",
		Cmd:  appCmd,
		Hint: "check the workspace configuration and run gemini-harness doctor",
	}
	if mode == modeLocal {
		return Supervise(signals, app)
	}
	notices, finish := startTunnelNotices(stderr)
	defer finish()
	var tun Service
	switch mode {
	case modeCloudflare:
		tun, err = ws.tunnel(notices)
	case modeTailscaleServe:
		tun, err = ws.tailscaleTunnel(false, notices)
	case modeTailscaleFunnel:
		tun, err = ws.tailscaleTunnel(true, notices)
	}
	if err != nil {
		return 1, err
	}
	app.ReadyWithin = tunnelReadinessTimeout
	return Supervise(signals, app, tun)
}

func flagResult(err error) (int, error) {
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	return 2, err
}

func checkDependencies() error {
	for _, name := range []string{"git"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("install %s and make it available on PATH: %w", name, err)
		}
	}
	return nil
}

func (ws Workspace) tunnel(notices chan<- string) (Service, error) {
	cfg := filepath.Join(ws.private, "cloudflared-config.yml")
	if err := checkFile(cfg, false, true); err != nil {
		return Service{}, fmt.Errorf("cannot use the existing tunnel config: %w (restore the named tunnel config or use --local-only)", err)
	}
	binary, err := exec.LookPath("cloudflared")
	if err != nil {
		return Service{}, fmt.Errorf("make cloudflared available on PATH or use --local-only: %w", err)
	}
	status := &tunnelLog{notices: notices}
	cmd := exec.Command(binary, "tunnel", "--config", cfg, "--no-autoupdate", "run")
	cmd.Dir = ws.root
	cmd.Stderr = status
	cmd.WaitDelay = ShutdownGrace
	env := cmd.Environ()
	cmd.Env = make([]string, 0, len(env))
	for _, variable := range env {
		if !strings.HasPrefix(variable, "TUNNEL_") {
			cmd.Env = append(cmd.Env, variable)
		}
	}
	return Service{
		Name:            "cloudflared",
		Cmd:             cmd,
		Hint:            "check the existing cloudflared config and its credentials-file path and permissions",
		MustStayRunning: true,
		BeforeStart:     func() { status.notice("Cloudflare tunnel connecting") },
	}, nil
}
