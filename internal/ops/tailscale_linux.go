//go:build linux

package ops

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

func (ws workspace) mcpPort() int {
	cfgPath := ws.config
	if cfgPath == "" {
		cfgPath = filepath.Join(ws.runtime, "config.toml")
	}
	var parsed struct {
		Port int `toml:"port"`
	}
	if _, err := toml.DecodeFile(cfgPath, &parsed); err == nil && parsed.Port > 0 {
		return parsed.Port
	}
	return 8765
}

func (ws workspace) tailscaleTunnel(funnel bool, notices chan<- string) (service, error) {
	binary, err := exec.LookPath("tailscale")
	if err != nil {
		return service{}, fmt.Errorf("make tailscale available on PATH or use --local-only: %w", err)
	}
	port := ws.mcpPort()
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
	cmd.WaitDelay = shutdownGrace
	return service{
		name: "tailscale " + subcmd,
		cmd:  cmd,
		hint: fmt.Sprintf("verify tailscale is logged in and %s is enabled on your tailnet", strings.ToLower(label)),
		beforeStart: func() {
			if notices != nil {
				select {
				case notices <- fmt.Sprintf("%s starting -> %s", label, target):
				default:
				}
			}
		},
	}, nil
}
