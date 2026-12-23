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
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/teamboard"
	teamboardui "github.com/LazyGreed/gemini-harness/internal/teamboard/ui"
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
	case "ui":
		return runTeamBoardUI(ctx, workspaceRoot, args, stdout, stderr)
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
	fmt.Fprintln(w, "Usage: gemini-harness [--workspace-root DIR] teamboard <serve|ui|profile|member> [flags]")
	fmt.Fprintf(w, "  serve   [--listen 127.0.0.1:8767] [--ui-listen 127.0.0.1:8768] [--ui-allow-non-loopback --ui-auth-token TOKEN] [--data-dir DIR] [--max-messages %d] [--default-lease-sec %d]\n", teamboard.DefaultMaxMessages, teamboard.DefaultLeaseTTLSec)
	fmt.Fprintln(w, "  ui      [--listen 127.0.0.1:8768] [--allow-non-loopback --auth-token TOKEN] [--profile NAME] [--board NAME] [--profiles-file PATH] [--writable] [--handle Human] [--poll-sec 3]")
	fmt.Fprintln(w, "  profile set <name> --url URL --token TOKEN [--board BOARD] [--role viewer|human] [--profiles-file PATH] | list [--profiles-file PATH] | delete <name> [--profiles-file PATH]")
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
	listen := flags.String("listen", "127.0.0.1:8767", "HTTP listen address for standalone Team Board API server")
	uiListen := flags.String("ui-listen", "", "optional separate loopback HTTP listen address for Team Board dashboard UI (e.g. 127.0.0.1:8768)")
	uiAllowNonLoopback := flags.Bool("ui-allow-non-loopback", false, "allow binding --ui-listen to a non-loopback interface (requires --ui-auth-token or TEAMBOARD_UI_AUTH_TOKEN)")
	uiAuthToken := flags.String("ui-auth-token", "", "operator auth token required for --ui-allow-non-loopback (or set TEAMBOARD_UI_AUTH_TOKEN)")
	dataDir := flags.String("data-dir", "", "optional data directory overriding <workspace>/.harness/private/teamboard")
	maxMessages := flags.Int("max-messages", teamboard.DefaultMaxMessages, "maximum retained messages per board")
	defaultLease := flags.Int("default-lease-sec", teamboard.DefaultLeaseTTLSec, "default claim lease TTL in seconds")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() > 0 {
		return 2, fmt.Errorf("unexpected positional arguments for teamboard serve: %s", strings.Join(flags.Args(), " "))
	}

	uiAddr := strings.TrimSpace(*uiListen)
	if uiAddr != "" && !*uiAllowNonLoopback && !teamboardui.IsLoopbackAddr(uiAddr) {
		return 2, fmt.Errorf("--ui-listen %q must be a loopback address (or pass --ui-allow-non-loopback)", uiAddr)
	}
	resolvedUIAuthToken := strings.TrimSpace(*uiAuthToken)
	if resolvedUIAuthToken == "" {
		resolvedUIAuthToken = strings.TrimSpace(os.Getenv("TEAMBOARD_UI_AUTH_TOKEN"))
	}
	if uiAddr != "" && *uiAllowNonLoopback && resolvedUIAuthToken == "" {
		return 2, errors.New("--ui-allow-non-loopback requires --ui-auth-token or TEAMBOARD_UI_AUTH_TOKEN")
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

	apiLn, err := net.Listen("tcp", strings.TrimSpace(*listen))
	if err != nil {
		return 1, fmt.Errorf("listen %s: %w", strings.TrimSpace(*listen), err)
	}
	defer func() { _ = apiLn.Close() }()

	srv := teamboard.NewHTTPServer(mgr, teamboard.ServerConfig{})
	httpSrv := &http.Server{
		Addr:              apiLn.Addr().String(),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	var uiLn net.Listener
	var uiHTTPSrv *http.Server
	if uiAddr != "" {
		uiLn, err = net.Listen("tcp", uiAddr)
		if err != nil {
			return 1, fmt.Errorf("listen ui %s: %w", uiAddr, err)
		}
		defer func() { _ = uiLn.Close() }()

		uiHandler, err := teamboardui.NewLocalServer(mgr, teamboardui.ServerOptions{
			Host:             uiLn.Addr().String(),
			AllowNonLoopback: *uiAllowNonLoopback,
			AuthToken:        resolvedUIAuthToken,
		})
		if err != nil {
			return 1, err
		}
		uiHTTPSrv = &http.Server{
			Addr:              uiLn.Addr().String(),
			Handler:           uiHandler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
	}

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-sigCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		if uiHTTPSrv != nil {
			_ = uiHTTPSrv.Shutdown(shutdownCtx)
		}
	}()

	errCh := make(chan error, 2)
	fmt.Fprintf(stdout, "Team Board API listening on http://%s (store: %s)\n", httpSrv.Addr, mgr.StorePath())
	if uiHTTPSrv != nil {
		fmt.Fprintf(stdout, "Team Board UI listening on http://%s (mode: local)\n", uiHTTPSrv.Addr)
		go func() {
			if err := uiHTTPSrv.Serve(uiLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("ui server: %w", err)
				stop()
				return
			}
			errCh <- nil
		}()
	}

	apiErr := httpSrv.Serve(apiLn)
	if apiErr != nil && !errors.Is(apiErr, http.ErrServerClosed) {
		return 1, apiErr
	}
	if uiHTTPSrv != nil {
		if uiErr := <-errCh; uiErr != nil {
			return 1, uiErr
		}
	}
	return 0, nil
}

func openProfileStore(workspaceRoot, profilesFile string) (*teamboard.ProfileStore, error) {
	if p := strings.TrimSpace(profilesFile); p != "" {
		return teamboard.NewProfileStoreAt(p)
	}
	root, err := resolveTeamBoardWorkspace(workspaceRoot)
	if err != nil {
		return nil, err
	}
	return teamboard.NewProfileStore(root)
}

func runTeamBoardUI(ctx context.Context, workspaceRoot string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness teamboard ui", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", "127.0.0.1:8768", "loopback HTTP listen address for standalone remote Team Board viewer")
	profile := flags.String("profile", "", "default credential profile name")
	board := flags.String("board", "", "default board name overriding profile board")
	profilesFile := flags.String("profiles-file", "", "optional isolated profiles JSON path (e.g. ~/.config/gemini-harness/human-profiles.json)")
	writable := flags.Bool("writable", false, "enable chat composer even for viewer profiles (profiles with --role human enable composer automatically)")
	handle := flags.String("handle", "Human", "default display handle when posting from remote human profile")
	pollSec := flags.Int("poll-sec", 3, "remote refresh/long-poll interval in seconds")
	allowNonLoopback := flags.Bool("allow-non-loopback", false, "allow binding --listen to a non-loopback interface (requires --auth-token or TEAMBOARD_UI_AUTH_TOKEN)")
	authToken := flags.String("auth-token", "", "auth token required for --allow-non-loopback (or set TEAMBOARD_UI_AUTH_TOKEN)")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() > 0 {
		return 2, fmt.Errorf("unexpected positional arguments for teamboard ui: %s", strings.Join(flags.Args(), " "))
	}

	addr := strings.TrimSpace(*listen)
	if !*allowNonLoopback && !teamboardui.IsLoopbackAddr(addr) {
		return 2, fmt.Errorf("--listen %q must be a loopback address (or pass --allow-non-loopback)", addr)
	}
	resolvedAuthToken := strings.TrimSpace(*authToken)
	if resolvedAuthToken == "" {
		resolvedAuthToken = strings.TrimSpace(os.Getenv("TEAMBOARD_UI_AUTH_TOKEN"))
	}
	if *allowNonLoopback && resolvedAuthToken == "" {
		return 2, errors.New("--allow-non-loopback requires --auth-token or TEAMBOARD_UI_AUTH_TOKEN")
	}
	if *pollSec < 1 {
		return 2, errors.New("--poll-sec must be >= 1")
	}

	store, err := openProfileStore(workspaceRoot, *profilesFile)
	if err != nil {
		return 1, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return 1, fmt.Errorf("listen %s: %w", addr, err)
	}
	defer func() { _ = ln.Close() }()

	uiHandler, err := teamboardui.NewRemoteServer(store, teamboardui.RemoteOptions{
		DefaultProfile: strings.TrimSpace(*profile),
		DefaultBoard:   strings.TrimSpace(*board),
		HumanHandle:    strings.TrimSpace(*handle),
		Writable:       *writable,
		PollInterval:   time.Duration(*pollSec) * time.Second,
	}, teamboardui.ServerOptions{
		Host:             ln.Addr().String(),
		AllowNonLoopback: *allowNonLoopback,
		AuthToken:        resolvedAuthToken,
	})
	if err != nil {
		return 1, err
	}

	httpSrv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           uiHandler,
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

	fmt.Fprintf(stdout, "Team Board UI listening on http://%s (mode: remote, profiles: %s)\n", httpSrv.Addr, store.FilePath())
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
	switch args[0] {
	case "set":
		flags := flag.NewFlagSet("gemini-harness teamboard profile set", flag.ContinueOnError)
		flags.SetOutput(stderr)
		rawURL := flags.String("url", "", "remote Team Board base URL (HTTPS or loopback HTTP)")
		token := flags.String("token", "", "bearer token for remote Team Board authentication")
		board := flags.String("board", "", "optional default board name for this profile")
		role := flags.String("role", "", "optional UI profile role: viewer (read-only) or human (enables composer)")
		profilesFile := flags.String("profiles-file", "", "optional isolated profiles JSON path")
		pos, flagArgs := splitPositionalAndFlags(args[1:], 1)
		if err := flags.Parse(flagArgs); err != nil {
			return flagError(err)
		}
		pos = append(pos, flags.Args()...)
		if len(pos) != 1 {
			return 2, errors.New("usage: gemini-harness teamboard profile set <name> --url URL --token TOKEN [--board BOARD] [--role viewer|human] [--profiles-file PATH]")
		}
		store, err := openProfileStore(workspaceRoot, *profilesFile)
		if err != nil {
			return 1, err
		}
		if err := store.SetFull(pos[0], *rawURL, *token, *board, *role); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Saved credential profile %q (%s)\n", pos[0], *rawURL)
		return 0, nil
	case "list":
		flags := flag.NewFlagSet("gemini-harness teamboard profile list", flag.ContinueOnError)
		flags.SetOutput(stderr)
		profilesFile := flags.String("profiles-file", "", "optional isolated profiles JSON path")
		if err := flags.Parse(args[1:]); err != nil {
			return flagError(err)
		}
		store, err := openProfileStore(workspaceRoot, *profilesFile)
		if err != nil {
			return 1, err
		}
		profiles := store.List()
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"ok": true, "profiles": profiles}); err != nil {
			return 1, err
		}
		return 0, nil
	case "delete":
		flags := flag.NewFlagSet("gemini-harness teamboard profile delete", flag.ContinueOnError)
		flags.SetOutput(stderr)
		profilesFile := flags.String("profiles-file", "", "optional isolated profiles JSON path")
		pos, flagArgs := splitPositionalAndFlags(args[1:], 1)
		if err := flags.Parse(flagArgs); err != nil {
			return flagError(err)
		}
		pos = append(pos, flags.Args()...)
		if len(pos) != 1 {
			return 2, errors.New("usage: gemini-harness teamboard profile delete <name> [--profiles-file PATH]")
		}
		store, err := openProfileStore(workspaceRoot, *profilesFile)
		if err != nil {
			return 1, err
		}
		if err := store.Delete(pos[0]); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Deleted credential profile %q\n", pos[0])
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
