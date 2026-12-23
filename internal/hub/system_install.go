package hub

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SystemInstallOptions configures `gemini-harness install-system`.
type SystemInstallOptions struct {
	Prefix     string // optional root prefix for testing (default "/")
	BinaryPath string // source binary to install into <Prefix>/usr/local/bin/gemini-harness
	HubGroup   string // default "gemini-harness-hub"
	Listen     string // default "127.0.0.1:8765"
	PublicURL  string // default "https://mcp.example.com"
	AllowUsers []string
	DryRun     bool
}

// SystemInstallResult lists files written (or planned in DryRun).
type SystemInstallResult struct {
	BinaryDest    string
	HubConfigPath string
	HubUnitPath   string
	WorkerUnit    string
	Files         []string
}

// InstallSystem writes the system-wide hub + per-user template systemd units and hub config.
func InstallSystem(opts SystemInstallOptions) (SystemInstallResult, error) {
	prefix := strings.TrimSpace(opts.Prefix)
	if prefix == "" {
		prefix = "/"
	}
	group := strings.TrimSpace(opts.HubGroup)
	if group == "" {
		group = "gemini-harness-hub"
	}
	if !validLinuxUsername(group) || group == "root" {
		return SystemInstallResult{}, fmt.Errorf("invalid hub group %q", group)
	}
	listen := strings.TrimSpace(opts.Listen)
	if listen == "" {
		listen = defaultListen
	}
	publicURL := strings.TrimSpace(opts.PublicURL)
	if publicURL == "" {
		publicURL = "https://mcp.example.com"
	}

	binDest := filepath.Join(prefix, "usr/local/bin/gemini-harness")
	hubCfg := filepath.Join(prefix, "etc/gemini-harness/hub.toml")
	hubUnit := filepath.Join(prefix, "etc/systemd/system/gemini-harness-hub.service")
	workerUnit := filepath.Join(prefix, "etc/systemd/system/gemini-harness@.service")

	res := SystemInstallResult{
		BinaryDest:    binDest,
		HubConfigPath: hubCfg,
		HubUnitPath:   hubUnit,
		WorkerUnit:    workerUnit,
		Files:         []string{hubCfg, hubUnit, workerUnit},
	}
	if opts.BinaryPath != "" {
		res.Files = append([]string{binDest}, res.Files...)
	}
	if opts.DryRun {
		return res, nil
	}

	if opts.BinaryPath != "" {
		if err := copyExecutable(opts.BinaryPath, binDest); err != nil {
			return res, err
		}
	}
	if _, err := os.Stat(hubCfg); os.IsNotExist(err) {
		if err := writeFileMode(hubCfg, renderHubConfig(listen, publicURL, opts.AllowUsers), 0o600); err != nil {
			return res, err
		}
	}
	if err := writeFileMode(hubUnit, renderHubUnit(group), 0o644); err != nil {
		return res, err
	}
	if err := writeFileMode(workerUnit, renderWorkerUnit(group), 0o644); err != nil {
		return res, err
	}
	return res, nil
}

func renderHubConfig(listen, publicURL string, allowUsers []string) string {
	quoted := make([]string, 0, len(allowUsers))
	for _, u := range allowUsers {
		if validLinuxUsername(u) && u != "root" {
			quoted = append(quoted, fmt.Sprintf("%q", u))
		}
	}
	return fmt.Sprintf(`# Gemini Harness multi-user hub configuration
listen = %q
public_url = %q
socket_dir = "/run/gemini-harness"
min_uid = 1000
wake_timeout_sec = 5
allow_users = [%s]
# dashboard_listen = "127.0.0.1:8766"
# dashboard_token = "<strong-random-admin-secret>"
# trusted_proxy_cidrs = ["127.0.0.1/32", "::1/128"]
# trust_cloudflare = false

[tokens]
# "<bearer-token>" = "<linux-username>"
`, listen, publicURL, strings.Join(quoted, ", "))
}

func renderHubUnit(group string) string {
	return fmt.Sprintf(`[Unit]
Description=Gemini Harness Multi-User Admin Hub
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=gemini-harness
Group=%s
RuntimeDirectory=gemini-harness
RuntimeDirectoryMode=0755
ReadWritePaths=/run/gemini-harness
ProtectSystem=strict
PrivateDevices=yes
ExecStart=/usr/local/bin/gemini-harness hub --config /etc/gemini-harness/hub.toml
Restart=always
RestartSec=3
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`, group)
}

func renderWorkerUnit(_ string) string {
	return `[Unit]
Description=Gemini Harness Isolated Worker for %i
After=network.target

[Service]
Type=simple
User=%i
Group=%i
UMask=0077
WorkingDirectory=/home/%i
RuntimeDirectory=gemini-harness/%i
RuntimeDirectoryMode=0700
ProtectSystem=strict
PrivateDevices=yes
ProtectHome=tmpfs
BindPaths=/home/%i
PrivateTmp=yes
NoNewPrivileges=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
Environment="PATH=/home/%i/.local/bin:/home/%i/.cargo/bin:/usr/local/cuda/bin:/opt/cuda/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
ExecStartPre=/bin/mkdir -p -m 700 /home/%i/gemini-workspace
# Workers share the host network namespace for outbound access; keep --no-desktop enabled
# unless per-user network namespace isolation is configured to avoid cross-tenant loopback CDP exposure.
ExecStart=/usr/local/bin/gemini-harness --workspace-root /home/%i/gemini-workspace serve --unix-socket /run/gemini-harness/%i/mcp.sock --trusted-proxy --no-desktop
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
`
}

func writeFileMode(path, content string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), mode)
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
