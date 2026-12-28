package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/LazyGreed/gemini-harness/internal/audit"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

type quarantineListOutput struct {
	Store string                   `json:"store"`
	Count int                      `json:"count"`
	Pins  []quarantine.ContractPin `json:"pins"`
}

type quarantineApproveAllOutput struct {
	Store         string                  `json:"store"`
	Kind          quarantine.ContractKind `json:"kind,omitempty"`
	ApprovedCount int                     `json:"approved_count"`
}

type quarantineCoactivationOutput struct {
	AuditLog string `json:"audit_log"`
	audit.CoactivationSummary
}

func runQuarantine(workspaceRoot, configPath string, rest []string, stdout, stderr io.Writer) (int, error) {
	if len(rest) == 0 || isHelp(rest[0]) || rest[0] == "help" {
		printQuarantineUsage(stderr)
		if len(rest) == 0 {
			return 2, nil
		}
		return 0, nil
	}
	sub, args := rest[0], rest[1:]
	switch sub {
	case "list":
		return runQuarantineList(workspaceRoot, configPath, args, stdout, stderr)
	case "diff":
		return runQuarantineDiff(workspaceRoot, configPath, args, stdout, stderr)
	case "approve":
		return runQuarantineApprove(workspaceRoot, configPath, args, stdout, stderr)
	case "coactivation":
		return runQuarantineCoactivation(workspaceRoot, configPath, args, stdout, stderr)
	default:
		printQuarantineUsage(stderr)
		return 2, fmt.Errorf("unknown quarantine subcommand %q", sub)
	}
}

func printQuarantineUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: gemini-harness [--workspace-root DIR] [--config FILE] quarantine <list|diff|approve|coactivation> [flags]")
	fmt.Fprintln(w, "  list         [--kind pi_tool|pi_command|skill] [--all] [--json] [--store PATH]")
	fmt.Fprintln(w, "  diff         [--json] [--store PATH] (--kind KIND --key KEY | <kind> <key>)")
	fmt.Fprintln(w, "  approve      [--json] [--store PATH] (--kind KIND --key KEY | <kind> <key> | --all [--kind KIND])")
	fmt.Fprintln(w, "  coactivation [--json] [--audit-log PATH]")
}

func resolveQuarantineStorePath(workspaceRoot, configPath, storeFlag string, allowHomeFallback bool) (string, error) {
	if p := strings.TrimSpace(storeFlag); p != "" {
		return filepath.Abs(p)
	}
	cfg, _, err := config.Load(workspaceRoot, configPath, os.Getenv)
	if err != nil {
		return "", fmt.Errorf("resolve workspace config: %w", err)
	}
	storePath := filepath.Join(cfg.WorkspaceRoot, ".harness", "private", "contract-pins.json")
	if allowHomeFallback && workspaceRoot == "" && configPath == "" && strings.TrimSpace(os.Getenv("GEMINI_HARNESS_WORKSPACE_ROOT")) == "" {
		if _, statErr := os.Stat(storePath); errors.Is(statErr, os.ErrNotExist) {
			if home, homeErr := os.UserHomeDir(); homeErr == nil && home != "" {
				hostStore := filepath.Join(home, "gemini-workspace", ".harness", "private", "contract-pins.json")
				if info, err := os.Stat(hostStore); err == nil && info.Mode().IsRegular() {
					return hostStore, nil
				}
			}
		}
	}
	return storePath, nil
}

func runQuarantineList(workspaceRoot, configPath string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness quarantine list", flag.ContinueOnError)
	flags.SetOutput(stderr)
	kindFlag := flags.String("kind", "", "filter by contract kind (pi_tool, pi_command, skill)")
	showAll := flags.Bool("all", false, "include approved contracts in addition to quarantined ones")
	asJSON := flags.Bool("json", false, "output JSON")
	storeFlag := flags.String("store", "", "optional pin store path overriding <workspace>/.harness/private/contract-pins.json")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	kind, err := parseOptionalContractKind(*kindFlag)
	if err != nil {
		return 2, err
	}

	storePath, err := resolveQuarantineStorePath(workspaceRoot, configPath, *storeFlag, true)
	if err != nil {
		return 1, err
	}
	store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
	if err != nil {
		return 1, err
	}

	pins := store.List(kind, !*showAll)
	if *asJSON {
		return writeQuarantineJSON(stdout, quarantineListOutput{
			Store: storePath,
			Count: len(pins),
			Pins:  pins,
		})
	}

	if len(pins) == 0 {
		if *showAll {
			fmt.Fprintln(stdout, "No pinned contracts found.")
		} else {
			fmt.Fprintln(stdout, "No quarantined contracts found.")
		}
		return 0, nil
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tKEY\tSTATE\tSOURCE\tAPPROVED\tCURRENT")
	for _, pin := range pins {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			pin.Kind,
			pin.Key,
			pin.State,
			valueOrDash(pin.Source),
			shortHash(pin.ApprovedHash),
			shortHash(pin.CurrentHash),
		)
	}
	if err := tw.Flush(); err != nil {
		return 1, fmt.Errorf("flush quarantine list output: %w", err)
	}
	return 0, nil
}

