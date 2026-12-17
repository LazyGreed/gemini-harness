package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/clientcfg"
)

func runClient(ctx context.Context, workspaceRoot string, rest []string, stdout, stderr io.Writer) (int, error) {
	if len(rest) == 0 || isHelp(rest[0]) || rest[0] == "help" {
		printClientUsage(stderr)
		if len(rest) == 0 {
			return 2, nil
		}
		return 0, nil
	}
	sub, args := rest[0], rest[1:]
	switch sub {
	case "list":
		return runClientList(args, stdout, stderr)
	case "print":
		return runClientPrint(workspaceRoot, args, stdout, stderr)
	case "setup":
		return runClientSetup(workspaceRoot, args, stdout, stderr)
	case "check":
		return runClientCheck(ctx, workspaceRoot, args, stdout, stderr)
	default:
		printClientUsage(stderr)
		return 2, fmt.Errorf("unknown client subcommand %q", sub)
	}
}

func printClientUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: gemini-harness [--workspace-root DIR] client <list|print|setup|check> [target] [flags]")
	fmt.Fprintln(w, "  list  [--json]")
	fmt.Fprintln(w, "  print <target> [--transport stdio|http] [--scope user|project] [--url URL] [--name NAME] [--binary PATH] [--json]")
	fmt.Fprintln(w, "  setup <target> [--transport stdio|http] [--scope user|project] [--url URL] [--name NAME] [--binary PATH] [--dry-run] [--json]")
	fmt.Fprintln(w, "  check <target> [--scope user|project] [--url URL] [--name NAME] [--json]")
}

// reorderFlagsAndPositional separates a leading positional target argument from
// flags so both `client print claude-code --transport http` and
// `client print --transport http claude-code` parse cleanly.
func parseClientFlags(flags *flag.FlagSet, args []string) (string, error) {
	var flagArgs []string
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagArgs = append(flagArgs, arg)
			if !strings.Contains(arg, "=") {
				name := strings.TrimLeft(arg, "-")
				if f := flags.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flagArgs = append(flagArgs, args[i])
						}
					}
				}
			}
			continue
		}
		positional = append(positional, arg)
	}
	if err := flags.Parse(flagArgs); err != nil {
		return "", err
	}
	positional = append(positional, flags.Args()...)
	if len(positional) == 0 {
		return "", nil
	}
	if len(positional) > 1 {
		return "", fmt.Errorf("unexpected extra argument %q", positional[1])
	}
	return positional[0], nil
}

func resolveClientWorkspaceRoot(workspaceRoot string) (string, error) {
	root := strings.TrimSpace(workspaceRoot)
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
	}
	return filepath.Abs(root)
}

func writeJSONOutput(w io.Writer, value any) (int, error) {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return 1, fmt.Errorf("encode JSON output: %w", err)
	}
	fmt.Fprintln(w, string(encoded))
	return 0, nil
}

func runClientList(args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness client list", flag.ContinueOnError)
	flags.SetOutput(stderr)
	asJSON := flags.Bool("json", false, "output JSON")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	targets := clientcfg.ListTargets()
	if *asJSON {
		return writeJSONOutput(stdout, map[string]any{"clients": targets})
	}
	for _, info := range targets {
		transports := make([]string, len(info.Transports))
		for i, t := range info.Transports {
			transports[i] = string(t)
		}
		scopes := make([]string, len(info.Scopes))
		for i, s := range info.Scopes {
			scopes[i] = string(s)
		}
		fmt.Fprintf(stdout, "%-15s %-28s transports=%-10s scopes=%-12s %s\n",
			info.Target,
			info.DisplayName,
			strings.Join(transports, ","),
			strings.Join(scopes, ","),
			info.Summary,
		)
	}
	return 0, nil
}

func runClientPrint(workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness client print", flag.ContinueOnError)
	flags.SetOutput(stderr)
	transportRaw := flags.String("transport", "", "transport kind (stdio or http)")
	scopeRaw := flags.String("scope", "", "config scope (user or project)")
	endpointURL := flags.String("url", "", "MCP HTTP endpoint URL")
	serverName := flags.String("name", clientcfg.DefaultServerName, "MCP server entry name")
	binaryPath := flags.String("binary", clientcfg.DefaultBinaryName, "gemini-harness executable path for stdio")
	asJSON := flags.Bool("json", false, "output JSON")

	targetRaw, err := parseClientFlags(flags, args)
	if err != nil {
		return flagError(err)
	}
	if targetRaw == "" {
		printClientUsage(stderr)
		return 2, fmt.Errorf("client print requires a <target> argument")
	}
	opts, err := buildRenderOptions(workspaceRoot, targetRaw, *transportRaw, *scopeRaw, *endpointURL, *serverName, *binaryPath)
	if err != nil {
		return 2, err
	}
	res, err := clientcfg.Render(opts)
	if err != nil {
		return 2, err
	}
	if *asJSON {
		return writeJSONOutput(stdout, res)
	}

	fmt.Fprintf(stdout, "Client: %s (%s)\n", res.DisplayName, res.Target)
	fmt.Fprintf(stdout, "Transport: %s | Scope: %s\n", res.Transport, res.Scope)
	if res.ConfigPath != "" {
		fmt.Fprintf(stdout, "Config path: %s\n", res.ConfigPath)
	}
	if res.CLICommand != "" {
		fmt.Fprintf(stdout, "CLI command: %s\n", res.CLICommand)
	}
	fmt.Fprintln(stdout)
	fmt.Fprint(stdout, res.Snippet)
	if !strings.HasSuffix(res.Snippet, "\n") {
		fmt.Fprintln(stdout)
	}
	for _, note := range res.Notes {
		fmt.Fprintf(stdout, "Note: %s\n", note)
	}
	return 0, nil
}

