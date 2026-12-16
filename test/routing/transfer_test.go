package routing_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func TestTransferFileFailClosedAndLocalVerification(t *testing.T) {
	srcWS := t.TempDir()
	dstWS := t.TempDir()
	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []routing.MachineSpec{
		{ID: "src-local", Transport: routing.TransportLocal, WorkspaceRoot: srcWS, Enabled: true},
		{ID: "dst-local", Transport: routing.TransportLocal, WorkspaceRoot: dstWS, Enabled: true},
	} {
		if err := reg.Register(spec); err != nil {
			t.Fatal(err)
		}
	}

	payload := []byte("verified-transfer-payload\nline-two\n")
	wantSum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(wantSum[:])

	srcFile := filepath.Join(srcWS, "artifacts", "bundle.txt")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	// Fail-closed default: AllowMachineRoute=false must be rejected.
	_, err = routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine: "src-local",
		DestMachine:   "dst-local",
		SourcePath:    "artifacts/bundle.txt",
		DestPath:      "out/bundle.txt",
	})
	if !errors.Is(err, routing.ErrMachineRouteDisabled) {
		t.Fatalf("expected ErrMachineRouteDisabled by default, got %v", err)
	}

	// Policy callback false overrides request AllowMachineRoute=true.
	_, err = routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "src-local",
		DestMachine:       "dst-local",
		SourcePath:        "artifacts/bundle.txt",
		DestPath:          "out/bundle.txt",
		AllowMachineRoute: true,
	}, routing.WithTransferAllowMachineRoute(func() bool { return false }))
	if !errors.Is(err, routing.ErrMachineRouteDisabled) {
		t.Fatalf("expected ErrMachineRouteDisabled when policy denies, got %v", err)
	}

	// Enabled transfer succeeds and verifies SHA-256.
	res, err := routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "src-local",
		DestMachine:       "dst-local",
		SourcePath:        "artifacts/bundle.txt",
		DestPath:          "out/bundle.txt",
		AllowMachineRoute: true,
	})
	if err != nil {
		t.Fatalf("TransferFile failed: %v", err)
	}
	if !res.OK || !res.Verified || res.SHA256 != wantHex || res.BytesTransferred != int64(len(payload)) {
		t.Fatalf("unexpected TransferResult: %+v", res)
	}
	gotData, err := os.ReadFile(filepath.Join(dstWS, "out", "bundle.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotData) != string(payload) {
		t.Fatalf("destination content mismatch: got %q", string(gotData))
	}

	// Overwrite=false refuses to clobber existing destination.
	_, err = routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "src-local",
		DestMachine:       "dst-local",
		SourcePath:        "artifacts/bundle.txt",
		DestPath:          "out/bundle.txt",
		AllowMachineRoute: true,
		Overwrite:         false,
	})
	if !errors.Is(err, routing.ErrTransferInvalid) {
		t.Fatalf("expected ErrTransferInvalid when overwrite=false, got %v", err)
	}

	// MaxBytes cap enforced.
	_, err = routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "src-local",
		DestMachine:       "dst-local",
		SourcePath:        "artifacts/bundle.txt",
		DestPath:          "out/small.txt",
		AllowMachineRoute: true,
		MaxBytes:          8,
	})
	if !errors.Is(err, routing.ErrTransferSizeExceeded) {
		t.Fatalf("expected ErrTransferSizeExceeded, got %v", err)
	}
}

