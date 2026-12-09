package devtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	maxFetchBytes   = 512 << 10
	defaultMaxChars = 12000
)

var (
	scriptStyleRe = regexp.MustCompile(`(?is)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>`)
	htmlTagRe     = regexp.MustCompile(`(?s)<[^>]+>`)
	multiSpaceRe  = regexp.MustCompile(`[ \t\r\f\v]+`)
	multiNewline  = regexp.MustCompile(`\n{3,}`)
)

// WebFetchOptions configures bounded HTTP GET fetching.
type WebFetchOptions struct {
	URL        string
	MaxChars   int
	TimeoutSec int
}

// WebFetchResult contains the fetched content in readable text or pretty JSON.
type WebFetchResult struct {
	OK          bool   `json:"ok"`
	URL         string `json:"url"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Truncated   bool   `json:"truncated"`
	Body        string `json:"body"`
}

// FetchURL performs a bounded, SSRF-hardened HTTP GET (allowing loopback dev servers + public web).
func FetchURL(ctx context.Context, opts WebFetchOptions) (WebFetchResult, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return WebFetchResult{}, errors.New("web_fetch: url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return WebFetchResult{}, errors.New("web_fetch: url must be valid http(s)")
	}
	if err := checkFetchHost(u.Hostname()); err != nil {
		return WebFetchResult{}, err
	}

	timeoutSec := opts.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	if timeoutSec > 60 {
		timeoutSec = 60
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}

	transport := newSafeHTTPTransport(time.Duration(timeoutSec) * time.Second)
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   time.Duration(timeoutSec) * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return checkFetchHost(req.URL.Hostname())
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return WebFetchResult{}, err
	}
	req.Header.Set("User-Agent", "gemini-harness/0.2.6")

	resp, err := client.Do(req)
	if err != nil {
		return WebFetchResult{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes+1))
	if err != nil {
		return WebFetchResult{}, err
	}
	truncated := len(raw) > maxFetchBytes
	if truncated {
		raw = raw[:maxFetchBytes]
	}
	ct := resp.Header.Get("Content-Type")
	text := formatFetchedBody(ct, raw)
	if len(text) > maxChars {
		text = text[:maxChars]
		truncated = true
	}
	return WebFetchResult{
		OK:          resp.StatusCode >= 200 && resp.StatusCode < 400,
		URL:         resp.Request.URL.String(),
		Status:      resp.StatusCode,
		ContentType: ct,
		Truncated:   truncated,
		Body:        text,
	}, nil
}

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	awsIMDSv6   = netip.MustParseAddr("fd00:ec2::254")
)

func checkFetchAddr(addr netip.Addr) error {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return errors.New("web_fetch: invalid IP address")
	}
	// Preserve loopback (127.0.0.1, ::1) for local dev server tests.
	if addr.IsLoopback() {
		return nil
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() {
		return fmt.Errorf("web_fetch: blocked link-local/unspecified IP %q", addr.String())
	}
	if cgnatPrefix.Contains(addr) {
		return fmt.Errorf("web_fetch: blocked CGNAT/metadata IP %q", addr.String())
	}
	if addr == awsIMDSv6 {
		return fmt.Errorf("web_fetch: blocked cloud metadata IP %q", addr.String())
	}
	return nil
}

func safeDialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("web_fetch: invalid dialed IP %q", host)
	}
	return checkFetchAddr(addr)
}

func newSafeDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		Control: safeDialControl,
	}
}

func newSafeHTTPTransport(dialTimeout time.Duration) *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = newSafeDialer(dialTimeout).DialContext
	return base
}

func checkFetchHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "metadata.google.internal" || h == "metadata" || h == "metadata.goog" || h == "instance-data" {
		return fmt.Errorf("web_fetch: blocked metadata host %q", host)
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return checkFetchAddr(ip.Unmap())
	}
	if h == "localhost" {
		return nil
	}
	ips, err := net.LookupIP(h)
	if err != nil {
		return nil // let http.Client surface dial error
	}
	for _, rawIP := range ips {
		if addr, ok := netip.AddrFromSlice(rawIP); ok {
			if err := checkFetchAddr(addr); err != nil {
				return fmt.Errorf("web_fetch: host %q resolves to blocked address: %w", host, err)
			}
		}
	}
	return nil
}

func formatFetchedBody(contentType string, raw []byte) string {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "application/json") || strings.Contains(ct, "+json") {
		var buf bytes.Buffer
		if json.Indent(&buf, raw, "", "  ") == nil {
			return buf.String()
		}
	}
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		cleaned := scriptStyleRe.ReplaceAllString(string(raw), "\n")
		cleaned = htmlTagRe.ReplaceAllString(cleaned, " ")
		cleaned = html.UnescapeString(cleaned)
		cleaned = multiSpaceRe.ReplaceAllString(cleaned, " ")
		lines := strings.Split(cleaned, "\n")
		var kept []string
		for _, l := range lines {
			if t := strings.TrimSpace(l); t != "" {
				kept = append(kept, t)
			}
		}
		return multiNewline.ReplaceAllString(strings.Join(kept, "\n"), "\n\n")
	}
	return string(raw)
}
