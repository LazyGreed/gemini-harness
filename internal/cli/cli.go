// Package cli implements the gemini-harness command-line entrypoint and flag routing.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/bench"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/desktop"
	"github.com/LazyGreed/gemini-harness/internal/harness"
	"github.com/LazyGreed/gemini-harness/internal/hub"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/ops"
	"github.com/LazyGreed/gemini-harness/internal/proxyauth"
	"github.com/LazyGreed/gemini-harness/internal/release"
)

// BuildInfo supplies immutable build version and commit metadata to CLI commands.
type BuildInfo struct {
	Version string
	Commit  string
}

// DefaultBuildInfo returns BuildInfo populated from release.Version.
func DefaultBuildInfo() BuildInfo {
	return BuildInfo{Version: "v" + strings.TrimPrefix(release.Version, "v")}
}

// FormattedVersion formats the version banner printed by --version and version.
func (b BuildInfo) FormattedVersion() string {
	v := strings.TrimSpace(b.Version)
	if v == "" {
		v = "v" + strings.TrimPrefix(release.Version, "v")
	} else if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if c := strings.TrimSpace(b.Commit); c != "" {
		return fmt.Sprintf("gemini-harness %s (%s)", v, c)
	}
	return fmt.Sprintf("gemini-harness %s", v)
}

// Run parses CLI arguments and executes the selected gemini-harness command.
func Run(ctx context.Context, args []string, info BuildInfo, stdout, stderr io.Writer) (int, error) {
	if handled, err := desktop.RunInternal(args); handled {
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	global := flag.NewFlagSet("gemini-harness", flag.ContinueOnError)
	global.SetOutput(stderr)
	workspace := global.String("workspace-root", "", "workspace root (defaults to the current repository)")
	configPath := global.String("config", "", "TOML configuration path")
	showVersion := global.Bool("version", false, "print the version")
	global.Usage = func() {
		fmt.Fprintln(stderr, "Usage: gemini-harness [--workspace-root DIR] [--config FILE] [--version] <command> [flags]")
		fmt.Fprintln(stderr, "Commands: start install install-system hub teamboard quarantine audit-stats client stdio serve doctor auth init desktop bench update version")
		global.PrintDefaults()
	}
	if err := global.Parse(args); err != nil {
		return flagError(err)
	}
	if *showVersion {
		fmt.Fprintln(stdout, info.FormattedVersion())
		return 0, nil
	}
	if global.NArg() == 0 {
		global.Usage()
		return 2, nil
	}
	command, rest := global.Arg(0), global.Args()[1:]
	if *configPath != "" {
		path, err := filepath.Abs(*configPath)
		if err != nil {
			return 2, err
		}
		*configPath = path
	}

	switch command {
	case "install", "start":
		return runOps(workspace, configPath, global.Args(), stdout, stderr)
	case "hub":
		return runHub(ctx, rest, stdout, stderr)
	case "teamboard":
		return runTeamBoard(ctx, *workspace, rest, stdout, stderr)
	case "quarantine":
		return runQuarantine(*workspace, *configPath, rest, stdout, stderr)
	case "audit-stats":
		return runAuditStats(*workspace, *configPath, rest, stdout, stderr)
	case "client":
		return runClient(ctx, *workspace, rest, stdout, stderr)
	case "stdio":
		return runStdio(ctx, *workspace, *configPath, rest, stdout, stderr)
	case "install-system":
		return runInstallSystem(rest, stdout, stderr)
	case "bench":
		return bench.Run(ctx, rest, stdout, stderr), nil
	case "update":
		return runUpdate(ctx, rest, stdout, stderr)
	case "version":
		return runVersion(rest, info, stdout)
	case "help":
		global.Usage()
		return 0, nil
	default:
		return runWorkspaceCommand(ctx, command, rest, *workspace, *configPath, info, stdout, stderr)
	}
}

func runOps(workspace, configPath *string, rawArgs []string, stdout, stderr io.Writer) (int, error) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	self, err := os.Executable()
	if err != nil {
		return 1, fmt.Errorf("locate the running executable: %w", err)
	}
	return ops.Run(ops.Options{WorkspaceRoot: *workspace, ConfigPath: *configPath, Self: self}, rawArgs, signals, stdout, stderr)
}

