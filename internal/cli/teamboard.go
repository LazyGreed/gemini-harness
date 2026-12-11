package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func runTeamBoard(ctx context.Context, workspaceRoot string, rest []string, stdout, stderr io.Writer) (int, error) {
	if len(rest) == 0 || rest[0] == "-h" || rest[0] == "--help" || rest[0] == "help" {
		printTeamBoardUsage(stderr)
		if len(rest) == 0 {
			return 2, nil
		}
		return 0, nil
	}
	sub, args := rest[0], rest[1:]
	switch sub {
	case "serve":
		return runTeamBoardServe(ctx, workspaceRoot, args, stdout, stderr)
	case "profile":
		return runTeamBoardProfile(workspaceRoot, args, stdout, stderr)
	case "member":
		return runTeamBoardMember(workspaceRoot, args, stdout, stderr)
	default:
		printTeamBoardUsage(stderr)
		return 2, fmt.Errorf("unknown teamboard subcommand %q", sub)
	}
}

func printTeamBoardUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: gemini-harness [--workspace-root DIR] teamboard <serve|profile|member> [flags]")
	fmt.Fprintf(w, "  serve   [--listen 127.0.0.1:8767] [--data-dir DIR] [--max-messages %d] [--default-lease-sec %d]\n", teamboard.DefaultMaxMessages, teamboard.DefaultLeaseTTLSec)
	fmt.Fprintln(w, "  profile set <name> --url URL --token TOKEN | list | delete <name>")
	fmt.Fprintln(w, "  member  add <board> <principal> [--label LABEL] [--data-dir DIR] | revoke <board> <target> [--data-dir DIR]")
}

func resolveTeamBoardWorkspace(workspaceRoot string) (string, error) {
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

func runTeamBoardServe(ctx context.Context, workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness teamboard serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", "127.0.0.1:8767", "HTTP listen address for standalone Team Board server")
	dataDir := flags.String("data-dir", "", "optional data directory overriding <workspace>/.harness/private/teamboard")
	maxMessages := flags.Int("max-messages", teamboard.DefaultMaxMessages, "maximum retained messages per board")
	defaultLease := flags.Int("default-lease-sec", teamboard.DefaultLeaseTTLSec, "default claim lease TTL in seconds")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() > 0 {
		return 2, fmt.Errorf("unexpected positional arguments for teamboard serve: %s", strings.Join(flags.Args(), " "))
	}
	root, err := resolveTeamBoardWorkspace(workspaceRoot)
	if err != nil {
		return 1, err
	}
	mgr, err := teamboard.New(root, teamboard.Options{
		DataDir:            strings.TrimSpace(*dataDir),
		MaxMessages:        *maxMessages,
		DefaultLeaseTTLSec: *defaultLease,
	})
	if err != nil {
		return 1, err
	}
	srv := teamboard.NewHTTPServer(mgr, teamboard.ServerConfig{})
	httpSrv := &http.Server{
		Addr:              strings.TrimSpace(*listen),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-sigCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	fmt.Fprintf(stdout, "Team Board listening on http://%s (store: %s)\n", httpSrv.Addr, mgr.StorePath())
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return 1, err
	}
	return 0, nil
}

func runTeamBoardProfile(workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		printTeamBoardUsage(stderr)
		return 2, nil
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printTeamBoardUsage(stderr)
		return 0, nil
	}
	root, err := resolveTeamBoardWorkspace(workspaceRoot)
	if err != nil {
		return 1, err
	}
	store, err := teamboard.NewProfileStore(root)
	if err != nil {
		return 1, err
	}
	switch args[0] {
	case "set":
		flags := flag.NewFlagSet("gemini-harness teamboard profile set", flag.ContinueOnError)
		flags.SetOutput(stderr)
		rawURL := flags.String("url", "", "remote Team Board base URL (HTTPS or loopback HTTP)")
		token := flags.String("token", "", "bearer token for remote Team Board authentication")
		pos, flagArgs := splitPositionalAndFlags(args[1:], 1)
		if err := flags.Parse(flagArgs); err != nil {
			return flagError(err)
		}
		pos = append(pos, flags.Args()...)
		if len(pos) != 1 {
			return 2, errors.New("usage: gemini-harness teamboard profile set <name> --url URL --token TOKEN")
		}
		if err := store.Set(pos[0], *rawURL, *token); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Saved credential profile %q (%s)\n", pos[0], *rawURL)
		return 0, nil
	case "list":
		profiles := store.List()
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"ok": true, "profiles": profiles}); err != nil {
			return 1, err
		}
		return 0, nil
	case "delete":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			printTeamBoardUsage(stderr)
			return 0, nil
		}
		if len(args) != 2 {
			return 2, errors.New("usage: gemini-harness teamboard profile delete <name>")
		}
		if err := store.Delete(args[1]); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Deleted credential profile %q\n", args[1])
		return 0, nil
	default:
		printTeamBoardUsage(stderr)
		return 2, fmt.Errorf("unknown teamboard profile subcommand %q", args[0])
	}
}

