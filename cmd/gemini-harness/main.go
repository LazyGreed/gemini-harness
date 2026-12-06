package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/bench"
	"github.com/LazyGreed/gemini-harness/internal/ops"
	"github.com/LazyGreed/gemini-harness/internal/release"
)

func main() {
	if exit, handled := desktopEntrypoint(os.Args[1:]); handled {
		os.Exit(exit)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	if code != 0 {
		os.Exit(code)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	global := flag.NewFlagSet("gemini-harness", flag.ContinueOnError)
	global.SetOutput(stderr)
	workspace := global.String("workspace-root", "", "workspace root (defaults to the current repository)")
	configPath := global.String("config", "", "TOML configuration path")
	showVersion := global.Bool("version", false, "print the version")
	global.Usage = func() {
		fmt.Fprintln(stderr, "Usage: gemini-harness [--workspace-root DIR] [--config FILE] [--version] <command> [flags]")
		fmt.Fprintln(stderr, "Commands: start install serve doctor auth init desktop bench update version")
		global.PrintDefaults()
	}
	if err := global.Parse(args); err != nil {
		return flagError(err)
	}
	if *showVersion {
		fmt.Fprintf(stdout, "gemini-harness v%s\n", release.Version)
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
		signals := make(chan os.Signal, 2)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(signals)
		self, err := os.Executable()
		if err != nil {
			return 1, fmt.Errorf("locate the running executable: %w", err)
		}
		return ops.Run(ops.Options{WorkspaceRoot: *workspace, ConfigPath: *configPath, Self: self}, global.Args(), signals, stdout, stderr)
	case "bench":
		return bench.Run(ctx, rest, stdout, stderr), nil
	case "update":
		flags := flag.NewFlagSet("gemini-harness update", flag.ContinueOnError)
		flags.SetOutput(stderr)
		flags.Usage = func() { fmt.Fprintln(stderr, "Usage: gemini-harness update") }
		if err := flags.Parse(rest); err != nil {
			return flagError(err)
		}
		if flags.NArg() != 0 {
			return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
		}
		return commandResult(release.Update(ctx, stdout))
	case "version":
		if len(rest) != 0 {
			if len(rest) == 1 && isHelp(rest[0]) {
				fmt.Fprintln(stdout, "Usage: gemini-harness version")
				return 0, nil
			}
			return 2, fmt.Errorf("unexpected argument %q", rest[0])
		}
		fmt.Fprintf(stdout, "gemini-harness v%s\n", release.Version)
		return 0, nil
	}

	flags := flag.NewFlagSet("gemini-harness "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var apply func(config, string) (int, error)
	switch command {
	case "init":
		overwrite := flags.Bool("overwrite-config", false, "replace the existing config")
		apply = func(cfg config, path string) (int, error) { return initWorkspace(cfg, path, *overwrite, stdout) }
	case "serve":
		host := flags.String("host", "", "MCP bind host")
		port := flags.Int("port", 0, "MCP bind port")
		dashboardPort := flags.Int("dashboard-port", -1, "dashboard port on 127.0.0.1 (0 selects a free port)")
		noDesktop := flags.Bool("no-desktop", false, "disable isolated desktop operations")
		noAuth := flags.Bool("no-auth", false, "OAuth-free mode is unsupported by the native gateway")
		logLevel := flags.String("log-level", "info", "startup log level (debug, info, warning, error, critical)")
		readyFD := flags.Int("ready-fd", -1, "inherited pipe descriptor for a startup readiness notification")
		resetJobStop := flags.Bool("reset-job-stop", false, "resume job admission after inspecting stopped or interrupted jobs")
		apply = func(cfg config, configFile string) (int, error) {
			if *noAuth {
				return 2, errors.New("--no-auth is unavailable in the native OAuth gateway")
			}
			if *host != "" {
				cfg.Host = *host
			}
			if *port != 0 {
				cfg.Port = *port
			}
			if *dashboardPort != -1 {
				cfg.DashboardPort = *dashboardPort
			}
			if err := cfg.validate(); err != nil {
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
			return commandResult(serve(ctx, cfg, configFile, *noDesktop, *resetJobStop, *logLevel, stdout, ready))
		}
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
		apply = func(cfg config, _ string) (int, error) { return commandResult(showCredentials(cfg, *reveal, stdout)) }
	case "doctor":
		public := flags.Bool("public", false, "check the public HTTPS endpoint without sending credentials")
		noDesktop := flags.Bool("no-desktop", false, "skip the desktop availability check")
		apply = func(cfg config, _ string) (int, error) { return doctor(ctx, cfg, *public, *noDesktop, stdout) }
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
		url := flags.String("url", "about:blank", "URL for launch-browser")
		apply = func(cfg config, _ string) (int, error) { return desktopCommand(ctx, cfg, action, *url, stdout) }
	case "help":
		global.Usage()
		return 0, nil
	default:
		return 2, fmt.Errorf("unknown command %q", command)
	}
	if err := flags.Parse(rest); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	cfg, path, err := loadConfig(*workspace, *configPath, os.Getenv)
	if err != nil {
		return 1, err
	}
	return apply(cfg, path)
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

func commandResult(err error) (int, error) {
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func flagError(err error) (int, error) {
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	return 2, nil
}

func printJSON(out io.Writer, value any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func gatewayHosts(cfg config) []string {
	hosts := []string{"127.0.0.1:*", "localhost:*", "[::1]:*"}
	if cfg.Host != "0.0.0.0" && cfg.Host != "::" {
		hosts = append(hosts, net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port)))
	}
	return hosts
}

func localURL(cfg config) string {
	host := cfg.Host
	switch host {
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, fmt.Sprint(cfg.Port))
}

func displayAction(action string) (string, error) {
	switch action {
	case "status", "start", "stop", "restart":
		return action, nil
	case "launch-browser":
		return strings.ReplaceAll(action, "-", "_"), nil
	default:
		return "", fmt.Errorf("unknown desktop action %q", action)
	}
}