func runHub(ctx context.Context, rest []string, stdout, stderr io.Writer) (int, error) {
	if len(rest) > 0 && (rest[0] == "add-user" || rest[0] == "rotate-token" || rest[0] == "revoke-user") {
		sub := rest[0]
		flags := flag.NewFlagSet("gemini-harness hub "+sub, flag.ContinueOnError)
		flags.SetOutput(stderr)
		hubCfgPath := flags.String("config", "/etc/gemini-harness/hub.toml", "hub TOML configuration path")
		if err := flags.Parse(rest[1:]); err != nil {
			return flagError(err)
		}
		if flags.NArg() != 1 {
			return 2, fmt.Errorf("usage: gemini-harness hub %s [--config FILE] <username>", sub)
		}
		res, err := hub.ManageUser(*hubCfgPath, sub, flags.Arg(0))
		if err != nil {
			return 1, err
		}
		enc, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return 1, fmt.Errorf("encode hub result: %w", err)
		}
		fmt.Fprintln(stdout, string(enc))
		return 0, nil
	}
	flags := flag.NewFlagSet("gemini-harness hub", flag.ContinueOnError)
	flags.SetOutput(stderr)
	hubCfgPath := flags.String("config", "/etc/gemini-harness/hub.toml", "hub TOML configuration path")
	if err := flags.Parse(rest); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	proxyToken, err := proxyauth.ValidateTrustedProxyToken(os.Getenv(config.EnvPrefix + "TRUSTED_PROXY_TOKEN"))
	if err != nil {
		return 1, fmt.Errorf("%sTRUSTED_PROXY_TOKEN: %w", config.EnvPrefix, err)
	}
	hcfg, err := hub.LoadConfig(*hubCfgPath)
	if err != nil {
		return 1, err
	}
	hcfg.TrustedProxyToken = proxyToken
	srv, err := hub.New(hcfg)
	if err != nil {
		return 1, err
	}
	srv.SetConfigPath(*hubCfgPath)
	fmt.Fprintf(stdout, "Hub listening on %s (socket_dir=%s)\n", hcfg.Listen, hcfg.SocketDir)
	return harness.CommandResult(srv.Serve(ctx))
}

func runInstallSystem(rest []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness install-system", flag.ContinueOnError)
	flags.SetOutput(stderr)
	prefix := flags.String("prefix", "/", "root prefix (default /)")
	listen := flags.String("listen", "127.0.0.1:8765", "hub bind address")
	publicURL := flags.String("public-url", "https://mcp.example.com", "public HTTPS origin")
	allowCSV := flags.String("allow-users", "", "comma-separated Linux usernames allowed to connect")
	dryRun := flags.Bool("dry-run", false, "print planned files without writing")
	if err := flags.Parse(rest); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	self, err := os.Executable()
	if err != nil {
		return 1, fmt.Errorf("locate the running executable: %w", err)
	}
	var allow []string
	for _, u := range strings.Split(*allowCSV, ",") {
		if u = strings.TrimSpace(u); u != "" {
			allow = append(allow, u)
		}
	}
	res, err := hub.InstallSystem(hub.SystemInstallOptions{
		Prefix: *prefix, BinaryPath: self, Listen: *listen, PublicURL: *publicURL, AllowUsers: allow, DryRun: *dryRun,
	})
	if err != nil {
		return 1, err
	}
	for _, f := range res.Files {
		fmt.Fprintln(stdout, f)
	}
	return 0, nil
}

func runUpdate(ctx context.Context, rest []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness update", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, "Usage: gemini-harness update") }
	if err := flags.Parse(rest); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return harness.CommandResult(release.Update(ctx, stdout))
}