func runQuarantineDiff(workspaceRoot, configPath string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness quarantine diff", flag.ContinueOnError)
	flags.SetOutput(stderr)
	kindFlag := flags.String("kind", "", "contract kind (pi_tool, pi_command, skill)")
	keyFlag := flags.String("key", "", "contract key")
	asJSON := flags.Bool("json", false, "output JSON")
	storeFlag := flags.String("store", "", "optional pin store path overriding <workspace>/.harness/private/contract-pins.json")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}

	kind, key, err := resolveKindAndKey(*kindFlag, *keyFlag, flags.Args())
	if err != nil {
		return 2, err
	}

	storePath, err := resolveQuarantineStorePath(workspaceRoot, configPath, *storeFlag, true)
	if err != nil {
		return 1, err
	}
	store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
	if err != nil {
		return 1, err
	}

	diff, err := store.Diff(kind, key)
	if err != nil {
		return 1, err
	}

	if *asJSON {
		return writeQuarantineJSON(stdout, diff)
	}

	fmt.Fprintf(stdout, "Contract: %s/%s\n", diff.Kind, diff.Key)
	fmt.Fprintf(stdout, "State:    %s\n", diff.State)
	fmt.Fprintf(stdout, "Approved: %s\n", shortHash(diff.ApprovedHash))
	fmt.Fprintf(stdout, "Current:  %s\n", shortHash(diff.CurrentHash))
	if len(diff.FieldChanges) == 0 {
		fmt.Fprintln(stdout, "No field differences.")
		return 0, nil
	}
	for _, fc := range diff.FieldChanges {
		fmt.Fprintf(stdout, "\n--- %s (approved)\n", fc.Field)
		fmt.Fprintf(stdout, "+++ %s (current)\n", fc.Field)
		if fc.Diff != "" {
			fmt.Fprintln(stdout, fc.Diff)
		}
	}
	return 0, nil
}

func runQuarantineApprove(workspaceRoot, configPath string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness quarantine approve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	kindFlag := flags.String("kind", "", "contract kind (pi_tool, pi_command, skill)")
	keyFlag := flags.String("key", "", "contract key")
	approveAll := flags.Bool("all", false, "approve all pending or changed contracts (optionally filtered by --kind)")
	asJSON := flags.Bool("json", false, "output JSON")
	storeFlag := flags.String("store", "", "optional pin store path overriding <workspace>/.harness/private/contract-pins.json")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}

	if *approveAll {
		if strings.TrimSpace(*keyFlag) != "" || flags.NArg() != 0 {
			return 2, errors.New("--all cannot be combined with --key or positional arguments")
		}
		kind, err := parseOptionalContractKind(*kindFlag)
		if err != nil {
			return 2, err
		}
		storePath, err := resolveQuarantineStorePath(workspaceRoot, configPath, *storeFlag, false)
		if err != nil {
			return 1, err
		}
		store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
		if err != nil {
			return 1, err
		}
		count, err := store.ApproveAll(kind)
		if err != nil {
			return 1, err
		}
		if *asJSON {
			return writeQuarantineJSON(stdout, quarantineApproveAllOutput{
				Store:         storePath,
				Kind:          kind,
				ApprovedCount: count,
			})
		}
		fmt.Fprintf(stdout, "Approved %d contract(s).\n", count)
		return 0, nil
	}

	kind, key, err := resolveKindAndKey(*kindFlag, *keyFlag, flags.Args())
	if err != nil {
		return 2, err
	}

	storePath, err := resolveQuarantineStorePath(workspaceRoot, configPath, *storeFlag, false)
	if err != nil {
		return 1, err
	}
	store, err := quarantine.OpenStore(storePath, quarantine.PolicyAutoBaseline)
	if err != nil {
		return 1, err
	}

	pin, err := store.Approve(kind, key)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return writeQuarantineJSON(stdout, pin)
	}
	fmt.Fprintf(stdout, "Approved %s/%s (state=%s, hash=%s)\n", pin.Kind, pin.Key, pin.State, shortHash(pin.ApprovedHash))
	return 0, nil
}

