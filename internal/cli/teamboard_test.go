package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunTeamBoardServeRejectsNonLoopbackWithoutAuthToken(t *testing.T) {
	t.Setenv("TEAMBOARD_UI_AUTH_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code, err := runTeamBoard(
		context.Background(),
		t.TempDir(),
		[]string{"serve", "--ui-listen", "0.0.0.0:8768", "--ui-allow-non-loopback"},
		&stdout,
		&stderr,
	)
	if code != 2 || err == nil {
		t.Fatalf("expected exit code 2 and error, got code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "--ui-auth-token") {
		t.Fatalf("expected error mentioning --ui-auth-token, got %v", err)
	}
}

func TestRunTeamBoardUIRejectsNonLoopbackWithoutAuthToken(t *testing.T) {
	t.Setenv("TEAMBOARD_UI_AUTH_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code, err := runTeamBoard(
		context.Background(),
		t.TempDir(),
		[]string{"ui", "--listen", "0.0.0.0:8768", "--allow-non-loopback"},
		&stdout,
		&stderr,
	)
	if code != 2 || err == nil {
		t.Fatalf("expected exit code 2 and error, got code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "--auth-token") {
		t.Fatalf("expected error mentioning --auth-token, got %v", err)
	}
}
