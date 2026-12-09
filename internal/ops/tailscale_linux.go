//go:build linux

package ops

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const defaultMCPPort = 8765

func (ws Workspace) mcpPort() (int, error) {
	cfgPath := ws.config
	if cfgPath == "" {
		cfgPath = filepath.Join(ws.runtime, "config.toml")
	}
	var parsed struct {
		Port int `toml:"port"`
	}
	if _, err := toml.DecodeFile(cfgPath, &parsed); err != nil {
		if errors.Is(err, os.ErrNotExist) && ws.config == "" {
			return defaultMCPPort, nil
		}
		return 0, fmt.Errorf("read config %s: %w", cfgPath, err)
	}
	if parsed.Port == 0 {
		return defaultMCPPort, nil
	}
	if parsed.Port < 1 || parsed.Port > 65535 {
		return 0, fmt.Errorf("invalid port %d in %s", parsed.Port, cfgPath)
	}
	return parsed.Port, nil
}

func (ws Workspace) tailscaleTunnel(funnel bool, notices chan<- string) (Service, error) {
	binary, err := exec.LookPath("tailscale")
	if err != nil {
		return Service{}, fmt.Errorf("make tailscale available on PATH or use --local-only: %w", err)
	}
	port, err := ws.mcpPort()
	if err != nil {
		return Service{}, err
	}
	target := "http://127.0.0.1:" + strconv.Itoa(port)
	subcmd := "serve"
	label := "Tailscale Serve"
	if funnel {
		subcmd = "funnel"
		label = "Tailscale Funnel"
	}
	cmd := exec.Command(binary, subcmd, target)
	cmd.Dir = ws.root
	cmd.Stdout = ws.out
	cmd.Stderr = ws.err
	cmd.WaitDelay = ShutdownGrace
	return Service{
		Name:            "tailscale " + subcmd,
		Cmd:             cmd,
		Hint:            fmt.Sprintf("verify tailscale is logged in and %s is enabled on your tailnet", strings.ToLower(label)),
		MustStayRunning: true,
		BeforeStart: func() {
			if notices != nil {
				select {
				case notices <- fmt.Sprintf("%s starting -> %s", label, target):
				default:
				}
			}
		},
	}, nil
}
