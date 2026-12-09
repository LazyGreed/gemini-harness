package routing_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/routing"
)

func TestMachineRegistryPersistenceAndValidation(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state", "machines.json")
	reg, err := routing.NewMachineRegistry(statePath)
	if err != nil {
		t.Fatalf("NewMachineRegistry failed: %v", err)
	}

	localSpec := routing.MachineSpec{
		ID:            "local-dev",
		Label:         "Local Workstation",
		Transport:     routing.TransportLocal,
		WorkspaceRoot: t.TempDir(),
		Tags:          []string{"gpu", "linux"},
		Enabled:       true,
	}
	sshSpec := routing.MachineSpec{
		ID:            "build-box",
		Label:         "Remote Build Box",
		Transport:     routing.TransportSSH,
		Host:          "10.0.0.42",
		User:          "builder",
		Port:          2222,
		WorkspaceRoot: "/srv/workspace",
		Tags:          []string{"ci", "linux"},
		Enabled:       true,
	}
	disabledSpec := routing.MachineSpec{
		ID:        "offline-node",
		Transport: routing.TransportSSH,
		Host:      "10.0.0.99",
		Enabled:   false,
	}

	for _, spec := range []routing.MachineSpec{localSpec, sshSpec, disabledSpec} {
		if err := reg.Register(spec); err != nil {
			t.Fatalf("Register(%q) failed: %v", spec.ID, err)
		}
	}

	// Reload from disk to verify atomic persistence.
	reloaded, err := routing.NewMachineRegistry(statePath)
	if err != nil {
		t.Fatalf("reload NewMachineRegistry failed: %v", err)
	}
	listed := reloaded.List()
	if len(listed) != 3 {
		t.Fatalf("expected 3 persisted machines, got %d", len(listed))
	}
	if listed[0].ID != "build-box" || listed[1].ID != "local-dev" || listed[2].ID != "offline-node" {
		t.Fatalf("unexpected sorted order: %+v", listed)
	}

	got, err := reloaded.Resolve("build-box")
	if err != nil {
		t.Fatalf("Resolve(build-box) failed: %v", err)
	}
	if got.Host != "10.0.0.42" || got.Port != 2222 || got.User != "builder" {
		t.Fatalf("unexpected resolved spec: %+v", got)
	}

	if _, err := reloaded.Resolve("offline-node"); !errors.Is(err, routing.ErrMachineDisabled) {
		t.Fatalf("expected ErrMachineDisabled, got %v", err)
	}
	if _, err := reloaded.Resolve("nonexistent"); !errors.Is(err, routing.ErrMachineNotFound) {
		t.Fatalf("expected ErrMachineNotFound, got %v", err)
	}

	linuxMachines := reloaded.ResolveByTag("linux")
	if len(linuxMachines) != 2 {
		t.Fatalf("expected 2 enabled linux machines, got %d", len(linuxMachines))
	}

	if err := reloaded.Unregister("offline-node"); err != nil {
		t.Fatalf("Unregister failed: %v", err)
	}
	if err := reloaded.Unregister("offline-node"); !errors.Is(err, routing.ErrMachineNotFound) {
		t.Fatalf("expected ErrMachineNotFound on second unregister, got %v", err)
	}

	// Validation rejects option injection and invalid specs.
	badSpecs := []routing.MachineSpec{
		{ID: "", Transport: routing.TransportLocal, Enabled: true},
		{ID: "-bad", Transport: routing.TransportLocal, Enabled: true},
		{ID: "bad/id", Transport: routing.TransportLocal, Enabled: true},
		{ID: "bad-transport", Transport: "telnet", Enabled: true},
		{ID: "ssh-no-host", Transport: routing.TransportSSH, Enabled: true},
		{ID: "ssh-opt-host", Transport: routing.TransportSSH, Host: "-oProxyCommand=evil", Enabled: true},
		{ID: "ssh-opt-user", Transport: routing.TransportSSH, Host: "example.com", User: "-root", Enabled: true},
		{ID: "ssh-bad-port", Transport: routing.TransportSSH, Host: "example.com", Port: 70000, Enabled: true},
	}
	for _, bad := range badSpecs {
		if err := reloaded.Register(bad); !errors.Is(err, routing.ErrInvalidMachine) {
			t.Fatalf("Register(%+v): expected ErrInvalidMachine, got %v", bad, err)
		}
	}
}

