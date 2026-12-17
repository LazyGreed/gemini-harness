package routing_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func TestMachineExecutorWorkDirConfinement(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	for _, dir := range []string{
		filepath.Join(ws, "sub"),
		filepath.Join(ws, ".harness", "private"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, ".wt", "branch"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	escapeLink := filepath.Join(ws, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}

	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(routing.MachineSpec{
		ID:            "local-ws",
		Transport:     routing.TransportLocal,
		WorkspaceRoot: ws,
		Enabled:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(routing.MachineSpec{
		ID:            "local-harness-root",
		Transport:     routing.TransportLocal,
		WorkspaceRoot: filepath.Join(ws, ".harness", "private"),
		Enabled:       true,
	}); err != nil {
		t.Fatal(err)
	}

	exec := routing.NewMachineExecutor(reg)
	blockedDirs := []string{
		".harness",
		".harness/private",
		".git",
		".git/hooks",
		".wt",
		".wt/branch",
		"../outside",
		outside,
		"escape-link",
	}
	for _, wd := range blockedDirs {
		t.Run("blocked_"+wd, func(t *testing.T) {
			_, err := exec.Execute(context.Background(), routing.ExecRequest{
				MachineID: "local-ws",
				Command:   "/bin/sh",
				Args:      []string{"-c", "pwd"},
				WorkDir:   wd,
			})
			if !errors.Is(err, routing.ErrInvalidMachine) {
				t.Fatalf("Execute(work_dir=%q) err = %v, want ErrInvalidMachine", wd, err)
			}
		})
	}

	// Protected WorkspaceRoot itself must also be rejected.
	if _, err := exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local-harness-root",
		Command:   "/bin/sh",
		Args:      []string{"-c", "pwd"},
	}); !errors.Is(err, routing.ErrInvalidMachine) {
		t.Fatalf("Execute on .harness WorkspaceRoot err = %v, want ErrInvalidMachine", err)
	}

	// Valid relative directory inside workspace succeeds.
	res, err := exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local-ws",
		Command:   "/bin/sh",
		Args:      []string{"-c", "pwd"},
		WorkDir:   "sub",
	})
	if err != nil {
		t.Fatalf("Execute(work_dir=sub) unexpected err: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, filepath.Join(ws, "sub")) {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestMachineExecutorEnvFiltering(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test-secret-openai")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-value")
	t.Setenv("GITHUB_TOKEN", "ghp_secretvalue123")
	t.Setenv("GEMINI_API_KEY", "gemini-secret")
	t.Setenv("MY_APP_PASSWORD", "hunter2")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/fake-ssh-agent.sock")

	ws := t.TempDir()
	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(routing.MachineSpec{
		ID:            "local-env",
		Transport:     routing.TransportLocal,
		WorkspaceRoot: ws,
		Enabled:       true,
	}); err != nil {
		t.Fatal(err)
	}

	exec := routing.NewMachineExecutor(reg)

	// Even with empty req.Env, sensitive host env vars must be stripped.
	res, err := exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local-env",
		Command:   "/usr/bin/env",
	})
	if err != nil {
		t.Fatalf("Execute(/usr/bin/env) failed: %v", err)
	}
	for _, forbidden := range []string{
		"OPENAI_API_KEY=",
		"AWS_SECRET_ACCESS_KEY=",
		"GITHUB_TOKEN=",
		"GEMINI_API_KEY=",
		"MY_APP_PASSWORD=",
		"SSH_AUTH_SOCK=",
	} {
		if strings.Contains(res.Stdout, forbidden) {
			t.Fatalf("sensitive env var %q leaked to local command: %s", forbidden, res.Stdout)
		}
	}
	if !strings.Contains(res.Stdout, "PATH=") {
		t.Fatalf("expected PATH in filtered env, got: %s", res.Stdout)
	}

	// Explicit safe req.Env entries are passed through.
	res, err = exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local-env",
		Command:   "/usr/bin/env",
		Env:       []string{"SAFE_TAG=allowed-value"},
	})
	if err != nil {
		t.Fatalf("Execute with safe env failed: %v", err)
	}
	if !strings.Contains(res.Stdout, "SAFE_TAG=allowed-value") {
		t.Fatalf("expected SAFE_TAG=allowed-value in stdout, got: %s", res.Stdout)
	}

	// Dangerous loader/shell override in req.Env is rejected.
	if _, err := exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local-env",
		Command:   "/usr/bin/env",
		Env:       []string{"LD_PRELOAD=/tmp/evil.so"},
	}); !errors.Is(err, routing.ErrInvalidMachine) {
		t.Fatalf("expected ErrInvalidMachine for LD_PRELOAD override, got %v", err)
	}
}

func TestMachineExecutorAllowNetworkSSH(t *testing.T) {
	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	if err := os.WriteFile(fakeSSH, []byte("#!/bin/sh\necho ssh-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(routing.MachineSpec{
		ID:        "remote-box",
		Transport: routing.TransportSSH,
		Host:      "remote.example",
		User:      "ops",
		Enabled:   true,
	}); err != nil {
		t.Fatal(err)
	}

	blockedExec := routing.NewMachineExecutor(reg,
		routing.WithSSHBinary(fakeSSH),
		routing.WithAllowNetwork(func() bool { return false }),
	)
	if _, err := blockedExec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "remote-box",
		Command:   "uname",
	}); err == nil || !strings.Contains(err.Error(), "allow_network=false") {
		t.Fatalf("expected allow_network=false error, got %v", err)
	}

	allowedExec := routing.NewMachineExecutor(reg,
		routing.WithSSHBinary(fakeSSH),
		routing.WithAllowNetwork(func() bool { return true }),
	)
	res, err := allowedExec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "remote-box",
		Command:   "uname",
	})
	if err != nil {
		t.Fatalf("expected SSH exec to succeed when allow_network=true, got %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ssh-ok") {
		t.Fatalf("unexpected SSH result: %+v", res)
	}
}