func runTeamBoardMember(workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		printTeamBoardUsage(stderr)
		return 2, nil
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printTeamBoardUsage(stderr)
		return 0, nil
	}
	root, err := resolveTeamBoardWorkspace(workspaceRoot)
	if err != nil {
		return 1, err
	}
	switch args[0] {
	case "add":
		flags := flag.NewFlagSet("gemini-harness teamboard member add", flag.ContinueOnError)
		flags.SetOutput(stderr)
		label := flags.String("label", "", "optional human-readable member label")
		dataDir := flags.String("data-dir", "", "optional data directory")
		pos, flagArgs := splitPositionalAndFlags(args[1:], 2)
		if err := flags.Parse(flagArgs); err != nil {
			return flagError(err)
		}
		pos = append(pos, flags.Args()...)
		if len(pos) != 2 {
			return 2, errors.New("usage: gemini-harness teamboard member add <board> <principal> [--label LABEL]")
		}
		mgr, err := teamboard.New(root, teamboard.Options{DataDir: strings.TrimSpace(*dataDir)})
		if err != nil {
			return 1, err
		}
		tokBytes := make([]byte, 32)
		if _, err := rand.Read(tokBytes); err != nil {
			return 1, fmt.Errorf("generate member token: %w", err)
		}
		rawToken := "tb_" + hex.EncodeToString(tokBytes)
		member, err := mgr.AddMemberWithToken(pos[0], pos[1], *label, rawToken)
		if err != nil {
			return 1, err
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{
			"ok":        true,
			"board":     member.Board,
			"principal": member.Principal,
			"label":     member.Label,
			"token":     rawToken,
		}); err != nil {
			return 1, err
		}
		return 0, nil
	case "revoke":
		flags := flag.NewFlagSet("gemini-harness teamboard member revoke", flag.ContinueOnError)
		flags.SetOutput(stderr)
		dataDir := flags.String("data-dir", "", "optional data directory")
		pos, flagArgs := splitPositionalAndFlags(args[1:], 2)
		if err := flags.Parse(flagArgs); err != nil {
			return flagError(err)
		}
		pos = append(pos, flags.Args()...)
		if len(pos) != 2 {
			return 2, errors.New("usage: gemini-harness teamboard member revoke <board> <target>")
		}
		mgr, err := teamboard.New(root, teamboard.Options{DataDir: strings.TrimSpace(*dataDir)})
		if err != nil {
			return 1, err
		}
		if err := mgr.RevokeMember(pos[0], pos[1]); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Revoked %q from board %q\n", pos[1], pos[0])
		return 0, nil
	default:
		printTeamBoardUsage(stderr)
		return 2, fmt.Errorf("unknown teamboard member subcommand %q", args[0])
	}
}

func splitPositionalAndFlags(raw []string, maxLeadingPos int) (pos []string, flagArgs []string) {
	i := 0
	for i < len(raw) && len(pos) < maxLeadingPos && !strings.HasPrefix(raw[i], "-") {
		pos = append(pos, raw[i])
		i++
	}
	return pos, raw[i:]
}