func runVersion(rest []string, info BuildInfo, stdout io.Writer) (int, error) {
	if len(rest) != 0 {
		if len(rest) == 1 && isHelp(rest[0]) {
			fmt.Fprintln(stdout, "Usage: gemini-harness version")
			return 0, nil
		}
		return 2, fmt.Errorf("unexpected argument %q", rest[0])
	}
	fmt.Fprintln(stdout, info.FormattedVersion())
	return 0, nil
}

func runWorkspaceCommand(ctx context.Context, command string, rest []string, workspace, configPath string, info BuildInfo, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var apply func(config.Config, string) (int, error)
	switch command {
	case "init":
		overwrite := flags.Bool("overwrite-config", false, "replace the existing config")
		apply = func(cfg config.Config, path string) (int, error) {
			return harness.InitWorkspace(cfg, path, *overwrite, stdout)
		}
	case "serve":
		apply = configureServeCommand(ctx, flags, workspace, info, stdout)
	case "auth":
		flags.Usage = func() { fmt.Fprintln(stderr, "Usage: gemini-harness auth show [--reveal]") }
		if len(rest) == 0 || rest[0] != "show" {
			if len(rest) == 1 && isHelp(rest[0]) {
				flags.Usage()
				return 0, nil
			}
			return 2, errors.New("expected auth show [--reveal]")
		}
		rest = rest[1:]
		reveal := flags.Bool("reveal", false, "print operator secrets")
		apply = func(cfg config.Config, _ string) (int, error) {
			if workspace == "" && configPath == "" && strings.TrimSpace(os.Getenv("GEMINI_HARNESS_WORKSPACE_ROOT")) == "" && !harness.HasCredentials(cfg.WorkspaceRoot) {
				if home, err := os.UserHomeDir(); err == nil && home != "" {
					hostWS := filepath.Join(home, "gemini-workspace")
					if harness.HasCredentials(hostWS) {
						if hostCfg, _, err := config.Load(hostWS, "", os.Getenv); err == nil {
							cfg = hostCfg
						}
					}
				}
			}
			return harness.CommandResult(harness.ShowCredentials(cfg, *reveal, stdout))
		}
	case "doctor":
		public := flags.Bool("public", false, "check the public HTTPS endpoint without sending credentials")
		noDesktop := flags.Bool("no-desktop", false, "skip the desktop availability check")
		checkPi := flags.Bool("pi", false, "run Pi extension and package compatibility pre-flight checks")
		apply = func(cfg config.Config, _ string) (int, error) {
			if *checkPi {
				return harness.DoctorPi(ctx, cfg, stdout)
			}
			return harness.Doctor(ctx, cfg, *public, *noDesktop, stdout)
		}
	case "desktop":
		if len(rest) == 0 || isHelp(rest[0]) {
			fmt.Fprintln(stderr, "Usage: gemini-harness desktop <status|start|stop|restart|launch-browser> [--url URL]")
			if len(rest) == 0 {
				return 2, nil
			}
			return 0, nil
		}
		action := rest[0]
		rest = rest[1:]
		targetURL := flags.String("url", "about:blank", "URL for launch-browser")
		apply = func(cfg config.Config, _ string) (int, error) {
			return harness.DesktopCommand(ctx, cfg, action, *targetURL, stdout)
		}
	default:
		return 2, fmt.Errorf("unknown command %q", command)
	}
	if err := flags.Parse(rest); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	cfg, path, err := config.Load(workspace, configPath, os.Getenv)
	if err != nil {
		return 1, err
	}
	return apply(cfg, path)
}

