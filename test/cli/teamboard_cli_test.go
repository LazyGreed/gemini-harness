package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
	"github.com/LazyGreed/gemini-harness/internal/teamboard"
)

func TestTeamBoardCLIProfileAndMemberLifecycle(t *testing.T) {
	root := t.TempDir()
	info := cli.DefaultBuildInfo()

	// Set credential profile.
	var out, errBuf bytes.Buffer
	code, err := cli.Run(context.Background(), []string{
		"--workspace-root", root,
		"teamboard", "profile", "set", "research-team",
		"--url", "https://board.kosal.dev",
		"--token", "super-secret-token-value",
	}, info, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("profile set failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}

	// List credential profiles must redact raw token.
	out.Reset()
	errBuf.Reset()
	code, err = cli.Run(context.Background(), []string{
		"--workspace-root", root,
		"teamboard", "profile", "list",
	}, info, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("profile list failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}
	if strings.Contains(out.String(), "super-secret-token-value") {
		t.Fatalf("profile list leaked raw token: %s", out.String())
	}
	if !strings.Contains(out.String(), "research-team") {
		t.Fatalf("profile list missing research-team: %s", out.String())
	}

	// Add and revoke board member.
	out.Reset()
	errBuf.Reset()
	code, err = cli.Run(context.Background(), []string{
		"--workspace-root", root,
		"teamboard", "member", "add", "fintech-ocr", "alice@example.com", "--label", "Alice",
	}, info, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("member add failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}
	var added map[string]any
	if err := json.Unmarshal(out.Bytes(), &added); err != nil {
		t.Fatalf("invalid member add json: %v (%s)", err, out.String())
	}
	if tok, _ := added["token"].(string); !strings.HasPrefix(tok, "tb_") {
		t.Fatalf("expected tb_ token, got %+v", added)
	}

	out.Reset()
	errBuf.Reset()
	code, err = cli.Run(context.Background(), []string{
		"--workspace-root", root,
		"teamboard", "member", "revoke", "fintech-ocr", "alice@example.com",
	}, info, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("member revoke failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}
}

func TestTeamBoardCLIHelpAndValidation(t *testing.T) {
	root := t.TempDir()
	info := cli.DefaultBuildInfo()

	// Usage text must match teamboard.DefaultLeaseTTLSec and DefaultMaxMessages.
	var out, errBuf bytes.Buffer
	code, err := cli.Run(context.Background(), []string{"teamboard", "--help"}, info, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("teamboard --help failed: code=%d err=%v", code, err)
	}
	wantTTL := fmt.Sprintf("--default-lease-sec %d", teamboard.DefaultLeaseTTLSec)
	usageText := out.String() + errBuf.String()
	if !strings.Contains(usageText, wantTTL) {
		t.Fatalf("expected usage to include %q, got:\n%s", wantTTL, usageText)
	}

	// Subcommand --help flags must return exit 0.
	for _, argv := range [][]string{
		{"--workspace-root", root, "teamboard", "profile", "--help"},
		{"--workspace-root", root, "teamboard", "member", "--help"},
		{"--workspace-root", root, "teamboard", "profile", "delete", "--help"},
	} {
		out.Reset()
		errBuf.Reset()
		code, err := cli.Run(context.Background(), argv, info, &out, &errBuf)
		if err != nil || code != 0 {
			t.Fatalf("%v: expected code=0 err=nil, got code=%d err=%v stderr=%s", argv, code, err, errBuf.String())
		}
	}

	// Unexpected positional arg to serve must fail with exit 2.
	out.Reset()
	errBuf.Reset()
	code, _ = cli.Run(context.Background(), []string{"--workspace-root", root, "teamboard", "serve", "extra-arg"}, info, &out, &errBuf)
	if code != 2 {
		t.Fatalf("teamboard serve extra-arg: expected exit 2, got %d (stderr=%s)", code, errBuf.String())
	}

	// Non-loopback --ui-listen on serve and --listen on ui must fail with exit 2.
	for _, argv := range [][]string{
		{"--workspace-root", root, "teamboard", "serve", "--ui-listen", "0.0.0.0:8768"},
		{"--workspace-root", root, "teamboard", "ui", "--listen", "0.0.0.0:8768"},
	} {
		out.Reset()
		errBuf.Reset()
		code, _ = cli.Run(context.Background(), argv, info, &out, &errBuf)
		if code != 2 {
			t.Fatalf("%v: expected exit 2, got %d (stderr=%s)", argv, code, errBuf.String())
		}
	}

	// teamboard profile set --board persists default board and appears in list.
	out.Reset()
	errBuf.Reset()
	code, err = cli.Run(context.Background(), []string{
		"--workspace-root", root,
		"teamboard", "profile", "set", "with-board",
		"--url", "https://board.kosal.dev",
		"--token", "tok-secret-123",
		"--board", "ops",
	}, info, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("profile set --board failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	code, err = cli.Run(context.Background(), []string{"--workspace-root", root, "teamboard", "profile", "list"}, info, &out, &errBuf)
	if err != nil || code != 0 || !strings.Contains(out.String(), `"board": "ops"`) {
		t.Fatalf("profile list missing board ops: code=%d err=%v out=%s", code, err, out.String())
	}
}