func TestMachineExecutorLocalAndCancellation(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(routing.MachineSpec{
		ID:            "local",
		Transport:     routing.TransportLocal,
		WorkspaceRoot: ws,
		Enabled:       true,
	}); err != nil {
		t.Fatal(err)
	}

	exec := routing.NewMachineExecutor(reg)
	res, err := exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local",
		Command:   "/bin/sh",
		Args:      []string{"-c", "pwd && echo $ROUTE_TAG && cat"},
		WorkDir:   "sub",
		Env:       []string{"ROUTE_TAG=neon-ok"},
		Stdin:     "stdin-line\n",
	})
	if err != nil {
		t.Fatalf("local Execute failed: %v", err)
	}
	if res.ExitCode != 0 || res.Transport != routing.TransportLocal {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(res.Stdout, sub) || !strings.Contains(res.Stdout, "neon-ok") || !strings.Contains(res.Stdout, "stdin-line") {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}

	// Non-zero exit code is returned in ExecResult without error.
	res, err = exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local",
		Command:   "/bin/sh",
		Args:      []string{"-c", "echo fail >&2; exit 7"},
	})
	if err != nil {
		t.Fatalf("non-zero exit returned unexpected error: %v", err)
	}
	if res.ExitCode != 7 || !strings.Contains(res.Stderr, "fail") {
		t.Fatalf("unexpected non-zero result: %+v", res)
	}

	// Context timeout cancels command promptly.
	_, err = exec.Execute(context.Background(), routing.ExecRequest{
		MachineID: "local",
		Command:   "/bin/sh",
		Args:      []string{"-c", "sleep 30"},
		Timeout:   150 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestMachineExecutorSSHArgsAndExecution(t *testing.T) {
	spec := routing.MachineSpec{
		ID:            "remote-gpu",
		Transport:     routing.TransportSSH,
		Host:          "gpu.internal",
		User:          "ops",
		Port:          2202,
		WorkspaceRoot: "/work/repo",
		Enabled:       true,
	}
	req := routing.ExecRequest{
		MachineID: "remote-gpu",
		Command:   "go",
		Args:      []string{"test", "./..."},
		WorkDir:   "pkg",
		Env:       []string{"FOO=bar baz"},
	}

	args, err := routing.BuildSSHArgs(spec, req, 7*time.Second)
	if err != nil {
		t.Fatalf("BuildSSHArgs failed: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-o BatchMode=yes",
		"-o ConnectTimeout=7",
		"-T",
		"-p 2202",
		"-- ops@gpu.internal",
		"cd '/work/repo/pkg' && env 'FOO=bar baz' 'go' 'test' './...'",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("SSH args missing %q: %s", want, joined)
		}
	}

	// Execute through a fake ssh binary that echoes its arguments.
	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\"\n"
	if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	reg, err := routing.NewMachineRegistry(filepath.Join(t.TempDir(), "machines.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(spec); err != nil {
		t.Fatal(err)
	}
	exec := routing.NewMachineExecutor(reg,
		routing.WithSSHBinary(fakeSSH),
		routing.WithConnectTimeout(5*time.Second),
	)
	res, err := exec.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("SSH Execute via fake binary failed: %v", err)
	}
	if res.ExitCode != 0 || res.Transport != routing.TransportSSH {
		t.Fatalf("unexpected SSH result: %+v", res)
	}
	if !strings.Contains(res.Stdout, "BatchMode=yes") || !strings.Contains(res.Stdout, "ConnectTimeout=5") || !strings.Contains(res.Stdout, "ops@gpu.internal") {
		t.Fatalf("unexpected fake ssh stdout: %q", res.Stdout)
	}
}