func runClientSetup(workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness client setup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	transportRaw := flags.String("transport", "", "transport kind (stdio or http)")
	scopeRaw := flags.String("scope", "", "config scope (user or project)")
	endpointURL := flags.String("url", "", "MCP HTTP endpoint URL")
	serverName := flags.String("name", clientcfg.DefaultServerName, "MCP server entry name")
	binaryPath := flags.String("binary", clientcfg.DefaultBinaryName, "gemini-harness executable path for stdio")
	dryRun := flags.Bool("dry-run", false, "preview merged config without writing files")
	asJSON := flags.Bool("json", false, "output JSON")

	targetRaw, err := parseClientFlags(flags, args)
	if err != nil {
		return flagError(err)
	}
	if targetRaw == "" {
		printClientUsage(stderr)
		return 2, fmt.Errorf("client setup requires a <target> argument")
	}
	renderOpts, err := buildRenderOptions(workspaceRoot, targetRaw, *transportRaw, *scopeRaw, *endpointURL, *serverName, *binaryPath)
	if err != nil {
		return 2, err
	}
	res, err := clientcfg.Apply(clientcfg.ApplyOptions{
		RenderOptions: renderOpts,
		DryRun:        *dryRun,
	})
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return writeJSONOutput(stdout, res)
	}

	action := "Updated"
	if res.DryRun {
		action = "Dry-run preview for"
	} else if res.Created {
		action = "Created"
	} else if !res.Changed {
		action = "Unchanged"
	}
	fmt.Fprintf(stdout, "%s %s (%s, %s/%s)\n", action, res.ConfigPath, res.Target, res.Transport, res.Scope)
	if res.DryRun {
		fmt.Fprintln(stdout)
		fmt.Fprint(stdout, res.Content)
		if !strings.HasSuffix(res.Content, "\n") {
			fmt.Fprintln(stdout)
		}
	}
	for _, note := range res.Notes {
		fmt.Fprintf(stdout, "Note: %s\n", note)
	}
	return 0, nil
}

func runClientCheck(ctx context.Context, workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness client check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	scopeRaw := flags.String("scope", "", "config scope (user or project)")
	endpointURL := flags.String("url", "", "optional MCP HTTP endpoint URL to probe")
	serverName := flags.String("name", clientcfg.DefaultServerName, "MCP server entry name")
	asJSON := flags.Bool("json", false, "output JSON")

	targetRaw, err := parseClientFlags(flags, args)
	if err != nil {
		return flagError(err)
	}
	if targetRaw == "" {
		printClientUsage(stderr)
		return 2, fmt.Errorf("client check requires a <target> argument")
	}
	target, err := clientcfg.ParseTarget(targetRaw)
	if err != nil {
		return 2, err
	}
	var scope clientcfg.Scope
	if strings.TrimSpace(*scopeRaw) != "" {
		scope, err = clientcfg.ParseScope(*scopeRaw)
		if err != nil {
			return 2, err
		}
	}
	wsRoot, err := resolveClientWorkspaceRoot(workspaceRoot)
	if err != nil {
		return 1, err
	}

	res, err := clientcfg.Check(ctx, clientcfg.CheckOptions{
		Target:        target,
		Scope:         scope,
		ServerName:    *serverName,
		EndpointURL:   *endpointURL,
		WorkspaceRoot: wsRoot,
	})
	if err != nil {
		return 2, err
	}
	if *asJSON {
		code, err := writeJSONOutput(stdout, res)
		if err != nil {
			return code, err
		}
		if !res.OK {
			return 1, nil
		}
		return 0, nil
	}

	fmt.Fprintf(stdout, "Client check: %s (ok=%t)\n", res.Target, res.OK)
	if res.ConfigPath != "" {
		fmt.Fprintf(stdout, "Config path: %s\n", res.ConfigPath)
	}
	for _, item := range res.Checks {
		fmt.Fprintf(stdout, "[%s] %s: %s\n", strings.ToUpper(item.Status), item.Name, item.Detail)
	}
	if !res.OK {
		return 1, nil
	}
	return 0, nil
}

func buildRenderOptions(workspaceRoot, targetRaw, transportRaw, scopeRaw, endpointURL, serverName, binaryPath string) (clientcfg.RenderOptions, error) {
	target, err := clientcfg.ParseTarget(targetRaw)
	if err != nil {
		return clientcfg.RenderOptions{}, err
	}
	var transport clientcfg.TransportKind
	if strings.TrimSpace(transportRaw) != "" {
		transport, err = clientcfg.ParseTransport(transportRaw)
		if err != nil {
			return clientcfg.RenderOptions{}, err
		}
	}
	var scope clientcfg.Scope
	if strings.TrimSpace(scopeRaw) != "" {
		scope, err = clientcfg.ParseScope(scopeRaw)
		if err != nil {
			return clientcfg.RenderOptions{}, err
		}
	}
	wsRoot, err := resolveClientWorkspaceRoot(workspaceRoot)
	if err != nil {
		return clientcfg.RenderOptions{}, err
	}
	return clientcfg.RenderOptions{
		Target:        target,
		Transport:     transport,
		Scope:         scope,
		ServerName:    serverName,
		BinaryPath:    binaryPath,
		EndpointURL:   endpointURL,
		WorkspaceRoot: wsRoot,
	}, nil
}