func resolveQuarantineAuditLogPath(workspaceRoot, configPath, auditLogFlag string) (string, error) {
	if p := strings.TrimSpace(auditLogFlag); p != "" {
		return filepath.Abs(p)
	}
	cfg, _, err := config.Load(workspaceRoot, configPath, os.Getenv)
	if err != nil {
		return "", fmt.Errorf("resolve workspace config: %w", err)
	}
	return audit.NewForConfig(cfg).Path(), nil
}

func runQuarantineCoactivation(workspaceRoot, configPath string, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("gemini-harness quarantine coactivation", flag.ContinueOnError)
	flags.SetOutput(stderr)
	asJSON := flags.Bool("json", false, "output JSON")
	auditLogFlag := flags.String("audit-log", "", "optional audit log path overriding <state_dir>/tool-audit.jsonl")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	auditPath, err := resolveQuarantineAuditLogPath(workspaceRoot, configPath, *auditLogFlag)
	if err != nil {
		return 1, err
	}
	summary, err := audit.SummarizeCoactivationFile(auditPath)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return writeQuarantineJSON(stdout, quarantineCoactivationOutput{
			AuditLog:            auditPath,
			CoactivationSummary: summary,
		})
	}

	fmt.Fprintf(stdout, "Audit log: %s\n", auditPath)
	fmt.Fprintf(stdout, "Entries:   %d (with carrier: %d, malformed skipped: %d, scopes: %d)\n",
		summary.TotalEntries, summary.CarrierEntries, summary.SkippedMalformed, summary.Scopes)
	if len(summary.Carriers) == 0 && len(summary.Pairs) == 0 {
		fmt.Fprintln(stdout, "No carrier co-activation events found.")
		return 0, nil
	}
	if len(summary.Carriers) > 0 {
		fmt.Fprintln(stdout)
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CARRIER\tSCOPES")
		for _, c := range summary.Carriers {
			fmt.Fprintf(tw, "%s\t%d\n", c.Carrier, c.Count)
		}
		if err := tw.Flush(); err != nil {
			return 1, fmt.Errorf("flush quarantine coactivation carriers: %w", err)
		}
	}
	if len(summary.Pairs) > 0 {
		fmt.Fprintln(stdout)
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CARRIER_A\tCARRIER_B\tCOACTIVATIONS")
		for _, p := range summary.Pairs {
			fmt.Fprintf(tw, "%s\t%s\t%d\n", p.CarrierA, p.CarrierB, p.Count)
		}
		if err := tw.Flush(); err != nil {
			return 1, fmt.Errorf("flush quarantine coactivation pairs: %w", err)
		}
	}
	return 0, nil
}

func parseOptionalContractKind(raw string) (quarantine.ContractKind, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	kind := quarantine.ContractKind(trimmed)
	if !kind.Valid() {
		return "", fmt.Errorf("invalid --kind %q (expected pi_tool, pi_command, or skill)", trimmed)
	}
	return kind, nil
}

func resolveKindAndKey(kindFlag, keyFlag string, positional []string) (quarantine.ContractKind, string, error) {
	kRaw := strings.TrimSpace(kindFlag)
	key := strings.TrimSpace(keyFlag)

	switch len(positional) {
	case 0:
	case 1:
		if kRaw != "" && key == "" {
			key = strings.TrimSpace(positional[0])
		} else {
			return "", "", errors.New("expected --kind <kind> --key <key> or positional <kind> <key>")
		}
	case 2:
		if kRaw != "" || key != "" {
			return "", "", errors.New("specify either --kind/--key flags or positional <kind> <key>, not both")
		}
		kRaw = strings.TrimSpace(positional[0])
		key = strings.TrimSpace(positional[1])
	default:
		return "", "", fmt.Errorf("unexpected positional arguments: %s", strings.Join(positional, " "))
	}

	if kRaw == "" {
		return "", "", errors.New("--kind is required (pi_tool, pi_command, or skill)")
	}
	kind := quarantine.ContractKind(kRaw)
	if !kind.Valid() {
		return "", "", fmt.Errorf("invalid contract kind %q (expected pi_tool, pi_command, or skill)", kRaw)
	}
	if key == "" {
		return "", "", errors.New("--key is required")
	}
	return kind, key, nil
}

func writeQuarantineJSON(w io.Writer, value any) (int, error) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return 1, fmt.Errorf("encode quarantine JSON: %w", err)
	}
	fmt.Fprintln(w, string(raw))
	return 0, nil
}

func shortHash(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return "-"
	}
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func valueOrDash(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	return s
}