func TestTransferFilePathConfinement(t *testing.T) {
	srcWS := t.TempDir()
	dstWS := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(srcWS, "escape_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "ok.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = reg.Register(routing.MachineSpec{ID: "src", Transport: routing.TransportLocal, WorkspaceRoot: srcWS, Enabled: true})
	_ = reg.Register(routing.MachineSpec{ID: "dst", Transport: routing.TransportLocal, WorkspaceRoot: dstWS, Enabled: true})

	badPaths := []string{
		"../outside.txt",
		"/etc/passwd",
		".harness/private/secret.json",
		".git/config",
		".wt/task/file.txt",
		"escape_link",
	}
	for _, p := range badPaths {
		_, err := routing.TransferFile(context.Background(), reg, routing.TransferRequest{
			SourceMachine:     "src",
			DestMachine:       "dst",
			SourcePath:        p,
			DestPath:          "out.txt",
			AllowMachineRoute: true,
		})
		if !errors.Is(err, routing.ErrTransferInvalid) {
			t.Fatalf("source_path=%q: expected ErrTransferInvalid, got %v", p, err)
		}
	}
	for _, p := range []string{"../escape.txt", "/tmp/evil.txt", ".harness/config.toml", ".git/HEAD"} {
		_, err := routing.TransferFile(context.Background(), reg, routing.TransferRequest{
			SourceMachine:     "src",
			DestMachine:       "dst",
			SourcePath:        "ok.txt",
			DestPath:          p,
			AllowMachineRoute: true,
		})
		if !errors.Is(err, routing.ErrTransferInvalid) {
			t.Fatalf("dest_path=%q: expected ErrTransferInvalid, got %v", p, err)
		}
	}
}

func TestTransferFileSSHBatchModeAndRoundTrip(t *testing.T) {
	localWS := t.TempDir()
	remoteWS := t.TempDir()
	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	sshSpec := routing.MachineSpec{
		ID:            "remote-node",
		Transport:     routing.TransportSSH,
		Host:          "node.internal",
		User:          "dev",
		Port:          2222,
		WorkspaceRoot: remoteWS,
		Enabled:       true,
	}
	_ = reg.Register(routing.MachineSpec{ID: "local-node", Transport: routing.TransportLocal, WorkspaceRoot: localWS, Enabled: true})
	_ = reg.Register(sshSpec)

	// Verify SSH args enforce BatchMode=yes and ConnectTimeout.
	readArgs, err := routing.BuildSSHReadArgs(sshSpec, "data/in.bin", 1024, 5*time.Second)
	if err != nil {
		t.Fatalf("BuildSSHReadArgs failed: %v", err)
	}
	joinedRead := strings.Join(readArgs, " ")
	for _, want := range []string{"-o BatchMode=yes", "-o ConnectTimeout=5", "-p 2222", "-- dev@node.internal"} {
		if !strings.Contains(joinedRead, want) {
			t.Fatalf("BuildSSHReadArgs missing %q: %s", want, joinedRead)
		}
	}

	// Build a mock ssh executable that executes the remote command locally via /bin/sh -c.
	mockSSH := filepath.Join(t.TempDir(), "mock-ssh")
	mockScript := `#!/bin/sh
set -eu
saw_batch=0
while [ $# -gt 0 ]; do
  if [ "$1" = "BatchMode=yes" ]; then saw_batch=1; fi
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
if [ "$saw_batch" -ne 1 ]; then echo "missing BatchMode=yes" >&2; exit 9; fi
shift # target
exec /bin/sh -c "$1"
`
	if err := os.WriteFile(mockSSH, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// allow_network=false blocks SSH transfer.
	if err := os.WriteFile(filepath.Join(localWS, "hello.txt"), []byte("ssh-roundtrip-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "local-node",
		DestMachine:       "remote-node",
		SourcePath:        "hello.txt",
		DestPath:          "synced/hello.txt",
		AllowMachineRoute: true,
	}, routing.WithTransferSSHBinary(mockSSH), routing.WithTransferAllowNetwork(func() bool { return false }))
	if err == nil || !strings.Contains(err.Error(), "allow_network=false") {
		t.Fatalf("expected allow_network=false error, got %v", err)
	}

	// Local -> SSH transfer with SHA-256 verification.
	resPush, err := routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "local-node",
		DestMachine:       "remote-node",
		SourcePath:        "hello.txt",
		DestPath:          "synced/hello.txt",
		AllowMachineRoute: true,
	}, routing.WithTransferSSHBinary(mockSSH))
	if err != nil {
		t.Fatalf("local->ssh transfer failed: %v", err)
	}
	if !resPush.Verified || resPush.DestTransport != routing.TransportSSH {
		t.Fatalf("unexpected push result: %+v", resPush)
	}

	// SSH -> Local transfer back and verify identical SHA-256.
	resPull, err := routing.TransferFile(context.Background(), reg, routing.TransferRequest{
		SourceMachine:     "remote-node",
		DestMachine:       "local-node",
		SourcePath:        "synced/hello.txt",
		DestPath:          "pulled/hello.txt",
		AllowMachineRoute: true,
	}, routing.WithTransferSSHBinary(mockSSH))
	if err != nil {
		t.Fatalf("ssh->local transfer failed: %v", err)
	}
	if !resPull.Verified || resPull.SHA256 != resPush.SHA256 {
		t.Fatalf("pull SHA-256 mismatch: push=%s pull=%s", resPush.SHA256, resPull.SHA256)
	}
}