func configureServeCommand(ctx context.Context, flags *flag.FlagSet, workspaceFlag string, info BuildInfo, stdout io.Writer) func(config.Config, string) (int, error) {
	host := flags.String("host", "", "MCP bind host")
	port := flags.Int("port", 0, "MCP bind port")
	dashboardPort := flags.Int("dashboard-port", -1, "dashboard port on 127.0.0.1 (0 selects a free port)")
	noDesktop := flags.Bool("no-desktop", false, "disable isolated desktop operations")
	noAuth := flags.Bool("no-auth", false, "OAuth-free mode is unsupported by the native gateway")
	logLevel := flags.String("log-level", "info", "startup log level (debug, info, warning, error, critical)")
	readyFD := flags.Int("ready-fd", -1, "inherited pipe descriptor for a startup readiness notification")
	resetJobStop := flags.Bool("reset-job-stop", false, "resume job admission after inspecting stopped or interrupted jobs")
	unixSocket := flags.String("unix-socket", "", "listen for MCP on a confined Unix domain socket instead of TCP")
	trustedProxy := flags.Bool("trusted-proxy", false, "trust X-Harness-Principal from a local hub (requires --unix-socket or "+config.EnvPrefix+"TRUSTED_PROXY_TOKEN; token-only TCP requires a loopback host)")
	return func(cfg config.Config, configFile string) (int, error) {
		if *noAuth {
			return 2, errors.New("--no-auth is unavailable in the native OAuth gateway")
		}
		cfg.UnixSocket = strings.TrimSpace(*unixSocket)
		cfg.TrustedProxy = *trustedProxy
		proxyToken, err := proxyauth.ValidateTrustedProxyToken(cfg.TrustedProxyToken)
		if err != nil {
			return 2, fmt.Errorf("%sTRUSTED_PROXY_TOKEN: %w", config.EnvPrefix, err)
		}
		cfg.TrustedProxyToken = proxyToken
		if cfg.TrustedProxy && cfg.UnixSocket == "" && cfg.TrustedProxyToken == "" {
			return 2, fmt.Errorf("--trusted-proxy requires --unix-socket or %sTRUSTED_PROXY_TOKEN", config.EnvPrefix)
		}
		cliOverrides := make(map[string]config.CLIOverride)
		if workspaceFlag != "" {
			cliOverrides["workspace_root"] = config.CLIOverride{Flag: "--workspace-root", Value: cfg.WorkspaceRoot}
		}
		if *host != "" {
			cfg.Host = *host
			cliOverrides["host"] = config.CLIOverride{Flag: "--host", Value: *host}
		}
		if *port != 0 {
			cfg.Port = *port
			cliOverrides["port"] = config.CLIOverride{Flag: "--port", Value: *port}
		}
		if *dashboardPort != -1 {
			cfg.DashboardPort = *dashboardPort
			cliOverrides["dashboard_port"] = config.CLIOverride{Flag: "--dashboard-port", Value: *dashboardPort}
		}
		if *noDesktop {
			cliOverrides["disable_desktop"] = config.CLIOverride{Flag: "--no-desktop", Value: true}
		}
		if cfg.TrustedProxy && cfg.UnixSocket == "" && !netguard.IsLoopbackHost(cfg.Host) {
			return 2, fmt.Errorf("--trusted-proxy without --unix-socket requires a loopback host (got %q)", cfg.Host)
		}
		if err := cfg.Validate(); err != nil {
			return 2, err
		}
		switch *logLevel {
		case "debug", "info", "warning", "error", "critical":
		default:
			return 2, errors.New("unsupported --log-level")
		}
		ready, err := takeReadinessPipe(*readyFD)
		if err != nil {
			return 2, err
		}
		if ready != nil {
			defer ready.Close()
		}
		return harness.CommandResult(harness.ServeWithOverrides(ctx, cfg, configFile, info.Version, *noDesktop, *resetJobStop, *logLevel, cliOverrides, stdout, ready))
	}
}

func takeReadinessPipe(fd int) (*os.File, error) {
	if fd == -1 {
		return nil, nil
	}
	if fd < 3 || fd > 1<<31-1 {
		return nil, errors.New("--ready-fd must identify an inherited pipe descriptor (3 or higher)")
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		return nil, errors.New("--ready-fd is not an open pipe descriptor")
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "readiness pipe"), nil
}

func isHelp(value string) bool { return value == "-h" || value == "--help" }

func flagError(err error) (int, error) {
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	return 2, nil
}
