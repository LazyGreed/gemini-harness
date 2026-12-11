package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/cli"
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
