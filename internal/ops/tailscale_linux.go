//go:build linux

package ops

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

// IsFakeIP reports whether ip falls inside the RFC 2544 benchmark/proxy FakeIP range (198.18.0.0/15).
func IsFakeIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)
}

// FilterFakeIPs strips RFC 2544 FakeIP addresses (198.18.0.0/15) from resolved candidates.
func FilterFakeIPs(ips []net.IP) []net.IP {
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if ip == nil || IsFakeIP(ip) {
			continue
		}
		out = append(out, ip)
	}
	return out
}

// ResolveDoH queries a DNS-over-HTTPS JSON endpoint (RFC 8484 / JSON API) for A records
// and filters out FakeIP addresses.
func ResolveDoH(ctx context.Context, endpoint, host string, client *http.Client) ([]net.IP, error) {
	if strings.TrimSpace(host) == "" {
		return nil, errors.New("host is required")
	}
	if strings.TrimSpace(endpoint) == "" {
		endpoint = "https://cloudflare-dns.com/dns-query"
	}
	const maxDoHBodyBytes = 64 << 10
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse DoH endpoint: %w", err)
	}
	isLoopback := netguard.IsLoopbackHost(u.Host)
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback) {
		return nil, fmt.Errorf("DoH endpoint must use https (got %q)", u.Scheme)
	}
	if !isLoopback {
		if err := netguard.ValidateFetchURL(ctx, u); err != nil {
			return nil, fmt.Errorf("validate DoH endpoint: %w", err)
		}
	}
	var httpClient http.Client
	if client == nil {
		httpClient = *netguard.NewSafeHTTPClient(5*time.Second, 5*time.Second)
	} else {
		httpClient = *client
		if httpClient.Transport == nil {
			httpClient.Transport = netguard.NewSafeHTTPTransport(5 * time.Second)
		}
	}
	origCheckRedirect := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("DoH too many redirects")
		}
		redirLoopback := netguard.IsLoopbackHost(req.URL.Host)
		if req.URL.Scheme != "https" && !(req.URL.Scheme == "http" && redirLoopback) {
			return fmt.Errorf("DoH redirect must use https (got %q)", req.URL.Scheme)
		}
		if !redirLoopback {
			if err := netguard.ValidateFetchURL(req.Context(), req.URL); err != nil {
				return fmt.Errorf("validate DoH redirect: %w", err)
			}
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}
		return nil
	}
	q := u.Query()
	q.Set("name", host)
	q.Set("type", "A")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH status %d", resp.StatusCode)
	}
	var parsed struct {
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDoHBodyBytes)).Decode(&parsed); err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(parsed.Answer))
	for _, ans := range parsed.Answer {
		if ans.Type == 1 {
			if ip := net.ParseIP(strings.TrimSpace(ans.Data)); ip != nil {
				ips = append(ips, ip)
			}
		}
	}
	return FilterFakeIPs(ips), nil
}

// PrewarmFunnelTLS performs a bounded TLS handshake against hostPort to trigger
// on-demand certificate provisioning for Tailscale Funnel endpoints.
func PrewarmFunnelTLS(ctx context.Context, hostPort, serverName string) error {
	if strings.TrimSpace(hostPort) == "" {
		return errors.New("hostPort is required")
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config: &tls.Config{
			ServerName: serverName,
			MinVersion: tls.VersionTLS12,
		},
	}
	conn, err := dialer.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		return err
	}
	return conn.Close()
}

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
